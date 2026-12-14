package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/hub"
	"github.com/yookoala/golemmus/pkg/wire"
)

func TestVersionJSONOutput(t *testing.T) {
	prevTag, prevCommit := versionTag, commitHash
	versionTag, commitHash = "v0.12.5", "abc1234"
	t.Cleanup(func() { versionTag, commitHash = prevTag, prevCommit })

	out := &bytes.Buffer{}
	cmd := newRootCommand()
	cmd.SetOut(out)
	cmd.SetErr(out)
	cmd.SetArgs([]string{"version", "--json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("version --json: %v", err)
	}
	var payload struct {
		Version  string `json:"version"`
		Commit   string `json:"commit"`
		Protocol int    `json:"protocol"`
	}
	if err := json.Unmarshal(out.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal version json %q: %v", out.String(), err)
	}
	if payload.Version != "v0.12.5" || payload.Commit != "abc1234" || payload.Protocol != wire.ProtocolVersion {
		t.Fatalf("version json = %+v, want v0.12.5 / abc1234 / protocol %d", payload, wire.ProtocolVersion)
	}
}

func TestBridgeAuthenticatesProxiesAndDetachesCleanly(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))

	const secretToken = "super-secret-bridge-token"
	a := agent.NewAgent()
	go a.Run()
	t.Cleanup(func() { _ = a.Exit() })

	rt := hub.NewRuntime(a)
	h, err := hub.New(rt)
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	daemon := hub.NewDaemon(h, secretToken, 0)
	socketPath := filepath.Join(t.TempDir(), "bridge.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go daemon.ServeListener(ctx, listener)
	t.Cleanup(func() {
		daemon.Close()
		cancel()
	})

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	bridgeDone := make(chan error, 1)
	go func() {
		bridgeDone <- runBridge(ctx, bridgeOptions{
			SocketPath:  socketPath,
			Token:       secretToken,
			NoAutostart: true,
		}, inR, outW)
		_ = outW.Close()
	}()

	// Send a ping JSON-RPC frame over bridge stdin.
	if _, err := io.WriteString(inW, `{"id":"p1","method":"ping"}`+"\n"); err != nil {
		t.Fatalf("write ping: %v", err)
	}
	reader := bufio.NewReader(outR)
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read pong: %v", err)
	}
	if strings.Contains(line, secretToken) {
		t.Fatalf("bridge leaked token onto stdout: %q", line)
	}
	var resp wire.Response
	if err := json.Unmarshal([]byte(line), &resp); err != nil {
		t.Fatalf("decode pong %q: %v", line, err)
	}
	if resp.ID != "p1" || resp.Error != "" {
		t.Fatalf("ping response = %+v, want id=p1 error=''", resp)
	}

	// Closing stdin must terminate bridge cleanly without shutting down the hub.
	_ = inW.Close()
	select {
	case err := <-bridgeDone:
		if err != nil {
			t.Fatalf("runBridge returned error on stdin EOF: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("runBridge did not exit after stdin EOF")
	}

	// Hub socket must still accept new connections (bridge did not send shutdown).
	checkConn, err := net.DialTimeout("unix", socketPath, time.Second)
	if err != nil {
		t.Fatalf("hub stopped accepting connections after bridge exit: %v", err)
	}
	_ = checkConn.Close()
}

func TestCheckConfigAndTestProviderJSON(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("TEST_REMOTE_KEY", "remote-secret-key")

	// 1. Missing config -> exists: false.
	out := &bytes.Buffer{}
	cmd := newRootCommand()
	cmd.SetOut(out)
	cmd.SetArgs([]string{"check-config", "--json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("check-config missing: %v", err)
	}
	var missingReport configCheckReport
	if err := json.Unmarshal(out.Bytes(), &missingReport); err != nil {
		t.Fatalf("unmarshal missing report %q: %v", out.String(), err)
	}
	if missingReport.Exists {
		t.Fatalf("expected exists=false, got %+v", missingReport)
	}

	// 2. Mock OpenAI-compatible server + broken server.
	okServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer remote-secret-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"gpt-4o"},{"id":"gpt-4o-mini"}]}`)
	}))
	defer okServer.Close()

	badServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad gateway", http.StatusBadGateway)
	}))
	defer badServer.Close()

	candidateYAML := fmt.Sprintf(`default_provider: good
providers:
  good:
    type: openai
    base_url: %s/v1
    api_key: ${TEST_REMOTE_KEY}
    model: gpt-4o
  bad:
    type: openai
    base_url: %s/v1
    api_key: dummy
    model: none
`, okServer.URL, badServer.URL)

	// test-provider --stdin --json tests candidate YAML with remote env expansion.
	out.Reset()
	cmd = newRootCommand()
	cmd.SetIn(strings.NewReader(candidateYAML))
	cmd.SetOut(out)
	cmd.SetArgs([]string{"test-provider", "--stdin", "--json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("test-provider --stdin: %v", err)
	}
	var stdinReport configCheckReport
	if err := json.Unmarshal(out.Bytes(), &stdinReport); err != nil {
		t.Fatalf("unmarshal stdin report %q: %v", out.String(), err)
	}
	if !stdinReport.Exists || stdinReport.DefaultProvider != "good" || len(stdinReport.Providers) != 2 {
		t.Fatalf("unexpected stdin report: %+v", stdinReport)
	}
	byName := map[string]providerCheckResult{}
	for _, p := range stdinReport.Providers {
		byName[p.Name] = p
	}
	if !byName["good"].OK || byName["good"].ModelsCount != 2 {
		t.Fatalf("good provider result = %+v, want OK with 2 models", byName["good"])
	}
	if byName["bad"].OK || byName["bad"].Error == "" {
		t.Fatalf("bad provider result = %+v, want OK=false with error", byName["bad"])
	}

	// Writing config to disk and running check-config --json matches.
	cfgPath := remoteConfigPath()
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0700); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	if err := os.WriteFile(cfgPath, []byte(candidateYAML), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	out.Reset()
	cmd = newRootCommand()
	cmd.SetOut(out)
	cmd.SetArgs([]string{"check-config", "--json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("check-config present: %v", err)
	}
	var diskReport configCheckReport
	if err := json.Unmarshal(out.Bytes(), &diskReport); err != nil {
		t.Fatalf("unmarshal disk report %q: %v", out.String(), err)
	}
	if !diskReport.Exists || diskReport.Path != cfgPath || len(diskReport.Providers) != 2 {
		t.Fatalf("unexpected disk report: %+v", diskReport)
	}
}
