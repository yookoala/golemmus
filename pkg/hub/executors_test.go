package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/executor"
	"github.com/yookoala/golemmus/pkg/executor/ssh"
	"github.com/yookoala/golemmus/pkg/wire"
)

// fakeExecutorRunner is the daemon-side stand-in for ssh.Runner: the probe
// reports a Linux host whose installed executor already matches the hub's own
// build version (so EnsureRemoteExecutor is a no-op — no cross-compile), and
// the bridge stream is a net.Pipe served by a real in-process executor.Daemon
// in a temporary root. It counts streams so the registry's open/close
// lifecycle is observable.
type fakeExecutorRunner struct {
	root   string
	daemon *executor.Daemon
	mu     sync.Mutex
	opened int
	closed int
}

func newFakeExecutorRunner(t *testing.T) *fakeExecutorRunner {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "workspace"), 0o755); err != nil {
		t.Fatalf("create fake daemon workspace: %v", err)
	}
	return &fakeExecutorRunner{root: root, daemon: executor.NewDaemon("fake", 0)}
}

func (r *fakeExecutorRunner) counters() (opened, closed int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.opened, r.closed
}

func (r *fakeExecutorRunner) RunSSH(ctx context.Context, target ssh.Target, remoteCommand string, stdin io.Reader) (string, string, error) {
	return "Linux\nx86_64\n" + hubExecutorBuildVersion() + "\n", "", nil
}

func (r *fakeExecutorRunner) StartSSHStream(ctx context.Context, target ssh.Target, remoteCommand string) (io.ReadWriteCloser, error) {
	client, server := net.Pipe()
	r.mu.Lock()
	r.opened++
	r.mu.Unlock()
	go r.daemon.ServeConn(server)
	return &countedStream{ReadWriteCloser: client, runner: r}, nil
}

func (r *fakeExecutorRunner) LocalGoVersion(ctx context.Context) (string, error) {
	return "", errors.New("fake runner has no local Go")
}

func (r *fakeExecutorRunner) LocalCrossBuild(ctx context.Context, goOS, goArch, version, sourceDir string) ([]byte, error) {
	return nil, errors.New("fake runner does not cross-compile")
}

func (r *fakeExecutorRunner) FindLocalSourceDir() string { return "" }

type countedStream struct {
	io.ReadWriteCloser
	runner    *fakeExecutorRunner
	closeOnce sync.Once
}

// writeExecutorCompletion writes one streaming completion chunk with an
// explicit finish reason, in the shape pkg/agent's test servers use.
func writeExecutorCompletion(writer http.ResponseWriter, delta map[string]any, reason string) {
	writer.Header().Set("Content-Type", "text/event-stream")
	encoded, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": delta, "finish_reason": reason}}})
	fmt.Fprintf(writer, "data: %s\n\ndata: [DONE]\n\n", encoded)
}

func executorTestCall(id, name, arguments string) map[string]any {
	return map[string]any{"index": 0, "id": id, "type": "function", "function": map[string]any{"name": name, "arguments": arguments}}
}

func (s *countedStream) Close() error {
	err := s.ReadWriteCloser.Close()
	s.closeOnce.Do(func() {
		s.runner.mu.Lock()
		s.runner.closed++
		s.runner.mu.Unlock()
	})
	return err
}

// executorsOpResult decodes one executors_connect/executors_create result.
func executorsOpResult(t *testing.T, frame rawWireFrame) wire.ExecutorsOpResult {
	t.Helper()
	var result wire.ExecutorsOpResult
	if err := json.Unmarshal(frame.Result, &result); err != nil {
		t.Fatalf("decode executors result: %v", err)
	}
	return result
}

// TestHubExecutorRegistryLifecycle walks the full hub-owned executor flow over
// RPCs with a fake runner and a real in-process daemon: connect (probe +
// bootstrap + bridge dial all daemon-side), the work-directory step, dirs
// pass-through, create (mkdir + remote session + credential persistence keyed
// by the target runtime's row once the row exists), list, switch binding,
// dedupe on reconnect, profile delete closing the registry connection, and
// daemon shutdown closing whatever the registry still holds. A runtime close
// must NOT close the shared remote connection.
func TestHubExecutorRegistryLifecycle(t *testing.T) {
	server := streamingMockServer(t, "executor lifecycle answer")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)
	runner := newFakeExecutorRunner(t)

	cfg := supervisorConfigFor(server.URL, database, directory)
	cfg.AppConfig.Hub.Executor.AllowLocal = true
	cfg.ExecutorRunner = runner
	h, err := newSupervisedHub(cfg)
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	profile, err := database.SaveRemoteExecutorProfile(db.RemoteExecutorProfile{
		Host: "executor.test", User: "tester", Nickname: "fake",
	})
	if err != nil {
		t.Fatalf("save profile: %v", err)
	}
	client := dialRawHub(t, h)
	createdSession := decodeAttachResult(t, mustRPC(t, client, "el-sess-create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory}))
	sessionID := createdSession.SessionID
	runtime := h.sup.runtimeFor(sessionID)
	if runtime == nil {
		t.Fatal("sessions_create did not register runtime")
	}

	// connect dials daemon-side; with no stored credential the hub stops at
	// the work-directory step, keeping the connection for the next RPCs.
	connect := executorsOpResult(t, mustRPC(t, client, "el-connect", wire.MethodExecutorsConnect, wire.ExecutorsConnectParams{ProfileID: profile.ID}))
	if !connect.NeedsWorkDir || connect.Executor.Ready {
		t.Fatalf("first connect = %+v, want needs_work_dir without a ready executor", connect)
	}
	if opened, closed := runner.counters(); opened != 1 || closed != 0 {
		t.Fatalf("runner streams after connect = %d open/%d closed, want 1/0", opened, closed)
	}

	// dirs pass through to the daemon-side filesystem.
	dirsFrame := mustRPC(t, client, "el-dirs", wire.MethodExecutorsDirs, wire.ExecutorsDirsParams{
		ExecutorID: profile.ID, Prefix: filepath.Join(runner.root, "workspace"),
	})
	var dirs wire.ExecutorsDirsResult
	if err := json.Unmarshal(dirsFrame.Result, &dirs); err != nil {
		t.Fatalf("decode executors_dirs: %v", err)
	}
	if !dirs.ExactExists {
		t.Fatalf("executors_dirs on %s: exact_exists = false, want true", filepath.Join(runner.root, "workspace"))
	}

	// create: mkdir + remote session with a generated credential, immediately
	// persisted under the runtime's session row id.
	newDir := filepath.Join(runner.root, "workspace", "remote-work")
	created := executorsOpResult(t, mustRPC(t, client, "el-create", wire.MethodExecutorsCreate, wire.ExecutorsCreateParams{
		ProfileID: profile.ID, WorkDir: newDir, CreateIfMissing: true,
	}))
	if !created.Executor.Ready || created.Executor.ID != profile.ID || !created.Executor.IsRemote {
		t.Fatalf("create result = %+v, want a ready remote executor for profile %s", created, profile.ID)
	}
	if created.Executor.WorkDir != newDir {
		t.Fatalf("created executor work dir = %q, want %q", created.Executor.WorkDir, newDir)
	}

	cred, err := database.GetExecutorSessionCredential(sessionID, profile.ID)
	if err != nil {
		t.Fatalf("load executor session credential: %v", err)
	}
	if cred == nil || cred.Password == "" || cred.WorkDir != newDir {
		t.Fatalf("stored credential = %+v, want one keyed by session %s for %s", cred, sessionID, newDir)
	}

	// list reports the connected executor, the profile, and host hints.
	listFrame := mustRPC(t, client, "el-list", wire.MethodExecutorsList, struct{}{})
	var list wire.ExecutorsListResult
	if err := json.Unmarshal(listFrame.Result, &list); err != nil {
		t.Fatalf("decode executors_list: %v", err)
	}
	if len(list.Executors) != 1 || list.Executors[0].ID != profile.ID || !list.Executors[0].Ready {
		t.Fatalf("executors_list executors = %+v, want the one ready executor", list.Executors)
	}
	if len(list.Profiles) != 1 || list.Profiles[0].ID != profile.ID {
		t.Fatalf("executors_list profiles = %+v, want the saved profile", list.Profiles)
	}

	// switch rebinds the runtime: state and system prompt follow.
	switchFrame := mustRPC(t, client, "el-switch", wire.MethodExecutorSwitch, wire.ExecutorSwitchParams{ExecutorID: profile.ID})
	var switched wire.ExecutorSwitchResult
	if err := json.Unmarshal(switchFrame.Result, &switched); err != nil {
		t.Fatalf("decode executor_switch: %v", err)
	}
	state := runtime.Agent.ActiveExecutorState()
	if state.ID != profile.ID || !state.IsRemote || state.WorkDir != newDir {
		t.Fatalf("active executor state = %+v, want profile %s remote at %s", state, profile.ID, newDir)
	}
	if switched.State.ID != profile.ID {
		t.Fatalf("switch result = %+v, want the switched state", switched)
	}
	if prompt := promptOfAgent(t, runtime.Agent); !strings.Contains(prompt, "<remote_executor>") {
		t.Fatalf("switched system prompt lacks the <remote_executor> block:\n%s", prompt)
	}

	// Closing the runtime keeps the shared registry connection open.
	h.sup.closeRuntimeNow(runtime)
	if opened, closed := runner.counters(); opened != 1 || closed != 0 {
		t.Fatalf("runner streams after runtime close = %d open/%d closed, want 1/0: runtime close must not close a shared executor", opened, closed)
	}
	listFrame = mustRPC(t, client, "el-list-2", wire.MethodExecutorsList, struct{}{})
	if err := json.Unmarshal(listFrame.Result, &list); err != nil {
		t.Fatalf("decode executors_list: %v", err)
	}
	if len(list.Executors) != 1 || !list.Executors[0].Ready {
		t.Fatalf("executors after runtime close = %+v, want the registry entry intact", list.Executors)
	}

	// Create a new session so executors_connect has an active target runtime.
	mustRPC(t, client, "el-sess-create-2", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory})

	// Reconnect dedupes by identity: the previous daemon stream closes.
	reconnect := executorsOpResult(t, mustRPC(t, client, "el-connect-2", wire.MethodExecutorsConnect, wire.ExecutorsConnectParams{ProfileID: profile.ID}))
	if reconnect.Executor.ID != profile.ID {
		t.Fatalf("reconnect result = %+v, want the same profile identity", reconnect)
	}
	if opened, closed := runner.counters(); opened != 2 || closed != 1 {
		t.Fatalf("runner streams after reconnect = %d open/%d closed, want 2/1 (dedupe closes the old stream)", opened, closed)
	}

	// delete removes the profile and closes its registry connection.
	mustRPC(t, client, "el-delete", wire.MethodExecutorsDelete, wire.ExecutorsDeleteParams{ProfileID: profile.ID})
	if opened, closed := runner.counters(); opened != 2 || closed != 2 {
		t.Fatalf("runner streams after delete = %d open/%d closed, want 2/2", opened, closed)
	}
	listFrame = mustRPC(t, client, "el-list-3", wire.MethodExecutorsList, struct{}{})
	if err := json.Unmarshal(listFrame.Result, &list); err != nil {
		t.Fatalf("decode executors_list: %v", err)
	}
	if len(list.Executors) != 0 || len(list.Profiles) != 0 {
		t.Fatalf("after delete: executors = %+v profiles = %+v, want both empty", list.Executors, list.Profiles)
	}

	// Daemon shutdown closes whatever the registry still holds.
	profile2, err := database.SaveRemoteExecutorProfile(db.RemoteExecutorProfile{Host: "second.test", User: "tester", Nickname: "second"})
	if err != nil {
		t.Fatalf("save second profile: %v", err)
	}
	executorsOpResult(t, mustRPC(t, client, "el-connect-3", wire.MethodExecutorsConnect, wire.ExecutorsConnectParams{ProfileID: profile2.ID}))
	if opened, closed := runner.counters(); opened != 3 || closed != 2 {
		t.Fatalf("runner streams before shutdown = %d open/%d closed, want 3/2", opened, closed)
	}
	h.Close()
	if opened, closed := runner.counters(); opened != 3 || closed != 3 {
		t.Fatalf("runner streams after hub Close = %d open/%d closed, want 3/3 (daemon shutdown closes the registry)", opened, closed)
	}
}

// TestExecutorSwitchBindsRuntimeAndRejectsSubagents pins that executor_switch
// rebinds the target runtime and that a switch while a background subagent is
// running is refused with the typed subagents_running reason, and that the
// local fallback restores a local executor bound to the runtime directory.
func TestExecutorSwitchBindsRuntimeAndRejectsSubagents(t *testing.T) {
	releaseChild := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseChild) }) }
	defer release()

	var parentSpawns sync.Map
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			http.Error(writer, err.Error(), http.StatusBadRequest)
			return
		}
		latestUser := ""
		for _, message := range payload.Messages {
			if message.Role == "user" {
				latestUser = message.Content
			}
		}
		switch {
		case latestUser == "spawn a background subagent":
			if _, seen := parentSpawns.LoadOrStore("spawn", true); !seen {
				writeExecutorCompletion(writer, map[string]any{
					"tool_calls": []any{executorTestCall("spawn-el", "subagent_spawn", `{"prompt":"SLOW_CHILD","background":true}`)},
				}, "tool_calls")
				return
			}
			writeExecutorCompletion(writer, map[string]any{"content": "parent continues"}, "stop")
		case latestUser == "SLOW_CHILD":
			<-releaseChild
			writeExecutorCompletion(writer, map[string]any{"content": "slow child done"}, "stop")
		case strings.Contains(latestUser, "Result (JSON):"):
			writeExecutorCompletion(writer, map[string]any{"content": "parent acknowledged the subagent"}, "stop")
		default:
			writeExecutorCompletion(writer, map[string]any{"content": "parent done"}, "stop")
		}
	}))
	defer server.Close()

	database := openTestDatabase(t)
	directory := testSessionDirectory(t)
	runner := newFakeExecutorRunner(t)
	cfg := supervisorConfigFor(server.URL, database, directory)
	cfg.AppConfig.Hub.Executor.AllowLocal = true
	cfg.ExecutorRunner = runner
	h, err := newSupervisedHub(cfg)
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()
	profile, err := database.SaveRemoteExecutorProfile(db.RemoteExecutorProfile{
		Host: "switch.test", User: "tester", Nickname: "switch",
	})
	if err != nil {
		t.Fatalf("save profile: %v", err)
	}
	client := dialRawHub(t, h)
	createdSess := decodeAttachResult(t, mustRPC(t, client, "sw-sess-create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory}))
	runtime := h.sup.runtimeFor(createdSess.SessionID)

	executorsOpResult(t, mustRPC(t, client, "sw-connect", wire.MethodExecutorsConnect, wire.ExecutorsConnectParams{ProfileID: profile.ID}))
	newDir := filepath.Join(runner.root, "workspace", "switched")
	executorsOpResult(t, mustRPC(t, client, "sw-create", wire.MethodExecutorsCreate, wire.ExecutorsCreateParams{
		ProfileID: profile.ID, WorkDir: newDir, CreateIfMissing: true,
	}))
	mustRPC(t, client, "sw-switch", wire.MethodExecutorSwitch, wire.ExecutorSwitchParams{ExecutorID: profile.ID})
	if state := runtime.Agent.ActiveExecutorState(); state.ID != profile.ID || !state.IsRemote {
		t.Fatalf("active executor after switch = %+v, want the remote profile %s", state, profile.ID)
	}

	// A background subagent under way blocks the switch with the typed reason.
	mustRPC(t, client, "sw-spawn", wire.MethodSend, wire.SendParams{Request: agent.Request{Content: "spawn a background subagent", TurnID: "sw-turn"}})
	if !waitForActiveSubagents(t, runtime, 15*time.Second) {
		t.Fatal("the spawned background subagent never became active")
	}
	frame := rpcRoundTrip(t, client, "sw-switch-2", wire.MethodExecutorSwitch, wire.ExecutorSwitchParams{ExecutorID: profile.ID})
	if !strings.Contains(frame.Error, "subagents_running") {
		t.Fatalf("switch while subagents run = %q, want the typed subagents_running rejection", frame.Error)
	}
	if state := runtime.Agent.ActiveExecutorState(); state.ID != profile.ID {
		t.Fatalf("refused switch changed the active executor: %+v", state)
	}

	release()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) && runtime.Agent.HasActiveSubagents() {
		time.Sleep(10 * time.Millisecond)
	}
	if runtime.Agent.HasActiveSubagents() {
		t.Fatal("the background subagent never finished")
	}

	// The local fallback restores the agent's local executor (pkg/agent's
	// SwitchExecutor(nil) semantics: bound to the agent's local work dir).
	mustRPC(t, client, "sw-local", wire.MethodExecutorSwitch, wire.ExecutorSwitchParams{ExecutorID: "local"})
	if state := runtime.Agent.ActiveExecutorState(); state.ID != "local" || state.IsRemote || state.WorkDir == "" {
		t.Fatalf("active executor after local switch = %+v, want the agent's local fallback", state)
	}
}

func waitForActiveSubagents(t *testing.T, rt *Runtime, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if rt.Agent.HasActiveSubagents() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// TestExecutorRoleGate pins the Phase 5 role classification: the executor
// connection RPCs are hub-global and allowed for viewer and unattached
// connections, while executor_switch is controller-only on the target runtime
// and a viewer gets the typed viewer_readonly rejection.
func TestExecutorRoleGate(t *testing.T) {
	server := streamingMockServer(t, "role gate answer")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)
	runner := newFakeExecutorRunner(t)

	cfg := supervisorConfigFor(server.URL, database, directory)
	cfg.AppConfig.Hub.Executor.AllowLocal = true
	cfg.ExecutorRunner = runner
	h, err := newSupervisedHub(cfg)
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()
	profile, err := database.SaveRemoteExecutorProfile(db.RemoteExecutorProfile{
		Host: "gate.test", User: "tester", Nickname: "gate",
	})
	if err != nil {
		t.Fatalf("save profile: %v", err)
	}

	controller := dialRawHub(t, h)
	createdSess := decodeAttachResult(t, mustRPC(t, controller, "rg-create-sess", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory}))
	sessionID := createdSess.SessionID
	executorsOpResult(t, mustRPC(t, controller, "rg-connect", wire.MethodExecutorsConnect, wire.ExecutorsConnectParams{ProfileID: profile.ID}))
	newDir := filepath.Join(runner.root, "workspace", "gate")
	executorsOpResult(t, mustRPC(t, controller, "rg-create", wire.MethodExecutorsCreate, wire.ExecutorsCreateParams{
		ProfileID: profile.ID, WorkDir: newDir, CreateIfMissing: true,
	}))

	viewer := dialRawHub(t, h)
	mustRPC(t, viewer, "rg-view", wire.MethodSessionsView, wire.SessionsSessionParams{SessionID: sessionID})

	// Connection RPCs are hub-global resources: the viewer may use them.
	mustRPC(t, viewer, "rg-v-list", wire.MethodExecutorsList, struct{}{})
	mustRPC(t, viewer, "rg-v-connect", wire.MethodExecutorsConnect, wire.ExecutorsConnectParams{ProfileID: profile.ID})
	mustRPC(t, viewer, "rg-v-dirs", wire.MethodExecutorsDirs, wire.ExecutorsDirsParams{ExecutorID: profile.ID, Prefix: filepath.Join(runner.root, "workspace")})

	// executor_switch on the viewer's target runtime is controller-only.
	frame := rpcRoundTrip(t, viewer, "rg-v-switch", wire.MethodExecutorSwitch, wire.ExecutorSwitchParams{ExecutorID: profile.ID})
	if !strings.Contains(frame.Error, "viewer_readonly") {
		t.Fatalf("viewer executor_switch = %q, want the typed viewer_readonly rejection", frame.Error)
	}

	// An unattached connection cannot switch another session's executor.
	unattached := dialRawHub(t, h)
	frame = rpcRoundTrip(t, unattached, "rg-u-switch", wire.MethodExecutorSwitch, wire.ExecutorSwitchParams{SessionID: sessionID, ExecutorID: profile.ID})
	if !strings.Contains(frame.Error, "viewer_readonly") {
		t.Fatalf("unattached executor_switch = %q, want viewer_readonly rejection", frame.Error)
	}

	// The controller itself may switch.
	mustRPC(t, controller, "rg-c-switch", wire.MethodExecutorSwitch, wire.ExecutorSwitchParams{ExecutorID: profile.ID})
	if state := h.sup.runtimeFor(sessionID).Agent.ActiveExecutorState(); state.ID != profile.ID {
		t.Fatalf("active executor after controller switch = %+v, want profile %s", state, profile.ID)
	}
}

func TestExecutorSwitchLocalGateAndListAllowLocal(t *testing.T) {
	server := streamingMockServer(t, "ok")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	// Default config: allow_local == false.
	cfg := supervisorConfigFor(server.URL, database, directory)
	h, err := newSupervisedHub(cfg)
	if err != nil {
		t.Fatalf("newSupervisedHub(default): %v", err)
	}
	defer h.Close()

	c := dialRawHub(t, h)
	mustRPC(t, c, "sess-1", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory})

	listFrame := mustRPC(t, c, "list-1", wire.MethodExecutorsList, struct{}{})
	var list wire.ExecutorsListResult
	if err := json.Unmarshal(listFrame.Result, &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if list.AllowLocal {
		t.Fatal("AllowLocal = true, want false by default")
	}
	if len(list.SandboxProfiles) == 0 || list.SandboxProfiles[0].ID != DefaultLightSandboxProfileID {
		t.Fatalf("expected built-in default sandbox profile in SandboxProfiles, got %+v", list.SandboxProfiles)
	}

	for _, id := range []string{"local", ""} {
		resp := rpcRoundTrip(t, c, "sw-denied-"+id, wire.MethodExecutorSwitch, wire.ExecutorSwitchParams{ExecutorID: id})
		if !strings.Contains(resp.Error, localDisabledReason) {
			t.Fatalf("executor_switch(%q) error = %q, want %q", id, resp.Error, localDisabledReason)
		}
	}

	// Explicit allow_local == true.
	cfgAllowed := supervisorConfigFor(server.URL, database, directory)
	cfgAllowed.AppConfig.Hub.Executor.AllowLocal = true
	hAllowed, err := newSupervisedHub(cfgAllowed)
	if err != nil {
		t.Fatalf("newSupervisedHub(allow_local=true): %v", err)
	}
	defer hAllowed.Close()

	cAllowed := dialRawHub(t, hAllowed)
	mustRPC(t, cAllowed, "sess-2", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory})

	listFrame2 := mustRPC(t, cAllowed, "list-2", wire.MethodExecutorsList, struct{}{})
	var list2 wire.ExecutorsListResult
	if err := json.Unmarshal(listFrame2.Result, &list2); err != nil {
		t.Fatalf("decode list2: %v", err)
	}
	if !list2.AllowLocal {
		t.Fatal("AllowLocal = false, want true when configured")
	}
	mustRPC(t, cAllowed, "sw-ok", wire.MethodExecutorSwitch, wire.ExecutorSwitchParams{ExecutorID: "local"})
}
