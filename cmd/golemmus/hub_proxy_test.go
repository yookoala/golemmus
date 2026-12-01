package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yookoala/golemmus/pkg/db"
)

// hubChildStringFlag reports whether one autostarted hub child was spawned
// with --name and a non-empty value, returning that value.
func hubChildStringFlag(args []string, name string) (string, bool) {
	for index, arg := range args {
		if arg == "--"+name && index+1 < len(args) {
			return args[index+1], args[index+1] != ""
		}
	}
	return "", false
}

// mockProxyStreamServer answers both roles one forwarded proxy needs: the
// daemon's proxy.FetchConfig GET /providers (JSON provider config pointing
// back at this same server) and the agent's chat completions (SSE).
func mockProxyStreamServer(t *testing.T, text string) *httptest.Server {
	t.Helper()
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/providers" {
			writer.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(writer).Encode(map[string]any{
				"default_provider": "proxied",
				"providers": map[string]any{
					"proxied": map[string]any{"base_url": server.URL, "model": "proxied-model"},
				},
			})
			return
		}
		writer.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(writer, "data: %s\n\ndata: [DONE]\n\n", `{"choices":[{"delta":{"content":"`+text+`"},"finish_reason":"stop"}]}`)
	}))
	return server
}

// TestAutostartForwardsProxyFlags pins the Phase 6 proxy restoration: `golemmus
// tui` autostart forwards the client's --proxy/--proxy-api-key values to the
// private hub child as --proxy-url/--proxy-api-key, and unset flags stay
// unforwarded so the daemon keeps its own config.
func TestAutostartForwardsProxyFlags(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	server := mockProxyStreamServer(t, "forwarded proxy answer")
	defer server.Close()
	writeTestHubConfig(t, home, server.URL, "")

	binary := buildGolemmusBinary(t)
	useGolemmusBinary(t, binary)

	directory, err := db.CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatalf("canonical directory: %v", err)
	}

	transport, err := startPrivateHub(context.Background(), slog.Default(), directory, server.URL, "forwarded-key")
	if err != nil {
		t.Fatalf("start private hub with proxy flags: %v", err)
	}
	if value, ok := hubChildStringFlag(transport.child.Args, "proxy-url"); !ok || value != server.URL {
		t.Fatalf("autostart child args = %v, want --proxy-url %s forwarded", transport.child.Args, server.URL)
	}
	if value, ok := hubChildStringFlag(transport.child.Args, "proxy-api-key"); !ok || value != "forwarded-key" {
		t.Fatalf("autostart child args = %v, want --proxy-api-key forwarded", transport.child.Args)
	}
	if err := transport.Close(); err != nil {
		t.Fatalf("close forwarded transport: %v", err)
	}

	quiet, err := startPrivateHub(context.Background(), slog.Default(), directory, "", "")
	if err != nil {
		t.Fatalf("start private hub without proxy flags: %v", err)
	}
	if _, ok := hubChildStringFlag(quiet.child.Args, "proxy-url"); ok {
		t.Fatalf("autostart child args = %v, want no --proxy-url when the client flag is unset", quiet.child.Args)
	}
	if _, ok := hubChildStringFlag(quiet.child.Args, "proxy-api-key"); ok {
		t.Fatalf("autostart child args = %v, want no --proxy-api-key when the client flag is unset", quiet.child.Args)
	}
	if err := quiet.Close(); err != nil {
		t.Fatalf("close quiet transport: %v", err)
	}
}

// TestSharedHubProxyFlagStillWarns pins the flag×transport matrix: a proxy
// flag that cannot travel (explicit --hub daemon, already configured) still
// warns per flag, while an autostarted private daemon receives the forwarded
// flags and the client stays silent.
func TestSharedHubProxyFlagStillWarns(t *testing.T) {
	var shared bytes.Buffer
	warnHubPathIgnoredAgentFlags(&shared, true, "http://proxy.internal", "secret")
	warnings := shared.String()
	if !strings.Contains(warnings, "--proxy ") {
		t.Fatalf("shared-hub warnings = %q, want --proxy to warn when it cannot travel", warnings)
	}
	if !strings.Contains(warnings, "--proxy-api-key ") {
		t.Fatalf("shared-hub warnings = %q, want --proxy-api-key to warn when it cannot travel", warnings)
	}

	var autostart bytes.Buffer
	warnHubPathIgnoredAgentFlags(&autostart, false, "http://proxy.internal", "secret")
	if autostart.Len() != 0 {
		t.Fatalf("autostart warnings = %q, want silence: the private daemon receives the forwarded flags", autostart.String())
	}

	var clean bytes.Buffer
	warnHubPathIgnoredAgentFlags(&clean, true, "", "")
	if clean.Len() != 0 {
		t.Fatalf("warnings for unset flags = %q, want silence", clean.String())
	}
}

// TestHubDaemonProxyFlags pins daemon flag parity: both daemon binaries
// expose --proxy-url/--proxy-api-key.
func TestHubDaemonProxyFlags(t *testing.T) {
	command := newHubCommand()
	for _, name := range []string{"proxy-url", "proxy-api-key"} {
		if command.Flags().Lookup(name) == nil {
			t.Fatalf("golemmus hub is missing the --%s flag", name)
		}
	}
}
