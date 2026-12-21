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

func TestExecutorsPopupHidesLocalWhenDisallowed(t *testing.T) {
	model := NewExecutorsPopupModel(nil, "default-devcontainer", nil)
	model.SetAllowLocal(false)
	model.SetSandboxProfiles([]db.LightSandboxProfile{
		{ID: "default-devcontainer", Name: "Default Devcontainer", SourceType: db.SandboxSourceImage, ImageRef: "ghcr.io/golemmus/devcontainer:latest"},
	}, "")

	for _, opt := range model.Options() {
		if opt.IsLocal || opt.ID == "local" {
			t.Fatalf("unexpected local option when AllowLocal=false: %+v", opt)
		}
	}
	view := strings.Join(strings.Fields(model.View()), " ")
	if strings.Contains(view, "Run tools on this machine") {
		t.Fatalf("expected local option hidden from view, got: %q", view)
	}
	if !strings.Contains(view, "Default Devcontainer") {
		t.Fatalf("expected built-in default sandbox profile in view, got: %q", view)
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
		{name: "create_sandbox", mode: ExecutorsModeCreateSandbox, wantMode: ExecutorsModeSelect},
		{name: "sandbox_mounts", mode: ExecutorsModeSandboxMounts, wantMode: ExecutorsModeSelect},
		{name: "sandbox_path_action", mode: ExecutorsModeSandboxPathAction, wantMode: ExecutorsModeSandboxMounts},
		{name: "sandbox_edit_path", mode: ExecutorsModeSandboxEditPath, wantMode: ExecutorsModeSandboxMounts},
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

func TestExecutorsPopupCreateSandboxImageAndContainerfile(t *testing.T) {
	model := NewExecutorsPopupModel(nil, "local", nil)
	view := strings.Join(strings.Fields(model.View()), " ")
	if !strings.Contains(view, "+ Create new light sandbox executor") {
		t.Fatalf("missing create light sandbox option in %q", view)
	}

	// Select "+ Create new light sandbox executor" (row 1 when no profiles exist).
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	var cmd tea.Cmd
	model, cmd = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if model.Mode != ExecutorsModeCreateSandbox || cmd != nil {
		t.Fatalf("enter create sandbox: mode=%v cmd=%v", model.Mode, cmd)
	}

	// Default source is Image URL: Tab -> Image input, enter URL, Tab -> Name input, enter name, Enter -> emit create msg.
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyTab})
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("ghcr.io/org/go-dev:latest")})
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyTab})
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("Go Development")})
	model, cmd = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("Enter on valid image sandbox form returned nil cmd")
	}
	createMsg, ok := cmd().(ExecutorsPopupCreateSandboxMsg)
	if !ok {
		t.Fatalf("create cmd msg = %#v, want ExecutorsPopupCreateSandboxMsg", cmd())
	}
	if createMsg.Name != "Go Development" || createMsg.SourceType != db.SandboxSourceImage || createMsg.ImageRef != "ghcr.io/org/go-dev:latest" || createMsg.ContainerfilePath != "" {
		t.Fatalf("unexpected create msg: %+v", createMsg)
	}

	// Simulate saving profile and reloading into selector highlighting the newly created sandbox.
	saved := db.LightSandboxProfile{
		ID:         "sandbox-go",
		Name:       "Go Development",
		SourceType: db.SandboxSourceImage,
		ImageRef:   "ghcr.io/org/go-dev:latest",
	}
	model.SetSandboxProfiles([]db.LightSandboxProfile{saved}, saved.ID)
	if model.Mode != ExecutorsModeSelect {
		t.Fatalf("Mode after SetSandboxProfiles = %v, want ExecutorsModeSelect", model.Mode)
	}
	options := model.Options()
	if model.selected < 0 || model.selected >= len(options) || options[model.selected].Label != "Go Development (Light Sandbox)" {
		t.Fatalf("highlighted option = %+v (idx %d), want Go Development (Light Sandbox)", options, model.selected)
	}

	// Enter on "<Name> (Light Sandbox)" emits ExecutorsPopupSelectSandboxMsg.
	_, cmd = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("Enter on sandbox profile emitted nil cmd")
	}
	if selectMsg, ok := cmd().(ExecutorsPopupSelectSandboxMsg); !ok || selectMsg.Profile.ID != saved.ID {
		t.Fatalf("select sandbox msg = %#v", cmd())
	}

	// Deleting a non-active sandbox profile emits ExecutorsPopupDeleteSandboxMsg; active sandbox is protected.
	_, cmd = model.Update(tea.KeyMsg{Type: tea.KeyDelete})
	if cmd == nil {
		t.Fatal("Delete on non-active sandbox profile emitted nil cmd")
	}
	if delMsg, ok := cmd().(ExecutorsPopupDeleteSandboxMsg); !ok || delMsg.ProfileID != saved.ID {
		t.Fatalf("delete sandbox msg = %#v", cmd())
	}
	model.ActiveID = saved.ID
	_, cmd = model.Update(tea.KeyMsg{Type: tea.KeyDelete})
	if cmd != nil {
		t.Fatalf("Delete on active sandbox profile unexpectedly emitted %#v", cmd())
	}
	model.ActiveID = "local"

	// Re-enter Create Sandbox mode, toggle Source to Containerfile with Space, and Tab-complete Containerfile path.
	for i, opt := range model.Options() {
		if opt.Label == "+ Create new light sandbox executor" {
			model.selected = i
			break
		}
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if model.Mode != ExecutorsModeCreateSandbox {
		t.Fatalf("mode = %v, want ExecutorsModeCreateSandbox", model.Mode)
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeySpace})
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyTab})
	model, cmd = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("~/containers/Go")})
	if cmd == nil {
		t.Fatal("typing Containerfile path did not emit local path query")
	}
	if query, ok := cmd().(ExecutorsPopupLocalPathQueryMsg); !ok || query.Prefix != "~/containers/Go" || query.DirsOnly {
		t.Fatalf("local path query = %#v", cmd())
	}
	model.SetLocalPathSuggestions("~/containers/Go", []string{"~/containers/GoContainerfile"}, false, false)
	model, cmd = model.Update(tea.KeyMsg{Type: tea.KeyTab})
	if cmd == nil {
		t.Fatal("Tab completion on Containerfile path did not re-query completed path")
	}
	if query, ok := cmd().(ExecutorsPopupLocalPathQueryMsg); !ok || query.Prefix != "~/containers/GoContainerfile" {
		t.Fatalf("completed path query = %#v", cmd())
	}
	model.SetLocalPathSuggestions("~/containers/GoContainerfile", []string{"~/containers/GoContainerfile"}, true, false)

	// Next Tab advances to Name field since path cannot complete further.
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyTab})
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("Custom CF")})
	model, cmd = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("Enter on Containerfile sandbox form returned nil cmd")
	}
	cfMsg, ok := cmd().(ExecutorsPopupCreateSandboxMsg)
	if !ok || cfMsg.Name != "Custom CF" || cfMsg.SourceType != db.SandboxSourceContainerfile || cfMsg.ContainerfilePath != "~/containers/GoContainerfile" || cfMsg.ImageRef != "" {
		t.Fatalf("Containerfile create msg = %#v", cmd())
	}
}

func TestExecutorsPopupSandboxMountsAddReadOnlyEditDeleteFinish(t *testing.T) {
	profile := db.LightSandboxProfile{
		ID:         "sandbox-go",
		Name:       "Go Development",
		SourceType: db.SandboxSourceImage,
		ImageRef:   "ghcr.io/org/go-dev:latest",
	}
	model := NewExecutorsPopupModel(nil, "local", nil)
	model.OpenSandboxMounts(profile, "/work/app", nil)
	if model.Mode != ExecutorsModeSandboxMounts {
		t.Fatalf("mode = %v, want ExecutorsModeSandboxMounts", model.Mode)
	}
	view := strings.Join(strings.Fields(model.View()), " ")
	for _, want := range []string{"Go Development (Light Sandbox)", "/work/app (workdir)", "+ Add path", "[ Finish ]"} {
		if !strings.Contains(view, want) {
			t.Fatalf("mounts view missing %q in %q", want, view)
		}
	}

	// Del on row 0 (workdir) must be a no-op.
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyDelete})
	if !strings.Contains(model.View(), "/work/app (workdir)") {
		t.Fatalf("Del on row 0 unexpectedly removed workdir: %q", model.View())
	}

	// Enter on row 0 opens Edit Mount Path with DirsOnly = true.
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if model.Mode != ExecutorsModeSandboxEditPath {
		t.Fatalf("Enter on row 0 mode = %v, want ExecutorsModeSandboxEditPath", model.Mode)
	}
	var cmd tea.Cmd
	_, cmd = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("Enter on row 0 edit path returned nil cmd")
	}
	if valMsg, ok := cmd().(ExecutorsPopupValidateLocalPathMsg); !ok || valMsg.EditIndex != 0 || !valMsg.DirsOnly || valMsg.RawPath != "/work/app" {
		t.Fatalf("row 0 validate msg = %#v", cmd())
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if model.Mode != ExecutorsModeSandboxMounts {
		t.Fatalf("Esc from edit path mode = %v, want ExecutorsModeSandboxMounts", model.Mode)
	}

	// Move down to "+ Add path" and press Enter.
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if model.Mode != ExecutorsModeSandboxEditPath {
		t.Fatalf("Add path mode = %v, want ExecutorsModeSandboxEditPath", model.Mode)
	}

	// Type "~/.config/someapp/conf" -> Tab completes to "~/.config/someapp/config.json" -> Tab moves to Read-only -> Space checks [x] -> Tab moves to [ Save ] -> Enter validates.
	model, cmd = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("~/.config/someapp/conf")})
	if cmd == nil {
		t.Fatal("typing mount path emitted nil query cmd")
	}
	if q, ok := cmd().(ExecutorsPopupLocalPathQueryMsg); !ok || q.Prefix != "~/.config/someapp/conf" || q.DirsOnly {
		t.Fatalf("mount path query = %#v", cmd())
	}
	model.SetLocalPathSuggestions("~/.config/someapp/conf", []string{"~/.config/someapp/config.json"}, false, false)

	model, cmd = model.Update(tea.KeyMsg{Type: tea.KeyTab})
	if cmd == nil {
		t.Fatal("Tab completion emitted nil query cmd")
	}
	if q, ok := cmd().(ExecutorsPopupLocalPathQueryMsg); !ok || q.Prefix != "~/.config/someapp/config.json" {
		t.Fatalf("post-Tab query = %#v", cmd())
	}
	model.SetLocalPathSuggestions("~/.config/someapp/config.json", []string{"~/.config/someapp/config.json"}, true, false)

	// Next Tab moves focus to Read-only checkbox; Space checks [x]; next Tab moves to [ Save ].
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyTab})
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeySpace})
	if !strings.Contains(model.View(), "[x]") {
		t.Fatalf("Read-only checkbox did not toggle to [x]: %q", model.View())
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyTab})
	model, cmd = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("Enter on [ Save ] emitted nil cmd")
	}
	valMsg, ok := cmd().(ExecutorsPopupValidateLocalPathMsg)
	if !ok || valMsg.RawPath != "~/.config/someapp/config.json" || !valMsg.ReadOnly || valMsg.EditIndex != -1 || valMsg.DirsOnly {
		t.Fatalf("validate msg = %#v", cmd())
	}

	// Inline validation error stays in popup.
	model.SetValidationError("mount path does not exist on host")
	if model.Mode != ExecutorsModeSandboxEditPath || !strings.Contains(model.View(), "mount path does not exist on host") {
		t.Fatalf("validation error not shown inline: mode=%v view=%q", model.Mode, model.View())
	}

	// Applying validated mount returns to mount list showing (ro).
	resolvedConf := "/home/tester/.config/someapp/config.json"
	model.ApplyValidatedMountPath(db.SandboxMount{Path: resolvedConf, ReadOnly: true}, -1)
	if model.Mode != ExecutorsModeSandboxMounts {
		t.Fatalf("mode after ApplyValidatedMountPath = %v, want ExecutorsModeSandboxMounts", model.Mode)
	}
	if !strings.Contains(model.View(), resolvedConf+" (ro)") {
		t.Fatalf("mount row missing (ro) in %q", model.View())
	}

	// Add a temporary extra mount "/tmp/extra-cache", edit it to toggle ReadOnly, then delete it via action menu and via Del.
	model.ApplyValidatedMountPath(db.SandboxMount{Path: "/tmp/extra-cache", ReadOnly: false}, -1)
	model.selected = 0
	// Navigate to row 2 ("/tmp/extra-cache"), press Enter to open action menu, choose Edit path (option 0).
	model.OpenSandboxMounts(profile, "/work/app", []db.SandboxMount{
		{Path: "/work/app", ReadOnly: false},
		{Path: resolvedConf, ReadOnly: true},
		{Path: "/tmp/extra-cache", ReadOnly: false},
	})
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if model.Mode != ExecutorsModeSandboxPathAction {
		t.Fatalf("Enter on extra mount mode = %v, want ExecutorsModeSandboxPathAction", model.Mode)
	}
	// Option 0 = Edit path: toggle ReadOnly via Ctrl+R and press Enter to validate/save.
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if model.Mode != ExecutorsModeSandboxEditPath {
		t.Fatalf("Edit path action mode = %v, want ExecutorsModeSandboxEditPath", model.Mode)
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlR})
	model, cmd = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if editVal, ok := cmd().(ExecutorsPopupValidateLocalPathMsg); !ok || editVal.EditIndex != 2 || !editVal.ReadOnly {
		t.Fatalf("edited mount validate msg = %#v", cmd())
	}
	model.ApplyValidatedMountPath(db.SandboxMount{Path: "/tmp/extra-cache", ReadOnly: true}, 2)
	if !strings.Contains(model.View(), "/tmp/extra-cache (ro)") {
		t.Fatalf("edited mount missing (ro) in %q", model.View())
	}

	// Delete "/tmp/extra-cache" via Enter action menu ("Remove path").
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if model.Mode != ExecutorsModeSandboxPathAction {
		t.Fatalf("mode = %v, want ExecutorsModeSandboxPathAction", model.Mode)
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown}) // Remove path
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if model.Mode != ExecutorsModeSandboxMounts || strings.Contains(model.View(), "/tmp/extra-cache") {
		t.Fatalf("Remove path action failed: mode=%v view=%q", model.Mode, model.View())
	}

	// Re-add "/tmp/extra-del" and delete directly via Del key.
	model.ApplyValidatedMountPath(db.SandboxMount{Path: "/tmp/extra-del", ReadOnly: false}, -1)
	if !strings.Contains(model.View(), "/tmp/extra-del") {
		t.Fatalf("re-added mount missing: %q", model.View())
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyDelete})
	if strings.Contains(model.View(), "/tmp/extra-del") {
		t.Fatalf("Del key did not remove extra mount: %q", model.View())
	}

	// Navigate to "[ Finish ]" and press Enter.
	// Rows now: 0=/work/app, 1=resolvedConf, 2=+ Add path, 3=[ Finish ].
	for i := 0; i < 5; i++ {
		model, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	}
	_, cmd = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("Enter on [ Finish ] emitted nil cmd")
	}
	finishMsg, ok := cmd().(ExecutorsPopupFinishSandboxMsg)
	if !ok {
		t.Fatalf("Finish msg = %#v, want ExecutorsPopupFinishSandboxMsg", cmd())
	}
	if finishMsg.Profile.ID != profile.ID || finishMsg.WorkDir != "/work/app" {
		t.Fatalf("unexpected finish profile/workdir: %+v", finishMsg)
	}
	wantMounts := []db.SandboxMount{
		{Path: "/work/app", ReadOnly: false},
		{Path: resolvedConf, ReadOnly: true},
	}
	if len(finishMsg.Mounts) != len(wantMounts) || finishMsg.Mounts[0] != wantMounts[0] || finishMsg.Mounts[1] != wantMounts[1] {
		t.Fatalf("Finish mounts = %+v, want %+v", finishMsg.Mounts, wantMounts)
	}
}

func TestExecutorsPopupApplyValidatedMountPathDeduplicatesEditedRow(t *testing.T) {
	profile := db.LightSandboxProfile{
		ID:         "sandbox-go",
		Name:       "Go Development",
		SourceType: db.SandboxSourceImage,
		ImageRef:   "ghcr.io/org/go-dev:latest",
	}
	model := NewExecutorsPopupModel(nil, "local", nil)
	model.OpenSandboxMounts(profile, "/work/app", []db.SandboxMount{
		{Path: "/work/app", ReadOnly: false},
		{Path: "/tmp/a", ReadOnly: false},
		{Path: "/tmp/b", ReadOnly: false},
	})

	// Editing row 2 ("/tmp/b") to match existing row 1 ("/tmp/a", ReadOnly: true) deduplicates to 2 mounts.
	model.ApplyValidatedMountPath(db.SandboxMount{Path: "/tmp/a", ReadOnly: true}, 2)
	if len(model.SandboxMounts) != 2 || model.SandboxMounts[0] != (db.SandboxMount{Path: "/work/app", ReadOnly: false}) || model.SandboxMounts[1] != (db.SandboxMount{Path: "/tmp/a", ReadOnly: true}) {
		t.Fatalf("editing row 2 onto row 1 did not deduplicate: %+v", model.SandboxMounts)
	}

	// Editing row 0 ("/work/app") to match existing row 1 ("/tmp/a", ReadOnly: false) updates workdir row 0 and removes duplicate row 1.
	model.ApplyValidatedMountPath(db.SandboxMount{Path: "/tmp/a", ReadOnly: false}, 0)
	if len(model.SandboxMounts) != 1 || model.SandboxMounts[0] != (db.SandboxMount{Path: "/tmp/a", ReadOnly: false}) || model.SandboxWorkDir != "/tmp/a" {
		t.Fatalf("editing row 0 onto row 1 did not deduplicate workdir: mounts=%+v workdir=%q", model.SandboxMounts, model.SandboxWorkDir)
	}
}
