package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type recordedServiceCall struct {
	name string
	args []string
}

type fakeServiceRunner struct {
	runCalls    []recordedServiceCall
	outputCalls []recordedServiceCall
	runErrs     map[string]error
	outputs     map[string]string
	outputErrs  map[string]error
}

func (f *fakeServiceRunner) key(name string, args ...string) string {
	return name + " " + strings.Join(args, " ")
}

func (f *fakeServiceRunner) Run(_ context.Context, _ io.Writer, _ io.Writer, name string, args ...string) error {
	f.runCalls = append(f.runCalls, recordedServiceCall{name: name, args: append([]string(nil), args...)})
	if err, ok := f.runErrs[f.key(name, args...)]; ok {
		return err
	}
	return nil
}

func (f *fakeServiceRunner) Output(_ context.Context, name string, args ...string) (string, error) {
	f.outputCalls = append(f.outputCalls, recordedServiceCall{name: name, args: append([]string(nil), args...)})
	k := f.key(name, args...)
	if err, ok := f.outputErrs[k]; ok {
		return "", err
	}
	return f.outputs[k], nil
}

func TestQuoteSystemdArgAndRenderUnit(t *testing.T) {
	if got := quoteSystemdArg("/usr/local/bin/golemmus-hub"); got != "/usr/local/bin/golemmus-hub" {
		t.Fatalf("plain path quoted unexpectedly: %q", got)
	}
	if got := quoteSystemdArg("/opt/my hub/golemmus-hub"); got != `"/opt/my hub/golemmus-hub"` {
		t.Fatalf("path with space = %q", got)
	}
	if got := quoteSystemdArg(`foo"bar\baz`); got != `"foo\"bar\\baz"` {
		t.Fatalf("quotes/backslash = %q", got)
	}
	if got := quoteSystemdArg("https://example.com/100%20ok"); got != "https://example.com/100%%20ok" {
		t.Fatalf("percent escaping = %q", got)
	}

	unit := renderSystemdUnit("/opt/my apps/golemmus-hub", serviceUnitOptions{
		HTTPAddr:     "127.0.0.1:8080",
		WebRTC:       true,
		SignalURL:    "https://ntfy.sh",
		WebURL:       "https://golemmus.github.io/app/",
		WorkDir:      "/home/alice/My Projects",
		SocketPath:   "/run/user/1000/hub.sock",
		AllowOrigins: []string{"https://app.example.com", "http://localhost:3000"},
		NoQR:         true,
		EnvFile:      defaultServiceEnvFile,
	})

	for _, want := range []string{
		"[Unit]",
		"Description=Golemmus Hub Daemon",
		"After=network-online.target",
		"Wants=network-online.target",
		"[Service]",
		"Type=notify",
		`ExecStart="/opt/my apps/golemmus-hub" serve --no-qr --http 127.0.0.1:8080 --webrtc --signal https://ntfy.sh --web-url https://golemmus.github.io/app/ --work-dir "/home/alice/My Projects" --socket /run/user/1000/hub.sock --allow-origin https://app.example.com --allow-origin http://localhost:3000`,
		"EnvironmentFile=-%h/.config/golemmus/hub.env",
		"Restart=on-failure",
		"RestartSec=3",
		"TimeoutStopSec=15",
		"KillSignal=SIGTERM",
		"[Install]",
		"WantedBy=default.target",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("rendered unit missing %q:\n%s", want, unit)
		}
	}
	if strings.Contains(unit, "--token") {
		t.Fatalf("rendered unit must never embed --token:\n%s", unit)
	}
}

func TestServicePrintDoesNotTouchDiskOrInvokeSystemctl(t *testing.T) {
	origRunner := newServiceRunner
	origExe := resolveServiceExecutable
	t.Cleanup(func() {
		newServiceRunner = origRunner
		resolveServiceExecutable = origExe
	})

	runner := &fakeServiceRunner{}
	newServiceRunner = func() serviceRunner { return runner }
	resolveServiceExecutable = func() (string, error) { return "/home/alice/.local/bin/golemmus-hub", nil }

	var out bytes.Buffer
	root := newRootCommand()
	root.SetOut(&out)
	root.SetArgs([]string{"service", "print"})
	if err := root.Execute(); err != nil {
		t.Fatalf("service print: %v", err)
	}
	if len(runner.runCalls) != 0 || len(runner.outputCalls) != 0 {
		t.Fatalf("service print must not invoke external commands, got run=%v output=%v", runner.runCalls, runner.outputCalls)
	}
	if !strings.Contains(out.String(), "ExecStart=/home/alice/.local/bin/golemmus-hub serve --no-qr\n") {
		t.Fatalf("unexpected service print output:\n%s", out.String())
	}
}

func TestServiceInstallUninstallAndLingerHint(t *testing.T) {
	origRunner := newServiceRunner
	origExe := resolveServiceExecutable
	origUser := resolveCurrentUsername
	t.Cleanup(func() {
		newServiceRunner = origRunner
		resolveServiceExecutable = origExe
		resolveCurrentUsername = origUser
	})

	resolveServiceExecutable = func() (string, error) { return "/home/alice/.local/bin/golemmus-hub", nil }
	resolveCurrentUsername = func() string { return "alice" }

	unitPath := filepath.Join(t.TempDir(), "systemd", "user", systemdUnitName)

	// 1. Install with linger=no prints actionable hint and restarts service.
	runner := &fakeServiceRunner{
		outputs: map[string]string{
			"loginctl show-user alice -p Linger --value": "no\n",
		},
	}
	newServiceRunner = func() serviceRunner { return runner }

	var out bytes.Buffer
	root := newRootCommand()
	root.SetOut(&out)
	root.SetArgs([]string{"service", "install", "--unit-path", unitPath, "--webrtc"})
	if err := root.Execute(); err != nil {
		t.Fatalf("service install: %v", err)
	}

	info, err := os.Stat(unitPath)
	if err != nil {
		t.Fatalf("unit file not written at %s: %v", unitPath, err)
	}
	if perm := info.Mode().Perm(); perm != 0o644 {
		t.Fatalf("unit file mode = %o, want 644", perm)
	}
	content, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatalf("read unit file: %v", err)
	}
	if !strings.Contains(string(content), "ExecStart=/home/alice/.local/bin/golemmus-hub serve --no-qr --webrtc\n") {
		t.Fatalf("unexpected unit content:\n%s", string(content))
	}
	wantCalls := []recordedServiceCall{
		{name: "systemctl", args: []string{"--user", "daemon-reload"}},
		{name: "systemctl", args: []string{"--user", "enable", systemdUnitName}},
		{name: "systemctl", args: []string{"--user", "restart", systemdUnitName}},
	}
	if !reflect.DeepEqual(runner.runCalls, wantCalls) {
		t.Fatalf("install systemctl calls = %#v, want %#v", runner.runCalls, wantCalls)
	}
	if !strings.Contains(out.String(), `sudo loginctl enable-linger alice`) {
		t.Fatalf("expected linger hint in output:\n%s", out.String())
	}

	// 2. Install with --no-start skips restart, and linger=yes suppresses hint.
	runner = &fakeServiceRunner{
		outputs: map[string]string{
			"loginctl show-user alice -p Linger --value": "yes\n",
		},
	}
	newServiceRunner = func() serviceRunner { return runner }
	out.Reset()
	root = newRootCommand()
	root.SetOut(&out)
	root.SetArgs([]string{"service", "install", "--unit-path", unitPath, "--no-start"})
	if err := root.Execute(); err != nil {
		t.Fatalf("service install --no-start: %v", err)
	}
	wantNoStart := []recordedServiceCall{
		{name: "systemctl", args: []string{"--user", "daemon-reload"}},
		{name: "systemctl", args: []string{"--user", "enable", systemdUnitName}},
	}
	if !reflect.DeepEqual(runner.runCalls, wantNoStart) {
		t.Fatalf("install --no-start calls = %#v, want %#v", runner.runCalls, wantNoStart)
	}
	if strings.Contains(out.String(), "enable-linger") {
		t.Fatalf("unexpected linger hint when Linger=yes:\n%s", out.String())
	}

	// 3. Uninstall disables --now (best-effort), removes unit file, and daemon-reloads.
	runner = &fakeServiceRunner{
		runErrs: map[string]error{
			"systemctl --user disable --now golemmus-hub.service": errors.New("unit not active"),
		},
	}
	newServiceRunner = func() serviceRunner { return runner }
	out.Reset()
	root = newRootCommand()
	root.SetOut(&out)
	root.SetArgs([]string{"service", "uninstall", "--unit-path", unitPath})
	if err := root.Execute(); err != nil {
		t.Fatalf("service uninstall: %v", err)
	}
	if _, err := os.Stat(unitPath); !os.IsNotExist(err) {
		t.Fatalf("unit file still exists after uninstall: %v", err)
	}
	wantUninstall := []recordedServiceCall{
		{name: "systemctl", args: []string{"--user", "disable", "--now", systemdUnitName}},
		{name: "systemctl", args: []string{"--user", "daemon-reload"}},
	}
	if !reflect.DeepEqual(runner.runCalls, wantUninstall) {
		t.Fatalf("uninstall calls = %#v, want %#v", runner.runCalls, wantUninstall)
	}
}

func TestServiceControlAndLogsSubcommands(t *testing.T) {
	origRunner := newServiceRunner
	t.Cleanup(func() { newServiceRunner = origRunner })

	for _, action := range []string{"status", "start", "stop", "restart"} {
		runner := &fakeServiceRunner{}
		newServiceRunner = func() serviceRunner { return runner }
		root := newRootCommand()
		root.SetArgs([]string{"service", action})
		if err := root.Execute(); err != nil {
			t.Fatalf("service %s: %v", action, err)
		}
		want := []recordedServiceCall{
			{name: "systemctl", args: []string{"--user", action, systemdUnitName}},
		}
		if !reflect.DeepEqual(runner.runCalls, want) {
			t.Fatalf("service %s calls = %#v, want %#v", action, runner.runCalls, want)
		}
	}

	runner := &fakeServiceRunner{}
	newServiceRunner = func() serviceRunner { return runner }
	root := newRootCommand()
	root.SetArgs([]string{"service", "logs", "-n", "25", "--follow=false"})
	if err := root.Execute(); err != nil {
		t.Fatalf("service logs: %v", err)
	}
	wantLogs := []recordedServiceCall{
		{name: "journalctl", args: []string{"--user", "-u", systemdUnitName, "-n", "25"}},
	}
	if !reflect.DeepEqual(runner.runCalls, wantLogs) {
		t.Fatalf("service logs calls = %#v, want %#v", runner.runCalls, wantLogs)
	}
}
