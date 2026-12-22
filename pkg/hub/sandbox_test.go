package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/executor"
	"github.com/yookoala/golemmus/pkg/executor/podman"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/wire"
)

type fakeHubPodmanRunner struct {
	mu          sync.Mutex
	daemon      *executor.Daemon
	nextID      int
	running     map[string]bool
	removed     []string
	runSpecs    []podman.ContainerRunSpec
	pullLines   []string
	blockPullCh chan struct{}
	pullStarted chan struct{}
	pullOnce    sync.Once
}

func newFakeHubPodmanRunner() *fakeHubPodmanRunner {
	return &fakeHubPodmanRunner{
		daemon:  executor.NewDaemon("fake-podman", 0),
		running: make(map[string]bool),
	}
}

func (r *fakeHubPodmanRunner) HostArch(context.Context) (string, string, error) {
	return "x86_64", "amd64", nil
}

func (r *fakeHubPodmanRunner) EnsureExecutorBinary(context.Context, string, string, func(string)) (string, error) {
	return "/fake/golemmus-executor", nil
}

func (r *fakeHubPodmanRunner) ImageExists(context.Context, string) (bool, error) {
	return false, nil
}

func (r *fakeHubPodmanRunner) PullImage(ctx context.Context, imageRef string, onLine func(string)) error {
	r.mu.Lock()
	lines := append([]string(nil), r.pullLines...)
	blockCh := r.blockPullCh
	startedCh := r.pullStarted
	r.mu.Unlock()

	if startedCh != nil {
		r.pullOnce.Do(func() { close(startedCh) })
	}
	for _, line := range lines {
		if onLine != nil {
			onLine(line)
		}
	}
	if blockCh != nil {
		select {
		case <-blockCh:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (r *fakeHubPodmanRunner) BuildContainerfile(ctx context.Context, containerfilePath, imageTag string, onLine func(string)) error {
	if onLine != nil {
		onLine("STEP 1/1: FROM alpine")
	}
	return nil
}

func (r *fakeHubPodmanRunner) RunContainer(ctx context.Context, spec podman.ContainerRunSpec, onLine func(string)) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextID++
	id := fmt.Sprintf("ctr-%d", r.nextID)
	r.running[id] = true
	r.runSpecs = append(r.runSpecs, spec)
	return id, nil
}

func (r *fakeHubPodmanRunner) IsContainerRunning(_ context.Context, containerID string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running[containerID], nil
}

func (r *fakeHubPodmanRunner) RemoveContainer(_ context.Context, containerID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.running, containerID)
	r.removed = append(r.removed, containerID)
	return nil
}

func (r *fakeHubPodmanRunner) StartExecStream(ctx context.Context, containerID string, cmd []string) (io.ReadWriteCloser, error) {
	r.mu.Lock()
	alive := r.running[containerID]
	r.mu.Unlock()
	if !alive {
		return nil, fmt.Errorf("container %s not running", containerID)
	}
	client, server := net.Pipe()
	go r.daemon.ServeConn(server)
	return client, nil
}

func (r *fakeHubPodmanRunner) stats() (started, removed int, specs []podman.ContainerRunSpec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.runSpecs), len(r.removed), append([]podman.ContainerRunSpec(nil), r.runSpecs...)
}

func openTestSandboxHub(t *testing.T, workDir string, runner podman.Runner) (*Hub, *db.DB) {
	t.Helper()
	server := streamingMockServer(t, "sandbox test answer")
	t.Cleanup(server.Close)
	database := openTestDatabase(t)
	cfg := supervisorConfigFor(server.URL, database, workDir)
	cfg.PodmanRunner = runner
	h, err := newSupervisedHub(cfg)
	if err != nil {
		t.Fatalf("newSupervisedHub: %v", err)
	}
	t.Cleanup(h.Close)
	return h, database
}

func TestHubSandboxProfileCRUDAndLocalPathRPCs(t *testing.T) {
	workDir := t.TempDir()
	subDir := filepath.Join(workDir, "alpha")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfPath := filepath.Join(workDir, "Containerfile")
	if err := os.WriteFile(cfPath, []byte("FROM alpine\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	h, _ := openTestSandboxHub(t, workDir, newFakeHubPodmanRunner())
	c := dialRawHub(t, h)

	// Create image profile
	createResp := mustRPC(t, c, "create-img", wire.MethodSandboxProfileCreate, wire.SandboxProfileCreateParams{
		Name:       "Go Dev",
		SourceType: string(db.SandboxSourceImage),
		ImageRef:   "golang:1.24",
	})
	var imgProfile wire.SandboxProfileInfo
	if err := json.Unmarshal(createResp.Result, &imgProfile); err != nil {
		t.Fatalf("decode imgProfile: %v", err)
	}
	if imgProfile.ID == "" || imgProfile.Name != "Go Dev" || imgProfile.SourceType != string(db.SandboxSourceImage) {
		t.Fatalf("unexpected imgProfile: %+v", imgProfile)
	}

	// Create Containerfile profile
	mustRPC(t, c, "create-cf", wire.MethodSandboxProfileCreate, wire.SandboxProfileCreateParams{
		Name:              "Custom CF",
		SourceType:        string(db.SandboxSourceContainerfile),
		ContainerfilePath: cfPath,
	})

	// Reject missing Containerfile
	badCF := rpcRoundTrip(t, c, "create-bad-cf", wire.MethodSandboxProfileCreate, wire.SandboxProfileCreateParams{
		Name:              "Missing CF",
		SourceType:        string(db.SandboxSourceContainerfile),
		ContainerfilePath: filepath.Join(workDir, "NoSuchFile"),
	})
	if badCF.Error == "" {
		t.Fatal("expected error for missing Containerfile")
	}

	// List profiles via executors_list (includes built-in default profile + 2 created)
	listResp := mustRPC(t, c, "list", wire.MethodExecutorsList, struct{}{})
	var list wire.ExecutorsListResult
	if err := json.Unmarshal(listResp.Result, &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list.SandboxProfiles) != 3 || list.SandboxProfiles[0].ID != DefaultLightSandboxProfileID {
		t.Fatalf("SandboxProfiles = %+v, want default + 2 created", list.SandboxProfiles)
	}

	// Built-in default profile cannot be deleted
	delDefault := rpcRoundTrip(t, c, "del-default", wire.MethodSandboxProfileDelete, wire.SandboxProfileDeleteParams{ProfileID: DefaultLightSandboxProfileID})
	if delDefault.Error == "" {
		t.Fatal("expected error deleting built-in default sandbox profile")
	}

	// Hub-host local path autocomplete & validation
	pathsResp := mustRPC(t, c, "paths", wire.MethodSandboxLocalPaths, wire.SandboxLocalPathsParams{
		Prefix:   filepath.Join(workDir, "al"),
		DirsOnly: true,
	})
	var paths wire.SandboxLocalPathsResult
	if err := json.Unmarshal(pathsResp.Result, &paths); err != nil {
		t.Fatalf("decode paths: %v", err)
	}
	if len(paths.Suggestions) == 0 || !strings.Contains(paths.Suggestions[0], "alpha") {
		t.Fatalf("unexpected suggestions: %+v", paths)
	}

	valDir := mustRPC(t, c, "val-dir", wire.MethodSandboxValidatePath, wire.SandboxValidatePathParams{
		RawPath:  subDir,
		DirsOnly: true,
	})
	var valRes wire.SandboxValidatePathResult
	_ = json.Unmarshal(valDir.Result, &valRes)
	if valRes.ResolvedPath != subDir {
		t.Fatalf("ResolvedPath = %q, want %q", valRes.ResolvedPath, subDir)
	}

	// Reject file when DirsOnly=true
	valFileAsDir := rpcRoundTrip(t, c, "val-file-as-dir", wire.MethodSandboxValidatePath, wire.SandboxValidatePathParams{
		RawPath:  cfPath,
		DirsOnly: true,
	})
	if valFileAsDir.Error == "" {
		t.Fatal("expected error validating file with DirsOnly=true")
	}

	// Delete profile
	mustRPC(t, c, "del", wire.MethodSandboxProfileDelete, wire.SandboxProfileDeleteParams{ProfileID: imgProfile.ID})
	listResp2 := mustRPC(t, c, "list-2", wire.MethodExecutorsList, struct{}{})
	var list2 wire.ExecutorsListResult
	_ = json.Unmarshal(listResp2.Result, &list2)
	if len(list2.SandboxProfiles) != 2 {
		t.Fatalf("SandboxProfiles after delete = %d, want 2 (default + 1 remaining)", len(list2.SandboxProfiles))
	}
}

func TestHubSandboxStartProjectsNoticesViewerRoleSwitchAwayAndCloseCleanup(t *testing.T) {
	workDir := t.TempDir()
	extraFile := filepath.Join(workDir, "readonly.txt")
	if err := os.WriteFile(extraFile, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	runner := newFakeHubPodmanRunner()
	runner.pullLines = []string{
		"Copying blob sha256:1234",
		"WARN[0001] rootless overlay warning",
	}
	h, database := openTestSandboxHub(t, workDir, runner)
	h.sup.cfg.AppConfig.Hub.Executor.AllowLocal = true

	controller := dialRawHub(t, h)
	viewer := dialRawHub(t, h)

	// Create session as controller
	sess := decodeAttachResult(t, mustRPC(t, controller, "sess-create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: workDir}))

	// Viewer attaches read-only
	mustRPC(t, viewer, "sess-view", wire.MethodSessionsView, wire.SessionsSessionParams{SessionID: sess.SessionID})

	// Subscribe both clients
	mustRPC(t, controller, "sub-c", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{})
	mustRPC(t, viewer, "sub-v", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{})

	// Create profile
	pResp := mustRPC(t, controller, "prof", wire.MethodSandboxProfileCreate, wire.SandboxProfileCreateParams{
		Name:       "Go Dev",
		SourceType: string(db.SandboxSourceImage),
		ImageRef:   "golang:1.24",
	})
	var profile wire.SandboxProfileInfo
	_ = json.Unmarshal(pResp.Result, &profile)

	// Viewer must be rejected with viewer_readonly on sandbox_start and sandbox_cancel
	vStart := rpcRoundTrip(t, viewer, "v-start", wire.MethodSandboxStart, wire.SandboxStartParams{
		ProfileID: profile.ID,
		WorkDir:   workDir,
		SessionID: sess.SessionID,
	})
	if !strings.Contains(vStart.Error, viewerReadonlyReason) {
		t.Fatalf("viewer sandbox_start error = %q, want %q", vStart.Error, viewerReadonlyReason)
	}
	vCancel := rpcRoundTrip(t, viewer, "v-cancel", wire.MethodSandboxCancel, wire.SandboxCancelParams{SessionID: sess.SessionID})
	if !strings.Contains(vCancel.Error, viewerReadonlyReason) {
		t.Fatalf("viewer sandbox_cancel error = %q, want %q", vCancel.Error, viewerReadonlyReason)
	}

	// Controller starts sandbox
	startResp := mustRPC(t, controller, "start", wire.MethodSandboxStart, wire.SandboxStartParams{
		ProfileID: profile.ID,
		WorkDir:   workDir,
		Mounts:    []wire.SandboxMountDTO{{Path: extraFile, ReadOnly: true}},
	})
	var startRes wire.SandboxStartResult
	_ = json.Unmarshal(startResp.Result, &startRes)
	if startRes.InitID == "" {
		t.Fatal("expected non-empty InitID")
	}

	// Wait for SandboxStateSucceeded and EventKindExecutorState on viewer stream
	sawSucceeded := false
	sawExecState := false
	deadline := time.After(5 * time.Second)
	for !sawSucceeded || !sawExecState {
		select {
		case frame, ok := <-viewer.frames:
			if !ok {
				t.Fatal("viewer stream closed")
			}
			if frame.ID != "" || frame.Method != wire.NotifyEvent {
				continue
			}
			var ef wire.EventFrame
			if err := json.Unmarshal(frame.Params, &ef); err != nil {
				t.Fatalf("decode event frame: %v", err)
			}
			if ef.Kind == agent.EventKindSandboxStatus && ef.SandboxStatus != nil {
				if ef.SandboxStatus.ID == startRes.InitID && ef.SandboxStatus.State == agent.SandboxStateSucceeded {
					if !strings.Contains(ef.SandboxStatus.Text, "WARN[0001]") {
						t.Fatalf("expected warning preserved in succeeded text: %q", ef.SandboxStatus.Text)
					}
					sawSucceeded = true
				}
			}
			if ef.Kind == agent.EventKindExecutorState && ef.ExecutorState != nil && ef.ExecutorState.Kind == executor.KindLightSandbox {
				if !strings.Contains(ef.Content, "[Executor switched to") {
					t.Fatalf("expected switch summary in EventKindExecutorState.Content, got %q", ef.Content)
				}
				sawExecState = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for sandbox events: sawSucceeded=%v sawExecState=%v", sawSucceeded, sawExecState)
		}
	}

	// Verify Runtime.Projector projected BOTH the stateful sandbox notice AND the switch summary notice
	rt := h.sup.runtimeFor(sess.SessionID)
	if rt == nil {
		t.Fatal("runtime not found")
	}
	rt.projMu.Lock()
	snap := rt.Projector.Snapshot()
	rt.projMu.Unlock()
	var foundReady, foundSwitch bool
	for _, item := range snap.Items {
		if item.Kind == transcript.KindNotice {
			if strings.Contains(item.Text, "Sandbox ready:") && item.State == transcript.StateSucceeded {
				foundReady = true
			}
			if strings.Contains(item.Text, "[Executor switched to") {
				foundSwitch = true
			}
		}
	}
	if !foundReady || !foundSwitch {
		t.Fatalf("Runtime.Projector missing expected notices: foundReady=%v foundSwitch=%v items=%+v", foundReady, foundSwitch, snap.Items)
	}

	// Verify executors_list returns SessionSandbox for the attached controller
	listResp := mustRPC(t, controller, "list-sess", wire.MethodExecutorsList, struct{}{})
	var list wire.ExecutorsListResult
	_ = json.Unmarshal(listResp.Result, &list)
	if list.SessionSandbox == nil || list.SessionSandbox.ProfileID != profile.ID || len(list.SessionSandbox.Mounts) != 1 || !list.SessionSandbox.Mounts[0].ReadOnly {
		t.Fatalf("unexpected SessionSandbox in executors_list: %+v", list.SessionSandbox)
	}

	// Switch back to local: container should be removed and session state deleted
	mustRPC(t, controller, "sw-local", wire.MethodExecutorSwitch, wire.ExecutorSwitchParams{ExecutorID: "local"})
	started, removed, _ := runner.stats()
	if started != 1 || removed != 1 {
		t.Fatalf("after switch to local: started=%d removed=%d, want 1/1", started, removed)
	}
	if savedState, err := database.GetLightSandboxSessionState(sess.SessionID); err != nil || savedState != nil {
		t.Fatalf("expected LightSandboxSessionState deleted on switch to local, got %+v err=%v", savedState, err)
	}
}

func TestHubSandboxCancelLeavesPreviousExecutorUnchanged(t *testing.T) {
	workDir := t.TempDir()
	runner := newFakeHubPodmanRunner()
	runner.blockPullCh = make(chan struct{})
	runner.pullStarted = make(chan struct{})

	h, _ := openTestSandboxHub(t, workDir, runner)
	c := dialRawHub(t, h)

	sess := decodeAttachResult(t, mustRPC(t, c, "sess-create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: workDir}))
	mustRPC(t, c, "sub", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{})

	pResp := mustRPC(t, c, "prof", wire.MethodSandboxProfileCreate, wire.SandboxProfileCreateParams{
		Name:       "Slow Image",
		SourceType: string(db.SandboxSourceImage),
		ImageRef:   "golang:1.24",
	})
	var profile wire.SandboxProfileInfo
	_ = json.Unmarshal(pResp.Result, &profile)

	startResp := mustRPC(t, c, "start", wire.MethodSandboxStart, wire.SandboxStartParams{
		ProfileID: profile.ID,
		WorkDir:   workDir,
	})
	var startRes wire.SandboxStartResult
	_ = json.Unmarshal(startResp.Result, &startRes)

	select {
	case <-runner.pullStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for PullImage to start")
	}

	mustRPC(t, c, "cancel", wire.MethodSandboxCancel, wire.SandboxCancelParams{})

	waitForEventFrame(t, c, 3*time.Second, "SandboxStateCanceled", func(ef wire.EventFrame) bool {
		return ef.Kind == agent.EventKindSandboxStatus && ef.SandboxStatus != nil &&
			ef.SandboxStatus.ID == startRes.InitID && ef.SandboxStatus.State == agent.SandboxStateCanceled
	})

	rt := h.sup.runtimeFor(sess.SessionID)
	if state := rt.Agent.ActiveExecutorState(); state.ID != "local" {
		t.Fatalf("ActiveExecutorState after cancel = %+v, want local", state)
	}
}

func TestHubSandboxColdRestoreLazyBindingAndAutoRestart(t *testing.T) {
	workDir := t.TempDir()
	runner := newFakeHubPodmanRunner()
	h, database := openTestSandboxHub(t, workDir, runner)
	h.sup.cfg.AppConfig.Hub.Executor.AllowLocal = true

	profile, err := database.SaveLightSandboxProfile(db.LightSandboxProfile{
		Name:       "Restored Sandbox",
		SourceType: db.SandboxSourceImage,
		ImageRef:   "golang:1.24",
	})
	if err != nil {
		t.Fatalf("SaveLightSandboxProfile: %v", err)
	}
	// Use a deleted WorkDir to also exercise the missing-WorkDir rewrite fallback!
	missingDir := filepath.Join(t.TempDir(), "gone-dir")
	seedAgent := agent.NewAgent(agent.WithDB(database), agent.WithSessionDirectory(workDir))
	seedAgent.InitializeHistory()
	historyBytes, err := seedAgent.EncodeHistory()
	if err != nil {
		t.Fatalf("EncodeHistory: %v", err)
	}
	_ = seedAgent.Exit()
	seedTranscript, _ := json.Marshal(transcript.Snapshot{Version: transcript.SnapshotVersion})
	conv, err := database.CreateConversationSession(workDir, db.SessionSnapshot{
		Title:      "Restored Title",
		Preview:    "hello",
		History:    historyBytes,
		Transcript: seedTranscript,
	})
	if err != nil {
		t.Fatalf("CreateConversationSession: %v", err)
	}
	if err := database.SaveLightSandboxSessionState(conv.ID, profile.ID, missingDir, []db.SandboxMount{{Path: missingDir, ReadOnly: false}}); err != nil {
		t.Fatalf("SaveLightSandboxSessionState: %v", err)
	}

	c := dialRawHub(t, h)
	attach := decodeAttachResult(t, mustRPC(t, c, "attach", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: conv.ID}))
	if attach.AttachID == "" {
		t.Fatal("expected cold attach with non-empty AttachID")
	}

	mustRPC(t, c, "commit", wire.MethodRestoreCommit, wire.RestoreCommitParams{AttachID: attach.AttachID})

	rt := h.sup.runtimeFor(conv.ID)
	if rt == nil {
		t.Fatal("restored runtime not found")
	}
	state := rt.Agent.ActiveExecutorState()
	if state.Kind != executor.KindLightSandbox || state.ID != profile.ID || state.WorkDir != workDir {
		t.Fatalf("restored ActiveExecutorState = %+v, want LightSandbox id=%q workDir=%q", state, profile.ID, workDir)
	}
	if started, _, _ := runner.stats(); started != 0 {
		t.Fatalf("expected lazy restore to start 0 containers, got %d", started)
	}

	// Triggering a workspace operation on the active executor should auto-start the container!
	if _, _, err := rt.Agent.ActiveExecutor().ListDirectories(context.Background(), workDir); err != nil {
		t.Fatalf("ListDirectories on lazy restored sandbox: %v", err)
	}
	if started, _, _ := runner.stats(); started != 1 {
		t.Fatalf("expected 1 container started after first workspace op, got %d", started)
	}

	// Closing the hub must remove the container cleanly
	h.Close()
	if _, removed, _ := runner.stats(); removed != 1 {
		t.Fatalf("expected 1 container removed on hub close, got %d", removed)
	}
}

func TestHubDefaultLightSandboxEagerStartAndNoLocalFallback(t *testing.T) {
	workDir := t.TempDir()
	runner := newFakeHubPodmanRunner()
	runner.blockPullCh = make(chan struct{})
	runner.pullStarted = make(chan struct{})

	server := streamingMockServer(t, "default sandbox answer")
	defer server.Close()
	database := openTestDatabase(t)

	// Production default: DefaultLocalExecutor=false, AllowLocal=false.
	cfg := supervisorConfigFor(server.URL, database, workDir)
	cfg.DefaultLocalExecutor = false
	cfg.PodmanRunner = runner
	h, err := newSupervisedHub(cfg)
	if err != nil {
		t.Fatalf("newSupervisedHub: %v", err)
	}
	defer h.Close()

	c := dialRawHub(t, h)
	sess := decodeAttachResult(t, mustRPC(t, c, "sess-create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: workDir}))
	mustRPC(t, c, "sub", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{})

	// Runtime must immediately report the default LightSandbox executor without blocking sessions_create.
	rt := h.sup.runtimeFor(sess.SessionID)
	if rt == nil {
		t.Fatal("runtime not found")
	}
	state := rt.Agent.ActiveExecutorState()
	if state.Kind != executor.KindLightSandbox || state.ID != DefaultLightSandboxProfileID {
		t.Fatalf("default ActiveExecutorState = %+v, want LightSandbox id=%q", state, DefaultLightSandboxProfileID)
	}

	// Background eager startup should have started pulling.
	select {
	case <-runner.pullStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for background default sandbox pull to start")
	}

	// A concurrent workspace tool call should wait until background startup completes.
	toolDone := make(chan error, 1)
	go func() {
		_, _, err := rt.Agent.ActiveExecutor().ListDirectories(context.Background(), workDir)
		toolDone <- err
	}()

	select {
	case err := <-toolDone:
		t.Fatalf("tool call returned prematurely while pull was blocked: %v", err)
	case <-time.After(40 * time.Millisecond):
	}

	close(runner.blockPullCh)
	select {
	case err := <-toolDone:
		if err != nil {
			t.Fatalf("waiting tool call failed after background start finished: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for tool call to unblock after sandbox startup")
	}

	waitForEventFrame(t, c, 3*time.Second, "SandboxStateSucceeded", func(ef wire.EventFrame) bool {
		return ef.Kind == agent.EventKindSandboxStatus && ef.SandboxStatus != nil &&
			ef.SandboxStatus.State == agent.SandboxStateSucceeded
	})

	// sandbox_start with DefaultLightSandboxProfileID must resolve without a DB row.
	startResp := mustRPC(t, c, "start-default", wire.MethodSandboxStart, wire.SandboxStartParams{
		ProfileID: DefaultLightSandboxProfileID,
		WorkDir:   workDir,
	})
	var startRes wire.SandboxStartResult
	if err := json.Unmarshal(startResp.Result, &startRes); err != nil || startRes.InitID == "" {
		t.Fatalf("sandbox_start(default) = %s, err=%v", string(startResp.Result), err)
	}

	// Cold restore of a session with NO saved LightSandboxSessionState must NOT fall back to local when allow_local=false.
	seedAgent := agent.NewAgent(agent.WithDB(database), agent.WithSessionDirectory(workDir))
	seedAgent.InitializeHistory()
	historyBytes, err := seedAgent.EncodeHistory()
	if err != nil {
		t.Fatalf("EncodeHistory: %v", err)
	}
	_ = seedAgent.Exit()
	seedTranscript, _ := json.Marshal(transcript.Snapshot{Version: transcript.SnapshotVersion})
	conv, err := database.CreateConversationSession(workDir, db.SessionSnapshot{
		Title:      "No Sandbox Row",
		Preview:    "hello",
		History:    historyBytes,
		Transcript: seedTranscript,
	})
	if err != nil {
		t.Fatalf("CreateConversationSession: %v", err)
	}

	c2 := dialRawHub(t, h)
	attach := decodeAttachResult(t, mustRPC(t, c2, "attach-2", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: conv.ID}))
	mustRPC(t, c2, "commit-2", wire.MethodRestoreCommit, wire.RestoreCommitParams{AttachID: attach.AttachID})

	rt2 := h.sup.runtimeFor(conv.ID)
	if rt2 == nil {
		t.Fatal("restored runtime not found")
	}
	state2 := rt2.Agent.ActiveExecutorState()
	if state2.Kind != executor.KindLightSandbox || state2.ID != DefaultLightSandboxProfileID {
		t.Fatalf("cold-restored ActiveExecutorState with allow_local=false = %+v, want default LightSandbox (no local fallback)", state2)
	}
}

func TestAttachWhileSandboxStartingReportsNoActiveTurn(t *testing.T) {
	workDir := t.TempDir()
	runner := newFakeHubPodmanRunner()
	runner.blockPullCh = make(chan struct{})
	runner.pullStarted = make(chan struct{})

	server := slowStreamingMockServer(t, "turn reply", 4, 80*time.Millisecond)
	defer server.Close()
	database := openTestDatabase(t)

	cfg := supervisorConfigFor(server.URL, database, workDir)
	cfg.DefaultLocalExecutor = false
	cfg.PodmanRunner = runner
	h, err := newSupervisedHub(cfg)
	if err != nil {
		t.Fatalf("newSupervisedHub: %v", err)
	}
	defer h.Close()

	c := dialRawHub(t, h)
	sess := decodeAttachResult(t, mustRPC(t, c, "sess-create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: workDir}))
	if sess.ActiveTurnID != "" {
		t.Fatalf("sessions_create ActiveTurnID = %q, want empty while only sandbox is starting", sess.ActiveTurnID)
	}

	select {
	case <-runner.pullStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for background default sandbox pull to start")
	}

	// Wait until the journal has recorded the initial SandboxStateRunning frame.
	rt := h.sup.runtimeFor(sess.SessionID)
	if rt == nil {
		t.Fatal("runtime not found")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_, _, _, initiating, _ := rt.Journal.attachSnapshot()
		if initiating {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Viewing/attaching while the default sandbox is starting must report
	// SandboxInitiating=true, SandboxInitID!="", and ActiveTurnID=="".
	viewer := dialRawHub(t, h)
	viewRes := decodeAttachResult(t, mustRPC(t, viewer, "view-1", wire.MethodSessionsView, wire.SessionsSessionParams{SessionID: sess.SessionID}))
	if viewRes.ActiveTurnID != "" {
		t.Fatalf("sessions_view during sandbox start: ActiveTurnID = %q, want empty", viewRes.ActiveTurnID)
	}
	if !viewRes.SandboxInitiating || viewRes.SandboxInitID == "" {
		t.Fatalf("sessions_view during sandbox start: SandboxInitiating=%v SandboxInitID=%q, want true / non-empty", viewRes.SandboxInitiating, viewRes.SandboxInitID)
	}

	// Unblock sandbox pull and wait for SandboxStateSucceeded.
	mustRPC(t, c, "sub", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{FromSeq: sess.AttachSeq})
	close(runner.blockPullCh)
	waitForEventFrame(t, c, 3*time.Second, "SandboxStateSucceeded", func(ef wire.EventFrame) bool {
		return ef.Kind == agent.EventKindSandboxStatus && ef.SandboxStatus != nil &&
			ef.SandboxStatus.State == agent.SandboxStateSucceeded
	})

	viewAfterSandbox := decodeAttachResult(t, mustRPC(t, viewer, "view-2", wire.MethodSessionsView, wire.SessionsSessionParams{SessionID: sess.SessionID}))
	if viewAfterSandbox.ActiveTurnID != "" || viewAfterSandbox.SandboxInitiating || viewAfterSandbox.SandboxInitID != "" {
		t.Fatalf("sessions_view after sandbox succeeded: ActiveTurnID=%q SandboxInitiating=%v SandboxInitID=%q, want empty/false/empty",
			viewAfterSandbox.ActiveTurnID, viewAfterSandbox.SandboxInitiating, viewAfterSandbox.SandboxInitID)
	}

	// Start a real main LLM turn and confirm sessions_view reports ActiveTurnID != "".
	mustRPC(t, c, "send-1", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "hello", TurnID: "turn-real-1"},
	})
	deadline = time.Now().Add(2 * time.Second)
	var observedTurnID string
	for time.Now().Before(deadline) {
		res := decodeAttachResult(t, mustRPC(t, viewer, "view-turn", wire.MethodSessionsView, wire.SessionsSessionParams{SessionID: sess.SessionID}))
		if res.ActiveTurnID != "" {
			observedTurnID = res.ActiveTurnID
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if observedTurnID != "turn-real-1" {
		t.Fatalf("sessions_view during real turn: ActiveTurnID = %q, want %q", observedTurnID, "turn-real-1")
	}

	// Wait for turn to finish and confirm ActiveTurnID clears.
	waitForEventFrame(t, c, 5*time.Second, "turn end", func(ef wire.EventFrame) bool {
		return ef.Kind == agent.EventKindTurn && ef.End && ef.TurnID == "turn-real-1"
	})
	viewAfterTurn := decodeAttachResult(t, mustRPC(t, viewer, "view-3", wire.MethodSessionsView, wire.SessionsSessionParams{SessionID: sess.SessionID}))
	if viewAfterTurn.ActiveTurnID != "" {
		t.Fatalf("sessions_view after turn end: ActiveTurnID = %q, want empty", viewAfterTurn.ActiveTurnID)
	}
}

func TestHubLightSandboxReceivesMergedGlobalAndSandboxEnv(t *testing.T) {
	workDir := t.TempDir()
	runner := newFakeHubPodmanRunner()

	server := streamingMockServer(t, "ok")
	defer server.Close()
	database := openTestDatabase(t)

	cfg := supervisorConfigFor(server.URL, database, workDir)
	cfg.DefaultLocalExecutor = false
	cfg.PodmanRunner = runner
	cfg.AppConfig.Hub.Executor.Global.Env = map[string]string{
		"TERM":    "xterm-256color",
		"GOPROXY": "https://proxy.golang.org,direct",
		"SHARED":  "from-global",
	}
	cfg.AppConfig.Hub.Executor.Local.Env = map[string]string{
		"LOCAL_ONLY": "should-not-leak",
		"SHARED":     "from-local",
	}
	cfg.AppConfig.Hub.Executor.LightSandbox.Env = map[string]string{
		"SHARED":     "from-sandbox",
		"CARGO_HOME": "/tmp/cargo",
	}

	h, err := newSupervisedHub(cfg)
	if err != nil {
		t.Fatalf("newSupervisedHub: %v", err)
	}
	defer h.Close()

	c := dialRawHub(t, h)
	sess := decodeAttachResult(t, mustRPC(t, c, "sess-create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: workDir}))
	mustRPC(t, c, "sub", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{FromSeq: sess.AttachSeq})

	// Wait for the default sandbox container to be launched.
	deadline := time.Now().Add(3 * time.Second)
	var specs []podman.ContainerRunSpec
	for time.Now().Before(deadline) {
		runner.mu.Lock()
		specs = append([]podman.ContainerRunSpec(nil), runner.runSpecs...)
		runner.mu.Unlock()
		if len(specs) > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if len(specs) == 0 {
		t.Fatal("timed out waiting for default light sandbox RunContainer")
	}
	gotEnv := specs[0].Env
	if gotEnv["TERM"] != "xterm-256color" ||
		gotEnv["GOPROXY"] != "https://proxy.golang.org,direct" ||
		gotEnv["SHARED"] != "from-sandbox" ||
		gotEnv["CARGO_HOME"] != "/tmp/cargo" {
		t.Fatalf("ContainerRunSpec.Env = %#v, want merged _global + light_sandbox env", gotEnv)
	}
	if _, leaked := gotEnv["LOCAL_ONLY"]; leaked {
		t.Fatalf("ContainerRunSpec.Env leaked local-only var: %#v", gotEnv)
	}
}
