package tui

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

// scriptedExecutorHub answers the Phase 5 executor RPCs on a fakeHub stream so
// the TUI's hub-path executor flow can be driven end to end: saved profiles,
// a virtual remote filesystem, and canned switch states. It records every
// method it served so the RPC sequence itself is assertable.
type scriptedExecutorHub struct {
	t          *testing.T
	fake       *fakeHub
	client     *RemoteAgentClient
	mu         sync.Mutex
	allowLocal bool
	calls      []string
	profiles   []wire.ExecutorProfileInfo
	hints      []wire.ExecutorHostHint
	children   map[string][]string
	known      map[string]bool
	created    wire.ExecutorsCreateParams
	createdDir string
}

func newScriptedExecutorHub(t *testing.T) *scriptedExecutorHub {
	t.Helper()
	fake, client := newFakeHub(t)
	h := &scriptedExecutorHub{
		t:          t,
		fake:       fake,
		client:     client,
		allowLocal: true,
		children:   map[string][]string{"~/": {"~/workspace"}},
		known:      map[string]bool{"~/": true, "~/workspace": true},
	}
	done := make(chan struct{})
	t.Cleanup(func() {
		close(done)
		_ = client.Close()
	})
	go h.serve(done)
	return h
}

func (h *scriptedExecutorHub) record(method string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, method)
}

func (h *scriptedExecutorHub) servedCalls() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.calls...)
}

func (h *scriptedExecutorHub) addProfile(profile wire.ExecutorProfileInfo, directories []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.profiles = append(h.profiles, profile)
	h.children[profile.LastWorkDir] = directories
	h.known[profile.LastWorkDir] = true
	for _, directory := range directories {
		h.known[directory] = true
	}
}

func (h *scriptedExecutorHub) serve(done <-chan struct{}) {
	for {
		select {
		case request := <-h.fake.requests:
			h.respond(request)
		case <-done:
			return
		}
	}
}

func (h *scriptedExecutorHub) respond(request wire.Request) {
	h.record(request.Method)
	var result any
	switch request.Method {
	case wire.MethodCommandsList:
		result = []string{}
	case wire.MethodExecutorsList:
		h.mu.Lock()
		result = wire.ExecutorsListResult{
			AllowLocal: h.allowLocal,
			Profiles:   append([]wire.ExecutorProfileInfo(nil), h.profiles...),
			Hints:      append([]wire.ExecutorHostHint(nil), h.hints...),
		}
		h.mu.Unlock()
	case wire.MethodExecutorsHints:
		h.mu.Lock()
		result = wire.ExecutorsHintsResult{Hints: append([]wire.ExecutorHostHint(nil), h.hints...)}
		h.mu.Unlock()
	case wire.MethodExecutorsConnect:
		var params wire.ExecutorsConnectParams
		if err := json.Unmarshal(request.Params, &params); err != nil {
			h.fake.respond(wire.Response{ID: request.ID, Error: err.Error()})
			return
		}
		h.mu.Lock()
		profile := wire.ExecutorProfileInfo{}
		for _, candidate := range h.profiles {
			if candidate.ID == params.ProfileID {
				profile = candidate
			}
		}
		h.mu.Unlock()
		if profile.ID == "" {
			h.fake.respond(wire.Response{ID: request.ID, Error: fmt.Sprintf("executors_connect: unknown profile %q", params.ProfileID)})
			return
		}
		// The scripted hub holds a credential for every saved profile and
		// attaches the daemon session inside executors_connect, so the client
		// sees a ready executor with no work-directory step.
		result = wire.ExecutorsOpResult{Executor: wire.ExecutorSummary{
			ID: profile.ID, Label: profile.Label, IsRemote: true, Host: profile.Host, User: profile.User,
			Nickname: profile.Nickname, WorkDir: profile.LastWorkDir, Ready: true,
		}}
	case wire.MethodExecutorsCreate:
		var params wire.ExecutorsCreateParams
		if err := json.Unmarshal(request.Params, &params); err != nil {
			h.fake.respond(wire.Response{ID: request.ID, Error: err.Error()})
			return
		}
		h.mu.Lock()
		h.created = params
		h.createdDir = params.WorkDir
		h.known[params.WorkDir] = true
		result = wire.ExecutorsOpResult{Executor: wire.ExecutorSummary{
			ID: "hub-exec-1", Label: profileLabel(params.Nickname, params.User, params.Host), IsRemote: true,
			Host: params.Host, User: params.User, Nickname: params.Nickname, WorkDir: params.WorkDir, Ready: true,
		}}
		h.mu.Unlock()
	case wire.MethodExecutorsDirs:
		var params wire.ExecutorsDirsParams
		if err := json.Unmarshal(request.Params, &params); err != nil {
			h.fake.respond(wire.Response{ID: request.ID, Error: err.Error()})
			return
		}
		h.mu.Lock()
		result = wire.ExecutorsDirsResult{Directories: append([]string(nil), h.children[params.Prefix]...), ExactExists: h.known[params.Prefix]}
		h.mu.Unlock()
	case wire.MethodExecutorSwitch:
		var params wire.ExecutorSwitchParams
		if err := json.Unmarshal(request.Params, &params); err != nil {
			h.fake.respond(wire.Response{ID: request.ID, Error: err.Error()})
			return
		}
		h.mu.Lock()
		workDir, label := h.createdDir, ""
		for _, profile := range h.profiles {
			if profile.ID == params.ExecutorID {
				workDir, label = profile.LastWorkDir, profile.Label
			}
		}
		if params.ExecutorID == "hub-exec-1" && label == "" {
			label = profileLabel(h.created.Nickname, h.created.User, h.created.Host)
		}
		h.mu.Unlock()
		if params.ExecutorID == "" || params.ExecutorID == "local" {
			result = wire.ExecutorSwitchResult{State: agent.ExecutorState{ID: "local", Label: "local", WorkDir: workDir}}
		} else {
			result = wire.ExecutorSwitchResult{State: agent.ExecutorState{ID: params.ExecutorID, Label: label, IsRemote: true, WorkDir: workDir}}
		}
	case wire.MethodExecutorsDelete:
		var params wire.ExecutorsDeleteParams
		if err := json.Unmarshal(request.Params, &params); err != nil {
			h.fake.respond(wire.Response{ID: request.ID, Error: err.Error()})
			return
		}
		h.mu.Lock()
		kept := h.profiles[:0]
		for _, profile := range h.profiles {
			if profile.ID != params.ProfileID {
				kept = append(kept, profile)
			}
		}
		h.profiles = kept
		h.mu.Unlock()
		result = map[string]bool{"deleted": true}
	default:
		h.fake.respond(wire.Response{ID: request.ID, Error: "unknown method " + request.Method})
		return
	}
	h.fake.respond(wire.Response{ID: request.ID, Result: mustJSON(h.t, result)})
}

func profileLabel(nickname, user, host string) string {
	if nickname != "" {
		return nickname + " (" + user + "@" + host + ")"
	}
	return user + "@" + host
}

// executorFlowCheckpoint is the backend-independent observable state of the
// executors popup: what the user sees at each settled step.
type executorFlowCheckpoint struct {
	Mode          component.ExecutorsPopupMode
	Visible       bool
	ExecutorID    string
	ExecutorLabel string
	Directories   []string
	Status        string
}

func executorFlowSnapshot(m BasicStateModel) executorFlowCheckpoint {
	snapshot := executorFlowCheckpoint{
		Mode: m.ExecutorsPopup.Mode, Visible: m.ExecutorsPopupVisible, Status: m.ExecutorsPopup.Status,
		ExecutorID: m.ExecutorID, ExecutorLabel: m.ExecutorLabel,
	}
	for _, directory := range m.ExecutorsPopup.Directories {
		snapshot.Directories = append(snapshot.Directories, filepath.Base(directory))
	}
	return snapshot
}

// driveExecutorFlow updates the model with one user message and then runs the
// command chain it emits, snapshotting each step — the same sequence of user
// messages drives either backend. Only executor-flow messages continue the
// chain; UI plumbing (input focus, cursor blink, spinner ticks) is dropped
// the way the bubbletea runtime would deliver it, which also keeps bubbletea's
// self-re-arming blink/tick commands from looping forever outside a runtime.
func driveExecutorFlow(t *testing.T, m BasicStateModel, msg tea.Msg) (BasicStateModel, []executorFlowCheckpoint) {
	t.Helper()
	var snapshots []executorFlowCheckpoint
	updated, cmd := m.Update(msg)
	m = updated.(BasicStateModel)
	snapshots = append(snapshots, executorFlowSnapshot(m))
	for cmd != nil {
		msgs := collectBatchMsgs(cmd)
		cmd = nil
		for _, result := range msgs {
			if _, isCmds := result.(agentCommandsLoadedMsg); isCmds {
				updated, _ = m.Update(result)
				m = updated.(BasicStateModel)
				continue
			}
			if _, isSkills := result.(inputSkillsLoadedMsg); isSkills {
				updated, _ = m.Update(result)
				m = updated.(BasicStateModel)
				continue
			}
			if !isExecutorFlowMessage(result) {
				continue
			}
			updated, cmd = m.Update(result)
			m = updated.(BasicStateModel)
			snapshots = append(snapshots, executorFlowSnapshot(m))
		}
	}
	return m, compactExecutorSnapshots(snapshots)
}

// isExecutorFlowMessage reports whether a command result drives the executor
// flow (as opposed to generic bubbletea UI plumbing).
func isExecutorFlowMessage(msg tea.Msg) bool {
	switch msg.(type) {
	case executorDirectoriesResultMsg, executorHubOperationResultMsg, executorHubSwitchResultMsg,
		component.ExecutorsPopupWorkDirChosenMsg, component.ExecutorsPopupConnectProfileMsg,
		component.ExecutorsPopupSelectLocalMsg, component.ExecutorsPopupStartSetupConnectMsg,
		component.ExecutorsPopupWorkDirQueryMsg, component.ExecutorsPopupDeleteProfileMsg,
		component.ExecutorsPopupCloseMsg:
		return true
	}
	return false
}

// compactExecutorSnapshots collapses repeated identical checkpoints: the hub
// resolves the credential attach inside executors_connect, so its path
// settles in more RPC steps but the same visible states.
func compactExecutorSnapshots(snapshots []executorFlowCheckpoint) []executorFlowCheckpoint {
	compacted := make([]executorFlowCheckpoint, 0, len(snapshots))
	for _, snapshot := range snapshots {
		if len(compacted) > 0 && equalExecutorSnapshot(compacted[len(compacted)-1], snapshot) {
			continue
		}
		compacted = append(compacted, snapshot)
	}
	return compacted
}

func equalExecutorSnapshot(a, b executorFlowCheckpoint) bool {
	// ExecutorID is backend-specific (the sim path mints local profile uuids,
	// the hub path returns hub row ids), so it is checked per backend in the
	// step assertions; the snapshot pins the user-visible state.
	return a.Mode == b.Mode && a.Visible == b.Visible &&
		a.ExecutorLabel == b.ExecutorLabel && a.Status == b.Status && strings.Join(a.Directories, "|") == strings.Join(b.Directories, "|")
}

func assertExecutorSnapshotsEqual(t *testing.T, step string, sim, hub []executorFlowCheckpoint) {
	t.Helper()
	if len(sim) != len(hub) {
		t.Fatalf("checkpoint count mismatch at %s: sim=%d hub=%d\nsim=%+v\nhub=%+v", step, len(sim), len(hub), sim, hub)
	}
	for index := range sim {
		if !equalExecutorSnapshot(sim[index], hub[index]) {
			t.Fatalf("checkpoint %d mismatch at %s: sim=%+v hub=%+v", index, step, sim[index], hub[index])
		}
	}
}

// TestExecutorsPopupOverRPCParity drives the same user-message sequence —
// open, set up a remote executor through the work-directory step, switch to
// local, then reconnect the saved profile — against the simulated HubClient
// backend (tui mock) and against the hub RPC backend, pinning that every
// visible popup state and executor binding matches. It also pins the exact
// RPC sequence the hub path emits: every remote-executor operation is a hub
// RPC (with a single ExecutorsList call per popup open, no redundant
// ExecutorsHints RPC), with no client-side connector or database touch.
func TestExecutorsPopupOverRPCParity(t *testing.T) {
	// sim backend: SimAgentClient implementing HubClient in memory.
	simClient := NewSimAgentClient(SimAgentConfig{})
	simModel := NewBasicStateModel("")
	simModel.Agent = simClient

	// hub backend: scripted executor RPCs.
	hub := newScriptedExecutorHub(t)
	hubModel := NewBasicStateModel("")
	hubModel.Agent = hub.client

	var simSnapshots, hubSnapshots []executorFlowCheckpoint

	// Step 1: open the popup.
	simModel, simSnapshots = driveExecutorFlow(t, simModel, component.InputSubmitMsg{Value: "/executors"})
	hubModel, hubSnapshots = driveExecutorFlow(t, hubModel, component.InputSubmitMsg{Value: "/executors"})
	assertExecutorSnapshotsEqual(t, "open", simSnapshots, hubSnapshots)
	if !simModel.ExecutorsPopupVisible || simModel.Focus != FocusExecutorsPopup {
		t.Fatalf("popup did not open on the sim backend: %+v", executorFlowSnapshot(simModel))
	}

	// Step 2: move to the setup entry (past Local and New Light Sandbox) and enter setup mode.
	for _, key := range []tea.KeyType{tea.KeyDown, tea.KeyDown, tea.KeyEnter} {
		simModel, simSnapshots = driveExecutorFlow(t, simModel, tea.KeyMsg{Type: key})
		hubModel, hubSnapshots = driveExecutorFlow(t, hubModel, tea.KeyMsg{Type: key})
		assertExecutorSnapshotsEqual(t, "setup-select", simSnapshots, hubSnapshots)
	}
	if simModel.ExecutorsPopup.Mode != component.ExecutorsModeSetup || hubModel.ExecutorsPopup.Mode != component.ExecutorsModeSetup {
		t.Fatalf("setup mode: sim=%v hub=%v", simModel.ExecutorsPopup.Mode, hubModel.ExecutorsPopup.Mode)
	}

	// Step 3: start the setup connect; both settle in work-directory mode
	// with the same directory listing.
	simModel, simSnapshots = driveExecutorFlow(t, simModel, component.ExecutorsPopupStartSetupConnectMsg{Host: "mock-host", User: "deploy", Nickname: "test executor"})
	hubModel, hubSnapshots = driveExecutorFlow(t, hubModel, component.ExecutorsPopupStartSetupConnectMsg{Host: "mock-host", User: "deploy", Nickname: "test executor"})
	assertExecutorSnapshotsEqual(t, "setup-connect", simSnapshots, hubSnapshots)
	last := simSnapshots[len(simSnapshots)-1]
	if last.Mode != component.ExecutorsModeWorkDir {
		t.Fatalf("work-dir mode after setup connect: %+v", last)
	}
	if strings.Join(last.Directories, ",") != "workspace" {
		t.Fatalf("directory listing parity: %v", last.Directories)
	}

	// Step 4: choose a nonexistent directory; both ask for confirmation.
	simModel.ExecutorsPopup.WorkDir = "~/newdir"
	hubModel.ExecutorsPopup.WorkDir = "~/newdir"
	simModel.ExecutorsPopup.SetDirectories(nil, false)
	hubModel.ExecutorsPopup.SetDirectories(nil, false)
	simModel, simSnapshots = driveExecutorFlow(t, simModel, tea.KeyMsg{Type: tea.KeyEnter})
	hubModel, hubSnapshots = driveExecutorFlow(t, hubModel, tea.KeyMsg{Type: tea.KeyEnter})
	assertExecutorSnapshotsEqual(t, "confirm-prompt", simSnapshots, hubSnapshots)
	if simModel.ExecutorsPopup.Mode != component.ExecutorsModeConfirmCreateDir || hubModel.ExecutorsPopup.Mode != component.ExecutorsModeConfirmCreateDir {
		t.Fatalf("confirm mode: sim=%v hub=%v", simModel.ExecutorsPopup.Mode, hubModel.ExecutorsPopup.Mode)
	}

	// Step 5: confirm; both chain create → switch and land on the remote
	// executor with identical labels.
	simModel, simSnapshots = driveExecutorFlow(t, simModel, tea.KeyMsg{Type: tea.KeyEnter})
	hubModel, hubSnapshots = driveExecutorFlow(t, hubModel, tea.KeyMsg{Type: tea.KeyEnter})
	assertExecutorSnapshotsEqual(t, "create-switch", simSnapshots, hubSnapshots)
	if simModel.ExecutorLabel != "test executor (deploy@mock-host)" || hubModel.ExecutorLabel != "test executor (deploy@mock-host)" {
		t.Fatalf("executor label parity: sim=%q hub=%q", simModel.ExecutorLabel, hubModel.ExecutorLabel)
	}
	if simModel.ExecutorID == "local" || hubModel.ExecutorID == "local" || simModel.ExecutorID == "" || hubModel.ExecutorID == "" {
		t.Fatalf("remote executor binding: sim=%q hub=%q", simModel.ExecutorID, hubModel.ExecutorID)
	}
	if simModel.ExecutorsPopupVisible || hubModel.ExecutorsPopupVisible {
		t.Fatalf("popup left open after switch: sim=%t hub=%t", simModel.ExecutorsPopupVisible, hubModel.ExecutorsPopupVisible)
	}
	simList, err := simClient.ExecutorsList()
	if err != nil || len(simList.Profiles) != 1 || simList.Profiles[0].ID != simModel.ExecutorID {
		t.Fatalf("sim saved profiles = %+v executor=%q err=%v", simList.Profiles, simModel.ExecutorID, err)
	}
	hub.mu.Lock()
	hubCreated := hub.created
	hub.mu.Unlock()
	if hubCreated.Host != "mock-host" || hubCreated.User != "deploy" || hubCreated.Nickname != "test executor" || !hubCreated.CreateIfMissing {
		t.Fatalf("hub executors_create params = %+v", hubCreated)
	}
	hub.addProfile(wire.ExecutorProfileInfo{
		ID: "hub-exec-1", Label: "test executor (deploy@mock-host)", Host: "mock-host", User: "deploy",
		Nickname: "test executor", LastWorkDir: hubCreated.WorkDir,
	}, []string{"~/alpha", "~/beta", hubCreated.WorkDir})

	// Step 6: switch back to local on both.
	simModel, simSnapshots = driveExecutorFlow(t, simModel, component.InputSubmitMsg{Value: "/executors"})
	hubModel, hubSnapshots = driveExecutorFlow(t, hubModel, component.InputSubmitMsg{Value: "/executors"})
	assertExecutorSnapshotsEqual(t, "reopen-local", simSnapshots, hubSnapshots)
	for _, key := range []tea.KeyType{tea.KeyUp, tea.KeyEnter} {
		simModel, simSnapshots = driveExecutorFlow(t, simModel, tea.KeyMsg{Type: key})
		hubModel, hubSnapshots = driveExecutorFlow(t, hubModel, tea.KeyMsg{Type: key})
		assertExecutorSnapshotsEqual(t, "local-select", simSnapshots, hubSnapshots)
	}
	if simModel.ExecutorID != "local" || hubModel.ExecutorID != "local" || simModel.ExecutorLabel != "local" || hubModel.ExecutorLabel != "local" {
		t.Fatalf("local switch: sim=%q/%q hub=%q/%q", simModel.ExecutorID, simModel.ExecutorLabel, hubModel.ExecutorID, hubModel.ExecutorLabel)
	}

	// Step 7: reconnect the saved profile.
	simModel, simSnapshots = driveExecutorFlow(t, simModel, component.InputSubmitMsg{Value: "/executors"})
	hubModel, hubSnapshots = driveExecutorFlow(t, hubModel, component.InputSubmitMsg{Value: "/executors"})
	assertExecutorSnapshotsEqual(t, "reopen-profile", simSnapshots, hubSnapshots)
	for _, key := range []tea.KeyType{tea.KeyDown, tea.KeyEnter} {
		simModel, simSnapshots = driveExecutorFlow(t, simModel, tea.KeyMsg{Type: key})
		hubModel, hubSnapshots = driveExecutorFlow(t, hubModel, tea.KeyMsg{Type: key})
		assertExecutorSnapshotsEqual(t, "profile-select", simSnapshots, hubSnapshots)
	}
	if simModel.ExecutorLabel != "test executor (deploy@mock-host)" || hubModel.ExecutorLabel != "test executor (deploy@mock-host)" {
		t.Fatalf("reattach label parity: sim=%q hub=%q", simModel.ExecutorLabel, hubModel.ExecutorLabel)
	}
	if simModel.ExecutorID != simList.Profiles[0].ID || hubModel.ExecutorID != "hub-exec-1" {
		t.Fatalf("reattach binding: sim=%q hub=%q", simModel.ExecutorID, hubModel.ExecutorID)
	}

	// The hub path issued only executor RPCs (plus the one-time command
	// palette and skills sync) — one ExecutorsList per open (consuming
	// list.Hints with no redundant ExecutorsHints RPC), no local connector,
	// no local database.
	want := []string{
		wire.MethodExecutorsList,
		wire.MethodCommandsList,
		wire.MethodSessionSkills,
		wire.MethodExecutorsDirs,
		wire.MethodExecutorsCreate,
		wire.MethodExecutorSwitch,
		wire.MethodExecutorsList,
		wire.MethodExecutorSwitch,
		wire.MethodExecutorsList,
		wire.MethodExecutorsConnect,
		wire.MethodExecutorSwitch,
	}
	got := hub.servedCalls()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("hub RPC sequence = %v, want %v", got, want)
	}
}

// TestHubPathExecutorsNoLocalDB pins the hub-path popup opening with no local
// database and no client-side ssh/connector use: profiles and host hints
// arrive entirely through a single executors_list RPC.
func TestHubPathExecutorsNoLocalDB(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	hub := newScriptedExecutorHub(t)
	hub.addProfile(wire.ExecutorProfileInfo{
		ID: "hub-exec-1", Label: "saved target (ops@hubonly.example)", Host: "hubonly.example", User: "ops",
		Nickname: "saved target", LastWorkDir: "/srv/work",
	}, []string{"/srv/work/current"})
	hub.mu.Lock()
	hub.hints = []wire.ExecutorHostHint{{Alias: "hubonly.example", HostName: "10.0.0.9", User: "ops", IdentityFile: "/keys/hubonly"}}
	hub.mu.Unlock()

	model := NewBasicStateModel("")
	model.Agent = hub.client
	if model.Data != nil {
		t.Fatal("hub-path model unexpectedly carries a local data seam")
	}
	updated, _ := model.Update(component.InputSubmitMsg{Value: "/executors"})
	model = updated.(BasicStateModel)
	if !model.ExecutorsPopupVisible {
		t.Fatal("executors popup did not open on the hub path")
	}
	if len(model.ExecutorsPopup.Profiles) != 1 || model.ExecutorsPopup.Profiles[0].ID != "hub-exec-1" || model.ExecutorsPopup.Profiles[0].LastWorkDir != "/srv/work" {
		t.Fatalf("popup profiles from executors_list = %+v", model.ExecutorsPopup.Profiles)
	}
	if len(model.ExecutorsPopup.SSHHosts) != 1 || model.ExecutorsPopup.SSHHosts[0].Alias != "hubonly.example" || model.ExecutorsPopup.SSHHosts[0].IdentityFile != "/keys/hubonly" {
		t.Fatalf("popup ssh hints from executors_list = %+v", model.ExecutorsPopup.SSHHosts)
	}

	// Connecting the saved profile stays hub-side end to end.
	model, _ = driveExecutorFlow(t, model, tea.KeyMsg{Type: tea.KeyDown})
	model, _ = driveExecutorFlow(t, model, tea.KeyMsg{Type: tea.KeyEnter})
	if model.ExecutorID != "hub-exec-1" || model.ExecutorLabel != "saved target (ops@hubonly.example)" || model.ExecutorsPopupVisible {
		t.Fatalf("hub-path connect+switch state = %q/%q visible:%t", model.ExecutorID, model.ExecutorLabel, model.ExecutorsPopupVisible)
	}

	calls := hub.servedCalls()
	joined := strings.Join(calls, ",")
	if !strings.Contains(joined, wire.MethodExecutorsConnect) || !strings.Contains(joined, wire.MethodExecutorSwitch) {
		t.Fatalf("hub-path RPC calls = %v, want connect+switch RPCs", calls)
	}
	for _, method := range calls {
		if method != wire.MethodCommandsList && method != wire.MethodExecutorsList &&
			method != wire.MethodExecutorsConnect && method != wire.MethodExecutorSwitch {
			t.Fatalf("hub-path issued unexpected RPC %q in %v", method, calls)
		}
	}
}

func TestLightSandboxWizardAndStatusFlowOverHubClient(t *testing.T) {
	workDir := t.TempDir()
	roFile := workDir + "/notes.txt"
	if err := writeTestFile(t, roFile, "hello"); err != nil {
		t.Fatal(err)
	}
	client := NewSimAgentClient(SimAgentConfig{})
	events, cancel := client.Subscribe()
	defer cancel()

	model := NewBasicStateModel()
	model.Agent = client
	model.SessionDirectory = workDir

	// Open /executors and create a Light Sandbox profile
	updated, _ := model.Update(component.InputSubmitMsg{Value: "/executors"})
	model = updated.(BasicStateModel)
	if !model.ExecutorsPopupVisible {
		t.Fatal("executors popup did not open")
	}

	updated, _ = model.Update(component.ExecutorsPopupCreateSandboxMsg{
		Name:       "Go Dev",
		SourceType: db.SandboxSourceImage,
		ImageRef:   "golang:1.24",
	})
	model = updated.(BasicStateModel)
	if model.ExecutorsPopup.Mode != component.ExecutorsModeSandboxMounts {
		t.Fatalf("expected SandboxMounts mode after create, got %v", model.ExecutorsPopup.Mode)
	}

	// Validate a read-only mount via HubClient RPC
	updated, _ = model.Update(component.ExecutorsPopupValidateLocalPathMsg{
		RawPath:   roFile,
		ReadOnly:  true,
		EditIndex: -1,
		DirsOnly:  false,
	})
	model = updated.(BasicStateModel)
	if len(model.ExecutorsPopup.SandboxMounts) == 0 {
		t.Fatalf("expected validated mount added, got %+v", model.ExecutorsPopup.SandboxMounts)
	}

	// Finish sandbox wizard -> triggers SandboxStart RPC and gates prompt submission
	updated, startCmd := model.Update(component.ExecutorsPopupFinishSandboxMsg{
		Profile: model.ExecutorsPopup.SandboxProfile,
		WorkDir: workDir,
		Mounts:  model.ExecutorsPopup.SandboxMounts,
	})
	model = updated.(BasicStateModel)
	if model.ExecutorsPopupVisible || !model.GlobalState.isSandboxInitiating() {
		t.Fatalf("expected popup closed and sandboxInitiating=true, got visible=%v init=%v", model.ExecutorsPopupVisible, model.GlobalState.isSandboxInitiating())
	}
	if startCmd == nil {
		t.Fatal("expected startCmd from finishSandboxSelection")
	}

	// Execute startCmd (which may be a tea.BatchMsg)
	for _, msg := range runBatchCmds(startCmd) {
		updated, _ = model.Update(msg)
		model = updated.(BasicStateModel)
	}

	// Drain subscribed events into model until SandboxStateSucceeded arrives
	deadline := time.After(3 * time.Second)
	for model.GlobalState.isSandboxInitiating() {
		select {
		case ev := <-events:
			updated, _ = model.Update(agentEventMsg{event: ev, events: events})
			model = updated.(BasicStateModel)
		case <-deadline:
			t.Fatal("timed out waiting for sandbox initiation to finish")
		}
	}
	if model.ExecutorID == "local" || !strings.Contains(model.ExecutorLabel, "Go Dev") {
		t.Fatalf("expected active sandbox executor Go Dev, got id=%q label=%q", model.ExecutorID, model.ExecutorLabel)
	}
	snap := model.Conversation.Transcript.Snapshot()
	var sawReady, sawSwitchWithRO bool
	for _, item := range snap.Items {
		if strings.Contains(item.Text, "Sandbox ready:") {
			sawReady = true
		}
		if strings.Contains(item.Text, "[Executor switched to") && strings.Contains(item.Text, "(ro)") {
			sawSwitchWithRO = true
		}
	}
	if !sawReady || !sawSwitchWithRO {
		t.Fatalf("missing expected transcript notices: sawReady=%v sawSwitchWithRO=%v items=%+v", sawReady, sawSwitchWithRO, snap.Items)
	}
}

func TestOpenExecutorsPopupRespectsAllowLocal(t *testing.T) {
	hub := newScriptedExecutorHub(t)
	hub.mu.Lock()
	hub.allowLocal = false
	hub.mu.Unlock()

	model := NewBasicStateModel("")
	model.Agent = hub.client
	model, _ = model.openExecutorsPopup()
	if !model.ExecutorsPopupVisible {
		t.Fatal("expected ExecutorsPopupVisible=true")
	}
	if model.ExecutorsPopup.AllowLocal {
		t.Fatal("expected ExecutorsPopup.AllowLocal=false")
	}
	for _, opt := range model.ExecutorsPopup.Options() {
		if opt.IsLocal || opt.ID == "local" {
			t.Fatalf("unexpected local option when hub allow_local=false: %+v", opt)
		}
	}
}

func writeTestFile(t *testing.T, path, content string) error {
	t.Helper()
	return os.WriteFile(path, []byte(content), 0o644)
}

func runBatchCmds(cmd tea.Cmd) []tea.Msg {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		var out []tea.Msg
		for _, sub := range batch {
			if sub != nil {
				out = append(out, sub())
			}
		}
		return out
	}
	return []tea.Msg{msg}
}
