package hubsetup

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/hub/remote"
)

type fakeWizardRunner struct {
	probeCount     int
	probeBefore    string
	probeAfter     string
	checkOut       string
	existingConfig string
	testOut        string
	wroteConfig    []byte
	uploadedBins   []string
	pinged         bool
	shutdownCalled bool
}

func (f *fakeWizardRunner) RunSSH(_ context.Context, _ remote.Target, script string, stdin io.Reader) (remote.SSHResult, error) {
	switch {
	case strings.Contains(script, "uname -s"):
		f.probeCount++
		if f.probeCount == 1 {
			return remote.SSHResult{Stdout: f.probeBefore}, nil
		}
		return remote.SSHResult{Stdout: f.probeAfter}, nil
	case strings.Contains(script, "shutdown --if-idle --json"):
		f.shutdownCalled = true
		return remote.SSHResult{Stdout: `{"running":false,"shutdown":false}`}, nil
	case strings.Contains(script, "check-config --json"):
		return remote.SSHResult{Stdout: f.checkOut}, nil
	case strings.HasPrefix(script, "cat -- "):
		return remote.SSHResult{Stdout: f.existingConfig}, nil
	case strings.Contains(script, "test-provider --stdin --json"):
		return remote.SSHResult{Stdout: f.testOut}, nil
	case strings.Contains(script, "chmod 0600"):
		if stdin != nil {
			f.wroteConfig, _ = io.ReadAll(stdin)
		}
		return remote.SSHResult{}, nil
	case strings.Contains(script, "mv -f"):
		if stdin != nil {
			_, _ = io.Copy(io.Discard, stdin)
		}
		switch {
		case strings.Contains(script, "'golemmus-hub'"):
			f.uploadedBins = append(f.uploadedBins, "golemmus-hub")
		case strings.Contains(script, "'golemmus-executor'"):
			f.uploadedBins = append(f.uploadedBins, "golemmus-executor")
		case strings.Contains(script, "'golemmus'"):
			f.uploadedBins = append(f.uploadedBins, "golemmus")
		}
		return remote.SSHResult{}, nil
	default:
		return remote.SSHResult{}, nil
	}
}

type fakePongStream struct {
	resp *bytes.Reader
}

func (s *fakePongStream) Read(p []byte) (int, error)  { return s.resp.Read(p) }
func (s *fakePongStream) Write(p []byte) (int, error) { return len(p), nil }
func (s *fakePongStream) Close() error                { return nil }

func (f *fakeWizardRunner) StartSSHStream(_ context.Context, _ remote.Target, _ string) (io.ReadWriteCloser, error) {
	f.pinged = true
	return &fakePongStream{resp: bytes.NewReader([]byte(`{"id":"setup-ping","result":{"status":"pong"}}` + "\n"))}, nil
}

func sendKey(m Model, k tea.KeyMsg) (Model, tea.Cmd) {
	updated, cmd := m.Update(k)
	return updated.(Model), cmd
}

func runCmd(m Model, cmd tea.Cmd) (Model, tea.Cmd) {
	if cmd == nil {
		return m, nil
	}
	msg := cmd()
	updated, next := m.Update(msg)
	return updated.(Model), next
}

func drainCmds(m Model, cmd tea.Cmd) Model {
	for cmd != nil {
		m, cmd = runCmd(m, cmd)
	}
	return m
}

func TestHubSetupFullFlowFromScratchAndNoLocalConfigOptionHidden(t *testing.T) {
	dir := t.TempDir()
	localCfgPath := filepath.Join(dir, "config.yaml") // deliberately absent
	localBin := filepath.Join(dir, "golemmus-hub")
	if err := os.WriteFile(localBin, []byte("FAKE-HUB"), 0755); err != nil {
		t.Fatalf("write fake hub binary: %v", err)
	}
	localExec := filepath.Join(dir, "golemmus-executor")
	if err := os.WriteFile(localExec, []byte("FAKE-STATIC-EXEC"), 0755); err != nil {
		t.Fatalf("write fake executor binary: %v", err)
	}
	localClient := filepath.Join(dir, "golemmus")
	if err := os.WriteFile(localClient, []byte("FAKE-CLIENT"), 0755); err != nil {
		t.Fatalf("write fake client binary: %v", err)
	}

	runner := &fakeWizardRunner{
		probeBefore: strings.Join([]string{
			"OS=linux",
			"ARCH=x86_64",
			"BIN_DIR=/home/alice/.local/bin",
			"BIN_PATH=/home/alice/.local/bin/golemmus-hub",
			"BIN_EXISTS=0",
			"EXEC_PATH=/home/alice/.local/bin/golemmus-executor",
			"EXEC_EXISTS=0",
			"CLIENT_PATH=/home/alice/.local/bin/golemmus",
			"CLIENT_EXISTS=0",
			"CFG_PATH=/home/alice/.config/golemmus/config.yaml",
			"CFG_EXISTS=0",
		}, "\n"),
		probeAfter: strings.Join([]string{
			"OS=linux",
			"ARCH=x86_64",
			"BIN_DIR=/home/alice/.local/bin",
			"BIN_PATH=/home/alice/.local/bin/golemmus-hub",
			"BIN_EXISTS=1",
			`VER_JSON={"version":"v0.12.5","commit":"abc1234","protocol":1}`,
			"EXEC_PATH=/home/alice/.local/bin/golemmus-executor",
			"EXEC_EXISTS=1",
			"EXEC_VER=v0.12.5 (abc1234)",
			"CLIENT_PATH=/home/alice/.local/bin/golemmus",
			"CLIENT_EXISTS=1",
			"CLIENT_VER=v0.12.5 (abc1234)",
			"CFG_PATH=/home/alice/.config/golemmus/config.yaml",
			"CFG_EXISTS=0",
		}, "\n"),
		testOut: `{"exists":true,"path":"<stdin>","default_provider":"default","providers":[{"name":"default","type":"openai","ok":true,"models_count":2,"sample_models":["gpt-4o"]}]}`,
	}

	m := NewModel(Options{
		Runner:            runner,
		SSHConfigPath:     filepath.Join(dir, "ssh_config"),
		LocalConfigPath:   localCfgPath,
		LocalHubPath:      localBin,
		LocalExecutorPath: localExec,
		LocalClientPath:   localClient,
		LocalVersion:      "v0.12.5",
		LocalCommit:       "abc1234",
		InitialHost:       "alice@devbox:2222",
		InitialPresetName: "devbox",
		CrossCompileFn: func(_ context.Context, _, _, outPath string) error {
			return os.WriteFile(outPath, []byte("CROSS"), 0755)
		},
		CrossCompileExecutorFn: func(_ context.Context, _, _, outPath string) error {
			return os.WriteFile(outPath, []byte("CROSS-EXEC"), 0755)
		},
		CrossCompileClientFn: func(_ context.Context, _, _, outPath string) error {
			return os.WriteFile(outPath, []byte("CROSS-CLIENT"), 0755)
		},
	})

	// Step 1 -> Enter triggers ProbeRemote.
	m, cmd := sendKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.Step() != stepProbing {
		t.Fatalf("step = %v, want stepProbing", m.Step())
	}
	m, _ = runCmd(m, cmd)
	if m.Step() != stepBinaryReview || m.compatStatus != remote.CompatMissing || m.execCompatStatus != remote.CompatMissing || m.clientCompatStatus != remote.CompatMissing {
		t.Fatalf("after probe: step=%v compat=%v execCompat=%v clientCompat=%v", m.Step(), m.compatStatus, m.execCompatStatus, m.clientCompatStatus)
	}
	if !strings.Contains(m.View(), "Client:") || !strings.Contains(m.View(), "Hub:") || !strings.Contains(m.View(), "Executor:") {
		t.Fatalf("binary review should show Client, Hub, and Executor status:\n%s", m.View())
	}

	// Step 2 -> Enter installs binaries + idle daemon shutdown and lands on stepConfigMissing.
	m, cmd = sendKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.Step() != stepInstalling {
		t.Fatalf("step = %v, want stepInstalling", m.Step())
	}
	m = drainCmds(m, cmd)
	if m.Step() != stepConfigMissing {
		t.Fatalf("after install: step=%v err=%q, want stepConfigMissing", m.Step(), m.errMsg)
	}
	if !runner.shutdownCalled {
		t.Fatal("expected idle remote daemon shutdown to be called after binary install")
	}
	// Because local config does NOT exist, "Copy from local" must NOT appear.
	if strings.Contains(m.View(), "Copy from local") {
		t.Fatalf("local copy option should be hidden when local config is missing:\n%s", m.View())
	}

	// Step 3 -> Select "Configure a provider from scratch", fill URL, test remotely.
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.Step() != stepProviderForm {
		t.Fatalf("step = %v, want stepProviderForm", m.Step())
	}
	m.provURLInput.SetValue("https://api.openai.com/v1")
	m.provKeyInput.SetValue("${OPENAI_API_KEY}")
	m.provModelInput.SetValue("gpt-4o")
	m, cmd = sendKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.Step() != stepTestingProvider {
		t.Fatalf("step = %v, want stepTestingProvider", m.Step())
	}
	m, _ = runCmd(m, cmd)
	if m.Step() != stepProviderResult || m.testReport == nil || !m.testReport.Providers[0].OK {
		t.Fatalf("after test-provider: step=%v report=%+v", m.Step(), m.testReport)
	}

	// Write remote config -> Step 4 Save & Verify -> Done!
	m, cmd = sendKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.Step() != stepWritingConfig {
		t.Fatalf("step = %v, want stepWritingConfig", m.Step())
	}
	m, cmd = runCmd(m, cmd)
	if m.Step() != stepSavingVerify {
		t.Fatalf("step = %v, want stepSavingVerify", m.Step())
	}
	m, _ = runCmd(m, cmd)
	if m.Step() != stepDone || m.errMsg != "" {
		t.Fatalf("final step=%v err=%q, want stepDone with no error", m.Step(), m.errMsg)
	}
	if len(runner.wroteConfig) == 0 || !runner.pinged {
		t.Fatalf("expected remote config written and bridge pinged; wrote=%d pinged=%v", len(runner.wroteConfig), runner.pinged)
	}
	wroteYAML := string(runner.wroteConfig)
	wantYAML := strings.Join([]string{
		"default_provider: default",
		"providers:",
		"  default:",
		"    name: default",
		"    type: openai",
		"    base_url: https://api.openai.com/v1",
		"    api_key: ${OPENAI_API_KEY}",
		"    model: gpt-4o",
		"",
	}, "\n")
	if wroteYAML != wantYAML {
		t.Fatalf("remote config YAML mismatch:\ngot:\n%s\nwant:\n%s", wroteYAML, wantYAML)
	}
	remoteCfg, err := config.ParseBytes(runner.wroteConfig)
	if err != nil {
		t.Fatalf("ParseBytes(wroteConfig): %v\n%s", err, wroteYAML)
	}
	if remoteCfg.DefaultProvider != "default" || remoteCfg.Providers["default"].BaseURL != "https://api.openai.com/v1" || remoteCfg.Providers["default"].Model != "gpt-4o" {
		t.Fatalf("parsed remote config = %+v\n%s", remoteCfg, wroteYAML)
	}
	cfg, err := config.Load(localCfgPath)
	if err != nil {
		t.Fatalf("load saved local config: %v", err)
	}
	preset, ok := cfg.Hub.Remotes["devbox"]
	if !ok || preset.Host != "devbox" || preset.User != "alice" || preset.Port != 2222 {
		t.Fatalf("saved hub.remotes.devbox = %+v (ok=%v)", preset, ok)
	}
}

func TestHubSetupLocalCopyIsOptionalAndSkipWorks(t *testing.T) {
	dir := t.TempDir()
	localCfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(localCfgPath, []byte("default_provider: openai\nproviders:\n  openai:\n    type: openai\n    base_url: https://api.openai.com/v1\n"), 0600); err != nil {
		t.Fatalf("write local config: %v", err)
	}

	runner := &fakeWizardRunner{
		probeBefore: strings.Join([]string{
			"OS=linux",
			"ARCH=x86_64",
			"BIN_DIR=/home/alice/.local/bin",
			"BIN_PATH=/home/alice/.local/bin/golemmus-hub",
			"BIN_EXISTS=1",
			`VER_JSON={"version":"v0.12.5","commit":"abc1234","protocol":1}`,
			"EXEC_PATH=/home/alice/.local/bin/golemmus-executor",
			"EXEC_EXISTS=1",
			"EXEC_VER=v0.12.5 (abc1234)",
			"CLIENT_PATH=/home/alice/.local/bin/golemmus",
			"CLIENT_EXISTS=1",
			"CLIENT_VER=v0.12.5 (abc1234)",
			"CFG_PATH=/home/alice/.config/golemmus/config.yaml",
			"CFG_EXISTS=0",
		}, "\n"),
	}

	m := NewModel(Options{
		Runner:            runner,
		SSHConfigPath:     filepath.Join(dir, "ssh_config"),
		LocalConfigPath:   localCfgPath,
		LocalVersion:      "v0.12.5",
		LocalCommit:       "abc1234",
		InitialHost:       "devbox",
		InitialPresetName: "devbox",
	})

	// Probe -> up-to-date -> stepConfigMissing.
	m, cmd := sendKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	m, _ = runCmd(m, cmd)
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.Step() != stepConfigMissing {
		t.Fatalf("step = %v, want stepConfigMissing", m.Step())
	}
	// Local config exists -> "Copy from local" option is shown, but user can Skip.
	if !strings.Contains(m.View(), "Copy from local config.yaml (optional)") {
		t.Fatalf("expected optional local copy option in view:\n%s", m.View())
	}
	// Move down twice to "Skip for now" and press Enter.
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyDown})
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyDown})
	m, cmd = sendKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.Step() != stepSavingVerify {
		t.Fatalf("step after Skip = %v, want stepSavingVerify", m.Step())
	}
	m, _ = runCmd(m, cmd)
	if m.Step() != stepDone || len(runner.wroteConfig) != 0 {
		t.Fatalf("after skip: step=%v wroteConfig=%d, want stepDone and 0 remote config writes", m.Step(), len(runner.wroteConfig))
	}
}

func TestHubSetupExistingConfigKeepAndVerify(t *testing.T) {
	dir := t.TempDir()
	localCfgPath := filepath.Join(dir, "config.yaml")

	runner := &fakeWizardRunner{
		probeBefore: strings.Join([]string{
			"OS=linux",
			"ARCH=x86_64",
			"BIN_DIR=/home/alice/.local/bin",
			"BIN_PATH=/home/alice/.local/bin/golemmus-hub",
			"BIN_EXISTS=1",
			`VER_JSON={"version":"v0.12.5","commit":"abc1234","protocol":1}`,
			"EXEC_PATH=/home/alice/.local/bin/golemmus-executor",
			"EXEC_EXISTS=1",
			"EXEC_VER=v0.12.5 (abc1234)",
			"CLIENT_PATH=/home/alice/.local/bin/golemmus",
			"CLIENT_EXISTS=1",
			"CLIENT_VER=v0.12.5 (abc1234)",
			"CFG_PATH=/home/alice/.config/golemmus/config.yaml",
			"CFG_EXISTS=1",
		}, "\n"),
		checkOut: `{"exists":true,"path":"/home/alice/.config/golemmus/config.yaml","default_provider":"openai","providers":[{"name":"openai","type":"openai","ok":true,"models_count":4}]}`,
	}

	m := NewModel(Options{
		Runner:            runner,
		SSHConfigPath:     filepath.Join(dir, "ssh_config"),
		LocalConfigPath:   localCfgPath,
		LocalVersion:      "v0.12.5",
		LocalCommit:       "abc1234",
		InitialHost:       "devbox",
		InitialPresetName: "devbox",
	})

	m, cmd := sendKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	m, _ = runCmd(m, cmd)
	m, cmd = sendKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.Step() != stepCheckingConfig {
		t.Fatalf("step = %v, want stepCheckingConfig", m.Step())
	}
	m, _ = runCmd(m, cmd)
	if m.Step() != stepConfigExisting {
		t.Fatalf("step = %v, want stepConfigExisting", m.Step())
	}
	// Cursor 0 is "Keep existing config and continue".
	m, cmd = sendKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	m, _ = runCmd(m, cmd)
	if m.Step() != stepDone || m.errMsg != "" {
		t.Fatalf("final step=%v err=%q, want stepDone", m.Step(), m.errMsg)
	}
}

func TestHubSetupAddProviderToExistingRemoteConfigPreservesExisting(t *testing.T) {
	dir := t.TempDir()
	localCfgPath := filepath.Join(dir, "config.yaml")

	existingYAML := `# keep this remote comment
default_provider: existing
providers:
  existing:
    type: openai
    base_url: https://existing.invalid/v1
    api_key: ${EXISTING_KEY}
    model: gpt-4o
hub:
  mode: semi-persistent
`
	runner := &fakeWizardRunner{
		probeBefore: strings.Join([]string{
			"OS=linux",
			"ARCH=x86_64",
			"BIN_DIR=/home/alice/.local/bin",
			"BIN_PATH=/home/alice/.local/bin/golemmus-hub",
			"BIN_EXISTS=1",
			`VER_JSON={"version":"v0.12.5","commit":"abc1234","protocol":1}`,
			"EXEC_PATH=/home/alice/.local/bin/golemmus-executor",
			"EXEC_EXISTS=1",
			"EXEC_VER=v0.12.5 (abc1234)",
			"CLIENT_PATH=/home/alice/.local/bin/golemmus",
			"CLIENT_EXISTS=1",
			"CLIENT_VER=v0.12.5 (abc1234)",
			"CFG_PATH=/home/alice/.config/golemmus/config.yaml",
			"CFG_EXISTS=1",
		}, "\n"),
		checkOut:       `{"exists":true,"path":"/home/alice/.config/golemmus/config.yaml","default_provider":"existing","providers":[{"name":"existing","type":"openai","ok":true,"models_count":1}]}`,
		existingConfig: existingYAML,
		testOut:        `{"exists":true,"path":"<stdin>","default_provider":"existing","providers":[{"name":"existing","type":"openai","ok":true,"models_count":1},{"name":"second","type":"openai","ok":true,"models_count":2}]}`,
	}

	m := NewModel(Options{
		Runner:            runner,
		SSHConfigPath:     filepath.Join(dir, "ssh_config"),
		LocalConfigPath:   localCfgPath,
		LocalVersion:      "v0.12.5",
		LocalCommit:       "abc1234",
		InitialHost:       "devbox",
		InitialPresetName: "devbox",
	})

	// Probe -> binary review -> check existing config -> stepConfigExisting.
	m, cmd := sendKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	m, _ = runCmd(m, cmd)
	m, cmd = sendKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	m, _ = runCmd(m, cmd)
	if m.Step() != stepConfigExisting {
		t.Fatalf("step = %v, want stepConfigExisting", m.Step())
	}

	// Select option 1 ("Add / configure a provider") -> loads existing remote config.
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyDown})
	m, cmd = sendKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.Step() != stepLoadingExistingConfig {
		t.Fatalf("step = %v, want stepLoadingExistingConfig", m.Step())
	}
	m, _ = runCmd(m, cmd)
	if m.Step() != stepProviderForm {
		t.Fatalf("after loading existing config: step=%v err=%q, want stepProviderForm", m.Step(), m.errMsg)
	}

	// Add second provider and test remotely.
	m.provNameInput.SetValue("second")
	m.provURLInput.SetValue("https://second.invalid/v1")
	m.provKeyInput.SetValue("${SECOND_KEY}")
	m.provModelInput.SetValue("gpt-4o-mini")
	m, cmd = sendKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	m, _ = runCmd(m, cmd)
	if m.Step() != stepProviderResult {
		t.Fatalf("step = %v, want stepProviderResult", m.Step())
	}

	// Verify Esc from stepProviderResult returns to stepConfigExisting (not stepConfigMissing).
	escModel, _ := sendKey(m, tea.KeyMsg{Type: tea.KeyEsc})
	if escModel.Step() != stepConfigExisting {
		t.Fatalf("Esc from stepProviderResult with existing config landed on %v, want stepConfigExisting", escModel.Step())
	}

	// Write merged config and finish.
	m, cmd = sendKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	m, cmd = runCmd(m, cmd)
	m, _ = runCmd(m, cmd)
	if m.Step() != stepDone || m.errMsg != "" {
		t.Fatalf("final step=%v err=%q, want stepDone", m.Step(), m.errMsg)
	}

	written := string(runner.wroteConfig)
	if !strings.Contains(written, "# keep this remote comment") {
		t.Fatalf("existing comment lost when merging provider:\n%s", written)
	}
	parsed, err := config.ParseBytes(runner.wroteConfig)
	if err != nil {
		t.Fatalf("ParseBytes(wroteConfig): %v\n%s", err, written)
	}
	if _, ok := parsed.Providers["existing"]; !ok {
		t.Fatalf("existing provider was wiped:\n%s", written)
	}
	if _, ok := parsed.Providers["second"]; !ok {
		t.Fatalf("second provider missing:\n%s", written)
	}
	if parsed.Hub.Mode != config.HubModeSemiPersistent {
		t.Fatalf("existing hub.mode was lost: %+v", parsed.Hub)
	}
}

func TestHubSetupTargetValidationAndSlugPreset(t *testing.T) {
	dir := t.TempDir()
	m := NewModel(Options{
		SSHConfigPath:     filepath.Join(dir, "ssh_config"),
		LocalConfigPath:   filepath.Join(dir, "config.yaml"),
		InitialHost:       "devbox.internal",
		InitialUser:       "bob",
		InitialPort:       2200,
		InitialPresetName: "-bad-preset",
	})
	if strings.Contains(m.View(), "Remote Dir:") {
		t.Fatalf("Step 1 should not prompt for Remote Dir:\n%s", m.View())
	}
	// Invalid preset name rejected.
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.Step() != stepTarget || !strings.Contains(m.errMsg, "invalid remote preset name") {
		t.Fatalf("expected invalid preset error, got step=%v err=%q", m.Step(), m.errMsg)
	}

	// Invalid port rejected.
	m.presetInput.SetValue("devbox")
	m.portInput.SetValue("99999")
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.Step() != stepTarget || !strings.Contains(m.errMsg, "invalid SSH port") {
		t.Fatalf("expected invalid port error, got step=%v err=%q", m.Step(), m.errMsg)
	}

	// slugPreset always produces valid preset names.
	for _, host := range []string{"devbox.example.com", "---weird---", ".leading", "10.0.0.1", "a/b:c", strings.Repeat("x", 80)} {
		slug := slugPreset(host)
		if err := config.ValidateRemotePresetName(slug); err != nil {
			t.Errorf("slugPreset(%q) = %q failed validation: %v", host, slug, err)
		}
	}
}

func TestParseHostSpecIPv6AndPorts(t *testing.T) {
	cases := []struct {
		raw     string
		want    remote.Target
		wantErr bool
	}{
		{raw: "devbox", want: remote.Target{Host: "devbox"}},
		{raw: "alice@devbox:2222", want: remote.Target{Host: "devbox", User: "alice", Port: 2222}},
		{raw: "2001:db8::1", want: remote.Target{Host: "2001:db8::1"}},
		{raw: "alice@2001:db8::1", want: remote.Target{Host: "2001:db8::1", User: "alice"}},
		{raw: "fe80::a", want: remote.Target{Host: "fe80::a"}},
		{raw: "[::1]", want: remote.Target{Host: "::1"}},
		{raw: "[::1]:2222", want: remote.Target{Host: "::1", Port: 2222}},
		{raw: "alice@[2001:db8::1]:2200", want: remote.Target{Host: "2001:db8::1", User: "alice", Port: 2200}},
		{raw: "[::1", wantErr: true},
		{raw: "[]", wantErr: true},
		{raw: "[::1]:99999", wantErr: true},
		{raw: "[::1]extra", wantErr: true},
		{raw: "devbox:99999", wantErr: true},
		{raw: "devbox:abc", wantErr: true},
	}

	for _, tc := range cases {
		got, err := parseHostSpec(tc.raw)
		if (err != nil) != tc.wantErr {
			t.Errorf("parseHostSpec(%q) err=%v, wantErr=%v", tc.raw, err, tc.wantErr)
			continue
		}
		if !tc.wantErr && got != tc.want {
			t.Errorf("parseHostSpec(%q) = %+v, want %+v", tc.raw, got, tc.want)
		}
	}
}

func TestHubSetupSHA256MismatchCrossCompileReuseAndNoSourceNotice(t *testing.T) {
	dir := t.TempDir()
	localCfgPath := filepath.Join(dir, "config.yaml")

	// 1. Cross-OS with custom cross-compile hooks detects SHA-256 mismatch even when version+commit match,
	// and reuses the prepared binaries on install without double-compiling.
	otherOS := "darwin"
	if runtime.GOOS == "darwin" {
		otherOS = "linux"
	}
	hubCompiles, execCompiles, clientCompiles := 0, 0, 0
	runner := &fakeWizardRunner{
		probeBefore: strings.Join([]string{
			"OS=" + otherOS,
			"ARCH=arm64",
			"BIN_DIR=/home/alice/.local/bin",
			"BIN_PATH=/home/alice/.local/bin/golemmus-hub",
			"BIN_EXISTS=1",
			`VER_JSON={"version":"v0.12.5","commit":"abc1234","protocol":1}`,
			"HUB_SHA256=" + strings.Repeat("a", 64),
			"EXEC_PATH=/home/alice/.local/bin/golemmus-executor",
			"EXEC_EXISTS=1",
			"EXEC_VER=v0.12.5 (abc1234)",
			"EXEC_SHA256=" + strings.Repeat("b", 64),
			"CLIENT_PATH=/home/alice/.local/bin/golemmus",
			"CLIENT_EXISTS=1",
			"CLIENT_VER=v0.12.5 (abc1234)",
			"CLIENT_SHA256=" + strings.Repeat("c", 64),
			"CFG_PATH=/home/alice/.config/golemmus/config.yaml",
			"CFG_EXISTS=0",
		}, "\n"),
		probeAfter: strings.Join([]string{
			"OS=" + otherOS,
			"ARCH=arm64",
			"BIN_DIR=/home/alice/.local/bin",
			"BIN_PATH=/home/alice/.local/bin/golemmus-hub",
			"BIN_EXISTS=1",
			`VER_JSON={"version":"v0.12.5","commit":"abc1234","protocol":1}`,
			"EXEC_PATH=/home/alice/.local/bin/golemmus-executor",
			"EXEC_EXISTS=1",
			"EXEC_VER=v0.12.5 (abc1234)",
			"CLIENT_PATH=/home/alice/.local/bin/golemmus",
			"CLIENT_EXISTS=1",
			"CLIENT_VER=v0.12.5 (abc1234)",
			"CFG_PATH=/home/alice/.config/golemmus/config.yaml",
			"CFG_EXISTS=0",
		}, "\n"),
	}

	m := NewModel(Options{
		Runner:            runner,
		SSHConfigPath:     filepath.Join(dir, "ssh_config"),
		LocalConfigPath:   localCfgPath,
		LocalVersion:      "v0.12.5",
		LocalCommit:       "abc1234",
		InitialHost:       "devbox",
		InitialPresetName: "devbox",
		CrossCompileFn: func(_ context.Context, _, _, outPath string) error {
			hubCompiles++
			return os.WriteFile(outPath, []byte("CROSS-HUB"), 0o755)
		},
		CrossCompileExecutorFn: func(_ context.Context, _, _, outPath string) error {
			execCompiles++
			return os.WriteFile(outPath, []byte("CROSS-EXEC"), 0o755)
		},
		CrossCompileClientFn: func(_ context.Context, _, _, outPath string) error {
			clientCompiles++
			return os.WriteFile(outPath, []byte("CROSS-CLIENT"), 0o755)
		},
	})
	defer m.Close()

	m, cmd := sendKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	m, _ = runCmd(m, cmd)
	if m.Step() != stepBinaryReview {
		t.Fatalf("step = %v, want stepBinaryReview", m.Step())
	}
	if m.compatStatus != remote.CompatOutdated || m.execCompatStatus != remote.CompatOutdated || m.clientCompatStatus != remote.CompatOutdated {
		t.Fatalf("expected SHA-256 mismatch to mark all outdated, got hub=%v exec=%v client=%v", m.compatStatus, m.execCompatStatus, m.clientCompatStatus)
	}
	if !strings.Contains(m.View(), "checksum differs") {
		t.Fatalf("expected checksum mismatch in binary review view:\n%s", m.View())
	}

	// Press Enter to install -> should reuse prepared binaries (still 1 compile each!).
	m, cmd = sendKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	m = drainCmds(m, cmd)
	if m.Step() != stepConfigMissing {
		t.Fatalf("step after install = %v (err=%q), want stepConfigMissing", m.Step(), m.errMsg)
	}
	if hubCompiles != 1 || execCompiles != 1 || clientCompiles != 1 {
		t.Fatalf("expected zero double-compile, got hub=%d exec=%d client=%d", hubCompiles, execCompiles, clientCompiles)
	}

	// 2. Cross-OS without local source or custom hooks displays SHA256Notice on stepBinaryReview.
	m2 := NewModel(Options{
		Runner:            runner,
		SSHConfigPath:     filepath.Join(dir, "ssh_config"),
		LocalConfigPath:   localCfgPath,
		LocalVersion:      "v0.12.5",
		LocalCommit:       "abc1234",
		InitialHost:       "devbox",
		InitialPresetName: "devbox",
	})
	defer m2.Close()
	runner.probeCount = 0
	m2, cmd = sendKey(m2, tea.KeyMsg{Type: tea.KeyEnter})
	m2, _ = runCmd(m2, cmd)
	if m2.Step() != stepBinaryReview {
		t.Fatalf("step = %v, want stepBinaryReview", m2.Step())
	}
	if !strings.Contains(m2.View(), "verified by version/commit only") {
		t.Fatalf("expected cross-OS no-source notice in stepBinaryReview:\n%s", m2.View())
	}

	// 3. Pressing Esc from stepBinaryReview -> stepTarget -> Esc quits and cleans up prepared temp files.
	m3 := NewModel(Options{
		Runner:            runner,
		SSHConfigPath:     filepath.Join(dir, "ssh_config"),
		LocalConfigPath:   localCfgPath,
		LocalVersion:      "v0.12.5",
		LocalCommit:       "abc1234",
		InitialHost:       "devbox",
		InitialPresetName: "devbox",
		CrossCompileFn: func(_ context.Context, _, _, outPath string) error {
			return os.WriteFile(outPath, []byte("CROSS-HUB-ESC"), 0o755)
		},
		CrossCompileExecutorFn: func(_ context.Context, _, _, outPath string) error {
			return os.WriteFile(outPath, []byte("CROSS-EXEC-ESC"), 0o755)
		},
	})
	runner.probeCount = 0
	m3, cmd = sendKey(m3, tea.KeyMsg{Type: tea.KeyEnter})
	m3, _ = runCmd(m3, cmd)
	if m3.prepared == nil || m3.prepared.HubPath == "" || m3.prepared.ExecutorPath == "" {
		t.Fatalf("expected prepared temp files to be populated, got %+v", m3.prepared)
	}
	hubTmp, execTmp := m3.prepared.HubPath, m3.prepared.ExecutorPath
	m3, _ = sendKey(m3, tea.KeyMsg{Type: tea.KeyEsc})
	if m3.Step() != stepTarget {
		t.Fatalf("step after Esc from binary review = %v, want stepTarget", m3.Step())
	}
	m3, _ = sendKey(m3, tea.KeyMsg{Type: tea.KeyEsc})
	if !m3.quitting {
		t.Fatal("expected m3.quitting to be true after Esc on stepTarget")
	}
	if _, err := os.Stat(hubTmp); !os.IsNotExist(err) {
		t.Fatalf("expected temp hub file %s to be deleted on Esc quit", hubTmp)
	}
	if _, err := os.Stat(execTmp); !os.IsNotExist(err) {
		t.Fatalf("expected temp exec file %s to be deleted on Esc quit", execTmp)
	}
}

func TestHubSetupStepInstallingStreamsProgressAndRendersBar(t *testing.T) {
	dir := t.TempDir()
	localCfgPath := filepath.Join(dir, "config.yaml")

	m := NewModel(Options{
		SSHConfigPath:   filepath.Join(dir, "ssh_config"),
		LocalConfigPath: localCfgPath,
		InitialHost:     "devbox",
	})
	m.step = stepInstalling
	m.statusMsg = "Installing..."
	m.width = 80

	// Stage update renders in View().
	updated, _ := m.Update(installStageMsg{stage: "Uploading golemmus-hub (linux/amd64) to /home/a/.local/bin..."})
	m = updated.(Model)
	if !strings.Contains(m.View(), "Uploading golemmus-hub") {
		t.Fatalf("expected stage message in View():\n%s", m.View())
	}

	// Active upload progress renders bar, percentage, transferred/total MiB, and rate.
	total := int64(20 * 1024 * 1024)
	updated, _ = m.Update(installUploadProgressMsg{
		progress: remote.UploadProgress{
			Binary:  "golemmus-hub",
			Sent:    total / 2,
			Total:   total,
			Elapsed: 2 * time.Second,
		},
	})
	m = updated.(Model)
	view := m.View()
	for _, want := range []string{"golemmus-hub", "50.0%", "10.0 / 20.0 MiB", "5.0 MiB/s", "█", "░"} {
		if !strings.Contains(view, want) {
			t.Fatalf("in-flight stepInstalling View() missing %q:\n%s", want, view)
		}
	}

	// Verifying state renders verifying...
	updated, _ = m.Update(installUploadProgressMsg{
		progress: remote.UploadProgress{
			Binary:    "golemmus-hub",
			Sent:      total,
			Total:     total,
			Elapsed:   4 * time.Second,
			Verifying: true,
		},
	})
	m = updated.(Model)
	if !strings.Contains(m.View(), "verifying...") || !strings.Contains(m.View(), "100.0%") {
		t.Fatalf("verifying stepInstalling View() missing expected text:\n%s", m.View())
	}

	// Done moves binary into completedUploads list and clears activeUpload.
	updated, _ = m.Update(installUploadProgressMsg{
		progress: remote.UploadProgress{
			Binary:  "golemmus-hub",
			Sent:    total,
			Total:   total,
			Elapsed: 4 * time.Second,
			Done:    true,
		},
	})
	m = updated.(Model)
	if m.activeUpload != nil || len(m.completedUploads) != 1 {
		t.Fatalf("expected 1 completed upload and nil activeUpload, got active=%v completed=%v", m.activeUpload, m.completedUploads)
	}
	if !strings.Contains(m.View(), "✓ golemmus-hub (20.0 MiB)") {
		t.Fatalf("expected completed binary checkmark in View():\n%s", m.View())
	}

	// Narrow width and 0-byte total render cleanly without panicking.
	m.width = 40
	updated, _ = m.Update(installUploadProgressMsg{
		progress: remote.UploadProgress{
			Binary: "golemmus-executor",
			Sent:   0,
			Total:  0,
		},
	})
	m = updated.(Model)
	narrowView := m.View()
	if !strings.Contains(narrowView, "golemmus-executor") || !strings.Contains(narrowView, "0.0%") {
		t.Fatalf("unexpected narrow zero-total View():\n%s", narrowView)
	}
}

func TestHubSetupInstallStreamingEndToEndAndCtrlCCancel(t *testing.T) {
	dir := t.TempDir()
	localBin := filepath.Join(dir, "golemmus-hub")
	localExec := filepath.Join(dir, "golemmus-executor")
	localClient := filepath.Join(dir, "golemmus")
	for _, p := range []string{localBin, localExec, localClient} {
		if err := os.WriteFile(p, bytes.Repeat([]byte("X"), 4096), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	runner := &fakeWizardRunner{
		probeBefore: strings.Join([]string{
			"OS=" + runtime.GOOS,
			"ARCH=" + runtime.GOARCH,
			"BIN_DIR=/home/alice/.local/bin",
			"BIN_PATH=/home/alice/.local/bin/golemmus-hub",
			"BIN_EXISTS=0",
			"EXEC_PATH=/home/alice/.local/bin/golemmus-executor",
			"EXEC_EXISTS=0",
			"CLIENT_PATH=/home/alice/.local/bin/golemmus",
			"CLIENT_EXISTS=0",
			"CFG_PATH=/home/alice/.config/golemmus/config.yaml",
			"CFG_EXISTS=0",
		}, "\n"),
		probeAfter: strings.Join([]string{
			"OS=" + runtime.GOOS,
			"ARCH=" + runtime.GOARCH,
			"BIN_DIR=/home/alice/.local/bin",
			"BIN_PATH=/home/alice/.local/bin/golemmus-hub",
			"BIN_EXISTS=1",
			`VER_JSON={"version":"v0.12.5","commit":"abc1234","protocol":1}`,
			"EXEC_PATH=/home/alice/.local/bin/golemmus-executor",
			"EXEC_EXISTS=1",
			"EXEC_VER=v0.12.5 (abc1234)",
			"CLIENT_PATH=/home/alice/.local/bin/golemmus",
			"CLIENT_EXISTS=1",
			"CLIENT_VER=v0.12.5 (abc1234)",
			"CFG_PATH=/home/alice/.config/golemmus/config.yaml",
			"CFG_EXISTS=0",
		}, "\n"),
	}

	m := NewModel(Options{
		Runner:            runner,
		SSHConfigPath:     filepath.Join(dir, "ssh_config"),
		LocalConfigPath:   filepath.Join(dir, "config.yaml"),
		LocalHubPath:      localBin,
		LocalExecutorPath: localExec,
		LocalClientPath:   localClient,
		LocalVersion:      "v0.12.5",
		LocalCommit:       "abc1234",
		InitialHost:       "devbox",
	})

	// Probe -> stepBinaryReview -> Enter starts streaming install.
	m, cmd := sendKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	m, _ = runCmd(m, cmd)
	m, cmd = sendKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.Step() != stepInstalling {
		t.Fatalf("step = %v, want stepInstalling", m.Step())
	}

	// Step through streamed messages and verify we observe completed uploads before landing on stepConfigMissing.
	sawCompleted := false
	for cmd != nil {
		m, cmd = runCmd(m, cmd)
		if len(m.completedUploads) > 0 {
			sawCompleted = true
		}
	}
	if !sawCompleted {
		t.Fatal("expected streamed completedUploads during stepInstalling")
	}
	if m.Step() != stepConfigMissing {
		t.Fatalf("final step = %v (err=%q), want stepConfigMissing", m.Step(), m.errMsg)
	}

	// Verify ctrl+c during stepInstalling cancels the in-flight install context cleanly.
	ctxCancelled := make(chan struct{})
	blockingRunner := &blockingInstallRunner{
		probeOut: runner.probeBefore,
		onUpload: func(ctx context.Context) error {
			<-ctx.Done()
			close(ctxCancelled)
			return ctx.Err()
		},
	}
	m2 := NewModel(Options{
		Runner:            blockingRunner,
		SSHConfigPath:     filepath.Join(dir, "ssh_config"),
		LocalConfigPath:   filepath.Join(dir, "config.yaml"),
		LocalHubPath:      localBin,
		LocalExecutorPath: localExec,
		LocalClientPath:   localClient,
		LocalVersion:      "v0.12.5",
		LocalCommit:       "abc1234",
		InitialHost:       "devbox",
	})
	m2, cmd = sendKey(m2, tea.KeyMsg{Type: tea.KeyEnter})
	m2, _ = runCmd(m2, cmd)
	m2, _ = sendKey(m2, tea.KeyMsg{Type: tea.KeyEnter})
	if m2.Step() != stepInstalling {
		t.Fatalf("m2 step = %v, want stepInstalling", m2.Step())
	}
	m2, _ = sendKey(m2, tea.KeyMsg{Type: tea.KeyCtrlC})
	if !m2.quitting {
		t.Fatal("expected m2.quitting after ctrl+c")
	}
	select {
	case <-ctxCancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("expected in-flight install context to be cancelled on ctrl+c")
	}
}

type blockingInstallRunner struct {
	probeOut string
	onUpload func(ctx context.Context) error
}

func (b *blockingInstallRunner) RunSSH(ctx context.Context, _ remote.Target, script string, _ io.Reader) (remote.SSHResult, error) {
	if strings.Contains(script, "uname -s") {
		return remote.SSHResult{Stdout: b.probeOut}, nil
	}
	return remote.SSHResult{}, b.onUpload(ctx)
}

func (b *blockingInstallRunner) StartSSHStream(_ context.Context, _ remote.Target, _ string) (io.ReadWriteCloser, error) {
	return nil, io.EOF
}

func TestHubSetupInstallSkipsUpToDateBinaryAndDaemonShutdown(t *testing.T) {
	dir := t.TempDir()
	localHub := filepath.Join(dir, "golemmus-hub")
	localExec := filepath.Join(dir, "golemmus-executor")
	localClient := filepath.Join(dir, "golemmus")
	for _, p := range []string{localHub, localExec, localClient} {
		if err := os.WriteFile(p, []byte("BIN-BYTES"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	runner := &fakeWizardRunner{
		probeBefore: strings.Join([]string{
			"OS=" + runtime.GOOS,
			"ARCH=" + runtime.GOARCH,
			"BIN_DIR=/home/alice/.local/bin",
			"BIN_PATH=/home/alice/.local/bin/golemmus-hub",
			"BIN_EXISTS=1",
			`VER_JSON={"version":"v0.12.5","commit":"abc1234","protocol":1}`,
			"EXEC_PATH=/home/alice/.local/bin/golemmus-executor",
			"EXEC_EXISTS=0",
			"EXEC_VER=",
			"CLIENT_PATH=/home/alice/.local/bin/golemmus",
			"CLIENT_EXISTS=0",
			"CLIENT_VER=",
			"CFG_PATH=/home/alice/.config/golemmus/config.yaml",
			"CFG_EXISTS=0",
		}, "\n"),
		probeAfter: strings.Join([]string{
			"OS=" + runtime.GOOS,
			"ARCH=" + runtime.GOARCH,
			"BIN_DIR=/home/alice/.local/bin",
			"BIN_PATH=/home/alice/.local/bin/golemmus-hub",
			"BIN_EXISTS=1",
			`VER_JSON={"version":"v0.12.5","commit":"abc1234","protocol":1}`,
			"EXEC_PATH=/home/alice/.local/bin/golemmus-executor",
			"EXEC_EXISTS=1",
			"EXEC_VER=v0.12.5 (abc1234)",
			"CLIENT_PATH=/home/alice/.local/bin/golemmus",
			"CLIENT_EXISTS=1",
			"CLIENT_VER=v0.12.5 (abc1234)",
			"CFG_PATH=/home/alice/.config/golemmus/config.yaml",
			"CFG_EXISTS=0",
		}, "\n"),
	}

	m := NewModel(Options{
		Runner:            runner,
		SSHConfigPath:     filepath.Join(dir, "ssh_config"),
		LocalConfigPath:   filepath.Join(dir, "config.yaml"),
		LocalHubPath:      localHub,
		LocalExecutorPath: localExec,
		LocalClientPath:   localClient,
		LocalVersion:      "v0.12.5",
		LocalCommit:       "abc1234",
		InitialHost:       "devbox",
	})

	// Probe -> stepBinaryReview (hub is up_to_date, executor and client are missing).
	m, cmd := sendKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	m, _ = runCmd(m, cmd)
	if m.Step() != stepBinaryReview {
		t.Fatalf("step = %v, want stepBinaryReview", m.Step())
	}
	if m.compatStatus != remote.CompatUpToDate || m.execCompatStatus != remote.CompatMissing || m.clientCompatStatus != remote.CompatMissing {
		t.Fatalf("unexpected compat statuses: hub=%v exec=%v client=%v", m.compatStatus, m.execCompatStatus, m.clientCompatStatus)
	}

	// Enter -> stepInstalling -> skips golemmus-hub, installs executor and client, skips daemon shutdown, lands on stepConfigMissing.
	m, cmd = sendKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.Step() != stepInstalling {
		t.Fatalf("step = %v, want stepInstalling", m.Step())
	}
	m = drainCmds(m, cmd)
	if m.Step() != stepConfigMissing {
		t.Fatalf("after install: step=%v err=%q, want stepConfigMissing", m.Step(), m.errMsg)
	}
	if got := strings.Join(runner.uploadedBins, ","); got != "golemmus-executor,golemmus" {
		t.Fatalf("uploaded binaries = %q, want %q", got, "golemmus-executor,golemmus")
	}
	if runner.shutdownCalled {
		t.Fatal("must not call ShutdownRemoteDaemon when golemmus-hub was skipped")
	}
}
