package component

import (
	"fmt"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/executor/ssh"
)

func TestExecutorsPopupSelectModeListsLocalHistoryAndSetup(t *testing.T) {
	profiles := []db.RemoteExecutorProfile{
		{ID: "profile-1", Host: "prod", User: "deploy"},
		{ID: "profile-2", Host: "db", User: "ops", Nickname: "database"},
	}
	model := NewExecutorsPopupModel(profiles, "profile-1", nil)
	model.selected = 0
	view := strings.Join(strings.Fields(model.View()), " ")
	for _, value := range []string{"local", "Run tools on this machine", "deploy@prod", "database (ops@db)", "+ Setup remote executor"} {
		if !strings.Contains(view, value) {
			t.Fatalf("executor popup missing %q in %q", value, view)
		}
	}
	_, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if got, ok := cmd().(ExecutorsPopupSelectLocalMsg); !ok {
		t.Fatalf("Enter on local = %#v, want local selection", got)
	}

	model.selected = 1
	_, cmd = model.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	if got, ok := cmd().(ExecutorsPopupDeleteProfileMsg); !ok || got.ProfileID != "profile-1" {
		t.Fatalf("delete saved profile = %#v", got)
	}

	model.selected = len(model.Options()) - 1
	model, cmd = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if model.Mode != ExecutorsModeSetup || cmd != nil {
		t.Fatalf("setup option: mode=%v cmd=%v", model.Mode, cmd)
	}
}

func TestExecutorsPopupSelectionScrollsThroughLongHistory(t *testing.T) {
	profiles := make([]db.RemoteExecutorProfile, 8)
	for i := range profiles {
		profiles[i] = db.RemoteExecutorProfile{ID: fmt.Sprintf("profile-%d", i), Host: fmt.Sprintf("host-%d", i), User: "deploy"}
	}
	model := NewExecutorsPopupModel(profiles, "local", nil)
	model.Height = 8
	for i := 0; i < 5; i++ {
		model, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	}
	view := strings.Join(strings.Fields(model.View()), " ")
	if !strings.Contains(view, "deploy@host-4") || strings.Contains(view, "deploy@host-0") {
		t.Fatalf("selection did not scroll into view: %q", view)
	}
}

func TestExecutorsPopupSetupModeSSHConfigHintsAndFields(t *testing.T) {
	model := NewExecutorsPopupModel(nil, "local", []ssh.HostEntry{
		{Alias: "prod-api", HostName: "10.0.0.1", User: "deploy", IdentityFile: "~/.ssh/prod"},
		{Alias: "prod-db", User: "db"},
	})
	model.Mode = ExecutorsModeSetup
	_, cmd := model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("prod")})
	if cmd == nil {
		t.Fatal("typing hostname did not produce update command")
	}
	view := strings.Join(strings.Fields(model.View()), " ")
	if !strings.Contains(view, "deploy@prod-api") || !strings.Contains(view, "prod-db") {
		t.Fatalf("SSH config hints missing: %q", view)
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyTab})
	if model.Hostname != "prod-api" || model.User != "deploy" || model.KeyFile != "~/.ssh/prod" {
		t.Fatalf("selected SSH hint = host %q, user %q", model.Hostname, model.User)
	}
	for _, field := range []string{"user", "keyfile", "nickname"} {
		if got := model.FocusedField(); got != field {
			t.Fatalf("focused field = %q, want %q", got, field)
		}
		model, _ = model.Update(tea.KeyMsg{Type: tea.KeyTab})
	}
	model.Nickname = "deploy target"
	_, cmd = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if got, ok := cmd().(ExecutorsPopupStartSetupConnectMsg); !ok || got.Host != "prod-api" || got.User != "deploy" || got.Nickname != "deploy target" {
		t.Fatalf("setup connect message = %#v", got)
	}
}

func TestExecutorsPopupWorkDirModeAndConfirmCreateDir(t *testing.T) {
	model := NewExecutorsPopupModel(nil, "local", nil)
	model.ConnectingLabel = "local test"
	model.SetWorkingDirectory(db.RemoteExecutorProfile{LastWorkDir: "/workspace"})
	model.Directories = []string{"/workspace/project", "/workspace/shared"}
	model.ExactExists = true
	_, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if got, ok := cmd().(ExecutorsPopupWorkDirChosenMsg); !ok || got.Path != "/workspace" || got.CreateIfMissing {
		t.Fatalf("existing directory selection = %#v", got)
	}

	model.setWorkDirInput("/workspace/new")
	model.ExactExists = false
	model, cmd = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")})
	if got, ok := cmd().(ExecutorsPopupWorkDirQueryMsg); !ok || got.Prefix != "/workspace/newx" {
		t.Fatalf("directory query = %#v", got)
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if model.Mode != ExecutorsModeConfirmCreateDir || !strings.Contains(strings.Join(strings.Fields(model.View()), " "), `Directory "/workspace/newx" does not exist`) {
		t.Fatalf("missing directory did not prompt for creation: mode=%v view=%q", model.Mode, model.View())
	}
	if !strings.Contains(model.View(), "Yes, create directory") || !strings.Contains(model.View(), "No, go back") {
		t.Fatalf("create confirmation choices missing: %q", model.View())
	}
	_, cmd = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if got, ok := cmd().(ExecutorsPopupWorkDirChosenMsg); !ok || got.Path != "/workspace/newx" || !got.CreateIfMissing {
		t.Fatalf("create directory selection = %#v", got)
	}
}

func TestExecutorsPopupDirectorySuggestionsScroll(t *testing.T) {
	model := NewExecutorsPopupModel(nil, "local", nil)
	model.SetWorkingDirectory(db.RemoteExecutorProfile{LastWorkDir: "/workspace"})
	model.Height = 8
	directories := []string{"/workspace/0", "/workspace/1", "/workspace/2", "/workspace/3", "/workspace/4", "/workspace/5"}
	model.SetDirectories(directories, true)
	for i := 0; i < 6; i++ {
		model, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	}
	view := strings.Join(strings.Fields(model.View()), " ")
	if !strings.Contains(view, "/workspace/5") || strings.Contains(view, "/workspace/0") {
		t.Fatalf("directory selection did not scroll into view: %q", view)
	}
}

func TestExecutorsPopupEscapeBehaviorAcrossModes(t *testing.T) {
	for _, test := range []struct {
		name         string
		mode         ExecutorsPopupMode
		wantMode     ExecutorsPopupMode
		wantCloseMsg bool
	}{
		{name: "select", mode: ExecutorsModeSelect, wantMode: ExecutorsModeSelect, wantCloseMsg: true},
		{name: "setup", mode: ExecutorsModeSetup, wantMode: ExecutorsModeSelect},
		{name: "connecting", mode: ExecutorsModeConnecting, wantMode: ExecutorsModeConnecting, wantCloseMsg: true},
		{name: "workdir", mode: ExecutorsModeWorkDir, wantMode: ExecutorsModeWorkDir, wantCloseMsg: true},
		{name: "confirm", mode: ExecutorsModeConfirmCreateDir, wantMode: ExecutorsModeWorkDir},
	} {
		t.Run(test.name, func(t *testing.T) {
			model := NewExecutorsPopupModel(nil, "local", nil)
			model.Mode = test.mode
			model.WorkDir = "/missing"
			updated, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEsc})
			if updated.Mode != test.wantMode {
				t.Fatalf("Esc mode = %v, want %v", updated.Mode, test.wantMode)
			}
			if test.wantCloseMsg {
				if cmd == nil {
					t.Fatal("Esc emitted no close command")
				}
				if _, ok := cmd().(ExecutorsPopupCloseMsg); !ok {
					t.Fatalf("Esc close command returned %T", cmd())
				}
			} else if cmd != nil {
				t.Fatalf("Esc transition unexpectedly emitted %T", cmd())
			}
		})
	}
}
