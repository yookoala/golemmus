package podman_test

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/executor"
	"github.com/yookoala/golemmus/pkg/executor/podman"
)

func TestBuildRunArgsSELinuxRootlessPodmanInPodmanAndReadOnlyMounts(t *testing.T) {
	spec := podman.ContainerRunSpec{
		Name:            "golemmus-sandbox-1234",
		SessionKey:      "sess-abc",
		Image:           "ghcr.io/org/go-dev:latest",
		ExecutorBinPath: "/home/u/.local/share/golemmus/bin/golemmus-executor-linux-amd64",
		WorkDir:         "/work/proj",
		Mounts: []executor.MountSpec{
			{Path: "/work/proj", ReadOnly: false},
			{Path: "/work/proj", ReadOnly: false}, // duplicate should be deduplicated
			{Path: "/home/u/.config/someapp/config.json", ReadOnly: true},
			{Path: "/work/shared", ReadOnly: false},
		},
		FuseAvailable: true,
	}

	args := podman.BuildRunArgs(spec)
	want := []string{
		"run", "-d", "--rm",
		"--name", "golemmus-sandbox-1234",
		"--label", "golemmus.sandbox=true",
		"--label", "golemmus.session=sess-abc",
		"--user", "0:0",
		"--security-opt", "label=disable",
		"--security-opt", "seccomp=unconfined",
		"--device", "/dev/fuse",
		"-v", "/home/u/.local/share/golemmus/bin/golemmus-executor-linux-amd64:/run/golemmus/golemmus-executor:ro",
		"-v", "/work/proj:/work/proj",
		"-v", "/home/u/.config/someapp/config.json:/home/u/.config/someapp/config.json:ro",
		"-v", "/work/shared:/work/shared",
		"-w", "/work/proj",
		"--entrypoint", "/run/golemmus/golemmus-executor",
		"ghcr.io/org/go-dev:latest",
		"daemon", "--socket", "/tmp/golemmus-executor.sock", "--idle-timeout", "0",
	}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("BuildRunArgs(fuse=true) =\n  %#v\nwant:\n  %#v", args, want)
	}
	for _, arg := range args {
		if strings.HasSuffix(arg, ":Z") || strings.HasSuffix(arg, ":z") || strings.Contains(arg, ":Z,") || strings.Contains(arg, ":z,") {
			t.Fatalf("BuildRunArgs must never include SELinux mount relabel flags, got %q", arg)
		}
	}

	// Without /dev/fuse
	spec.FuseAvailable = false
	noFuseArgs := podman.BuildRunArgs(spec)
	for i := 0; i < len(noFuseArgs); i++ {
		if noFuseArgs[i] == "/dev/fuse" {
			t.Fatalf("BuildRunArgs(fuse=false) unexpectedly included /dev/fuse: %#v", noFuseArgs)
		}
	}
}

func TestStreamProgressLinesSplitsCRAndLFAndCollectsWarnings(t *testing.T) {
	raw := "Copying blob 123... 15%\rCopying blob 123... 100%\rWARN[0000] rootless overlay warning\nWriting manifest\r\n"
	var lines []string
	var warnings []string
	if err := podman.StreamProgressLines(strings.NewReader(raw), func(line string) {
		lines = append(lines, line)
		if podman.IsWarningLine(line) {
			warnings = append(warnings, line)
		}
	}); err != nil {
		t.Fatalf("StreamProgressLines: %v", err)
	}
	wantLines := []string{
		"Copying blob 123... 15%",
		"Copying blob 123... 100%",
		"WARN[0000] rootless overlay warning",
		"Writing manifest",
	}
	if !reflect.DeepEqual(lines, wantLines) {
		t.Fatalf("lines = %#v, want %#v", lines, wantLines)
	}
	if len(warnings) != 1 || warnings[0] != "WARN[0000] rootless overlay warning" {
		t.Fatalf("warnings = %#v", warnings)
	}
}

func TestStartInitialImageAndContainerfileFlowsWithWarnings(t *testing.T) {
	workDir := t.TempDir()
	runner := newFakePodmanRunner(t)
	runner.pullLines = []string{
		"Resolved \"ghcr.io/org/go-dev:latest\"",
		"WARN[0001] Failed to decode the keys [\"storage.options\"]",
		"Copying config sha256:abcd",
	}

	imgProfile := db.LightSandboxProfile{
		ID:         "prof-img-1",
		Name:       "Go Dev",
		SourceType: db.SandboxSourceImage,
		ImageRef:   "ghcr.io/org/go-dev:latest",
	}
	sbImg, err := podman.NewLightSandboxExecutor(podman.Config{
		Profile:         imgProfile,
		LocalSessionKey: "sess-1",
		WorkDir:         workDir,
		ExpectedVersion: "test-version",
		Runner:          runner,
	})
	if err != nil {
		t.Fatalf("NewLightSandboxExecutor(image): %v", err)
	}
	defer sbImg.Close()

	var progressStages []string
	var lastWarnings string
	warnings, err := sbImg.StartInitial(context.Background(), func(stage, warn string) {
		progressStages = append(progressStages, stage)
		lastWarnings = warn
	})
	if err != nil {
		t.Fatalf("StartInitial(image): %v", err)
	}
	if !strings.Contains(warnings, "WARN[0001]") || !strings.Contains(lastWarnings, "WARN[0001]") {
		t.Fatalf("expected WARN line in warnings=%q and progress lastWarnings=%q", warnings, lastWarnings)
	}
	if len(progressStages) == 0 {
		t.Fatal("expected onProgress updates during StartInitial")
	}
	if len(runner.pulledImages) != 1 || runner.pulledImages[0] != "ghcr.io/org/go-dev:latest" {
		t.Fatalf("pulledImages = %#v", runner.pulledImages)
	}
	if len(runner.runSpecs) != 1 || runner.runSpecs[0].Image != "ghcr.io/org/go-dev:latest" {
		t.Fatalf("runSpecs = %#v", runner.runSpecs)
	}

	// Containerfile flow
	cfPath := filepath.Join(t.TempDir(), "Containerfile")
	if err := os.WriteFile(cfPath, []byte("FROM registry.fedoraproject.org/fedora:41\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfProfile := db.LightSandboxProfile{
		ID:                "prof-cf-2",
		Name:              "Fedora Custom",
		SourceType:        db.SandboxSourceContainerfile,
		ContainerfilePath: cfPath,
	}
	sbCF, err := podman.NewLightSandboxExecutor(podman.Config{
		Profile:         cfProfile,
		LocalSessionKey: "sess-2",
		WorkDir:         workDir,
		ExpectedVersion: "test-version",
		Runner:          runner,
	})
	if err != nil {
		t.Fatalf("NewLightSandboxExecutor(containerfile): %v", err)
	}
	defer sbCF.Close()

	if _, err := sbCF.StartInitial(context.Background(), nil); err != nil {
		t.Fatalf("StartInitial(containerfile): %v", err)
	}
	wantTag := "localhost/golemmus-sandbox:prof-cf-2"
	if len(runner.builtTags) != 1 || runner.builtTags[0] != wantTag || runner.builtFiles[0] != cfPath {
		t.Fatalf("builtTags=%#v builtFiles=%#v; want tag %q file %q", runner.builtTags, runner.builtFiles, wantTag, cfPath)
	}
	if len(runner.runSpecs) != 2 || runner.runSpecs[1].Image != wantTag {
		t.Fatalf("second runSpec = %#v, want image %q", runner.runSpecs, wantTag)
	}
}

func TestMissingHostMountPathFailsBeforePodmanRun(t *testing.T) {
	workDir := t.TempDir()
	missingCfg := filepath.Join(t.TempDir(), "does-not-exist.json")
	runner := newFakePodmanRunner(t)

	sb, err := podman.NewLightSandboxExecutor(podman.Config{
		Profile: db.LightSandboxProfile{
			ID:         "prof-missing",
			Name:       "Go Dev",
			SourceType: db.SandboxSourceImage,
			ImageRef:   "ghcr.io/org/go-dev:latest",
		},
		LocalSessionKey: "sess-missing",
		WorkDir:         workDir,
		Mounts: []executor.MountSpec{
			{Path: workDir, ReadOnly: false},
			{Path: missingCfg, ReadOnly: true},
		},
		ExpectedVersion: "test-version",
		Runner:          runner,
	})
	if err != nil {
		t.Fatalf("NewLightSandboxExecutor: %v", err)
	}
	defer sb.Close()

	_, err = sb.StartInitial(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), missingCfg) {
		t.Fatalf("StartInitial error = %v, want missing path error mentioning %q", err, missingCfg)
	}
	if len(runner.runSpecs) != 0 || len(runner.pulledImages) != 0 {
		t.Fatalf("expected zero container runs/pulls when mount is missing, got runs=%d pulls=%d", len(runner.runSpecs), len(runner.pulledImages))
	}
}

func TestExecuteWorkspaceToolAutoRestartsDeadOrUnstartedContainer(t *testing.T) {
	workDir := t.TempDir()
	extraDir := t.TempDir()
	roFile := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(roFile, []byte(`{"mode":"ro"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	runner := newFakePodmanRunner(t)
	runner.pullLines = []string{"WARN[0000] cgroup v2 note"}

	mounts := []executor.MountSpec{
		{Path: workDir, ReadOnly: false},
		{Path: extraDir, ReadOnly: false},
		{Path: roFile, ReadOnly: true},
	}

	var restartingCount, restartedCount, failedCount int
	var lastRestartWarnings string
	var lastRestartIdentity executor.Identity

	sb, err := podman.NewLightSandboxExecutor(podman.Config{
		Profile: db.LightSandboxProfile{
			ID:         "prof-auto",
			Name:       "Auto Sandbox",
			SourceType: db.SandboxSourceImage,
			ImageRef:   "ghcr.io/org/go-dev:latest",
		},
		LocalSessionKey: "sess-restored",
		WorkDir:         workDir,
		Mounts:          mounts,
		ExpectedVersion: "test-version",
		Runner:          runner,
	})
	if err != nil {
		t.Fatalf("NewLightSandboxExecutor: %v", err)
	}
	defer sb.Close()

	sb.SetRestartHooks(podman.RestartHooks{
		OnRestarting: func(status string) {
			restartingCount++
		},
		OnRestarted: func(warnings string, identity executor.Identity) {
			restartedCount++
			lastRestartWarnings = warnings
			lastRestartIdentity = identity
		},
		OnFailed: func(err error, output string) {
			failedCount++
		},
	})

	// 1. Unstarted restored container (containerID == ""): concurrent tool calls serialize restart once
	var wg sync.WaitGroup
	errs := make([]error, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			res, callErr := sb.ExecuteWorkspaceTool(context.Background(), "bash", `{"command":"pwd"}`)
			if callErr != nil {
				errs[idx] = callErr
				return
			}
			if res.Status != "success" {
				errs[idx] = errors.New(res.Message)
			}
		}(i)
	}
	wg.Wait()
	for i, callErr := range errs {
		if callErr != nil {
			t.Fatalf("concurrent initial call %d failed: %v", i, callErr)
		}
	}
	writeRes, err := sb.ExecuteWorkspaceTool(context.Background(), "write_file", `{"filename":"hello.txt","content":"first-container"}`)
	if err != nil || writeRes.Status != "success" {
		t.Fatalf("write_file on started container = %#v, %v", writeRes, err)
	}
	readRes, err := sb.ExecuteWorkspaceTool(context.Background(), "read", `{"filename":"hello.txt"}`)
	if err != nil || readRes.Status != "success" || readRes.Raw != "first-container" {
		t.Fatalf("read on started container = %#v, %v", readRes, err)
	}
	if restartingCount != 1 || restartedCount != 1 || failedCount != 0 {
		t.Fatalf("hooks after concurrent initial lazy start: restarting=%d restarted=%d failed=%d; want 1, 1, 0", restartingCount, restartedCount, failedCount)
	}
	if !strings.Contains(lastRestartWarnings, "WARN[0000]") {
		t.Fatalf("lastRestartWarnings = %q, want WARN[0000]", lastRestartWarnings)
	}
	if !reflect.DeepEqual(lastRestartIdentity.Mounts, mounts) {
		t.Fatalf("restart identity mounts = %#v, want %#v", lastRestartIdentity.Mounts, mounts)
	}

	// Read-only mount enforcement even without caller-supplied SecurityContext
	roWrite, err := sb.ExecuteWorkspaceTool(context.Background(), "write_file", `{"filename":`+quoteString(roFile)+`,"content":"nope"}`)
	if err != nil || roWrite.Status != "error" || !strings.Contains(roWrite.Message, "read-only") {
		t.Fatalf("write_file to roFile = %#v, %v; want read-only error", roWrite, err)
	}

	// 2. Mark active container stopped -> next tool call detects and restarts with identical mounts & workdir
	firstCID := runner.lastContainerID()
	runner.setRunning(firstCID, false)

	extraTarget := filepath.Join(extraDir, "after-restart.txt")
	writeRes2, err := sb.ExecuteWorkspaceTool(context.Background(), "write_file", `{"filename":`+quoteString(extraTarget)+`,"content":"second-container"}`)
	if err != nil || writeRes2.Status != "success" {
		t.Fatalf("write_file after container stop = %#v, %v", writeRes2, err)
	}
	if restartingCount != 2 || restartedCount != 2 || failedCount != 0 {
		t.Fatalf("hooks after dead-container restart: restarting=%d restarted=%d failed=%d; want 2, 2, 0", restartingCount, restartedCount, failedCount)
	}
	secondCID := runner.lastContainerID()
	if secondCID == firstCID {
		t.Fatalf("expected fresh container ID on restart, still got %q", secondCID)
	}
	if len(runner.runSpecs) != 2 {
		t.Fatalf("len(runSpecs) = %d, want 2", len(runner.runSpecs))
	}
	if runner.runSpecs[1].WorkDir != workDir || !reflect.DeepEqual(runner.runSpecs[1].Mounts, mounts) {
		t.Fatalf("restarted spec = %+v, want workDir=%q mounts=%#v", runner.runSpecs[1], workDir, mounts)
	}

	// 3. Failure during restart triggers OnFailed
	runner.setRunning(secondCID, false)
	runner.runErr = errors.New("podman run boom")
	_, err = sb.ExecuteWorkspaceTool(context.Background(), "read", `{"filename":"hello.txt"}`)
	if err == nil || !strings.Contains(err.Error(), "podman run boom") {
		t.Fatalf("expected restart failure error, got %v", err)
	}
	if restartingCount != 3 || restartedCount != 2 || failedCount != 1 {
		t.Fatalf("hooks after failed restart: restarting=%d restarted=%d failed=%d; want 3, 2, 1", restartingCount, restartedCount, failedCount)
	}
}

func TestCloseStopsAndRemovesPodmanContainer(t *testing.T) {
	workDir := t.TempDir()
	runner := newFakePodmanRunner(t)

	sb, err := podman.NewLightSandboxExecutor(podman.Config{
		Profile: db.LightSandboxProfile{
			ID:         "prof-close",
			Name:       "Close Test",
			SourceType: db.SandboxSourceImage,
			ImageRef:   "ghcr.io/org/go-dev:latest",
		},
		LocalSessionKey: "sess-close",
		WorkDir:         workDir,
		ExpectedVersion: "test-version",
		Runner:          runner,
	})
	if err != nil {
		t.Fatalf("NewLightSandboxExecutor: %v", err)
	}
	if _, err := sb.StartInitial(context.Background(), nil); err != nil {
		t.Fatalf("StartInitial: %v", err)
	}
	cid := runner.lastContainerID()
	if err := sb.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	removed := runner.removedList()
	if len(removed) != 1 || removed[0] != cid {
		t.Fatalf("removed containers = %#v, want [%q]", removed, cid)
	}
}

type fakePodmanRunner struct {
	mu           sync.Mutex
	binPath      string
	pullLines    []string
	buildLines   []string
	pulledImages []string
	builtFiles   []string
	builtTags    []string
	runSpecs     []podman.ContainerRunSpec
	containers   map[string]*fakeContainer
	containerSeq int
	lastCID      string
	removed      []string
	runErr       error
}

type fakeContainer struct {
	running bool
	daemon  *executor.Daemon
}

func newFakePodmanRunner(t *testing.T) *fakePodmanRunner {
	t.Helper()
	binPath := filepath.Join(t.TempDir(), "golemmus-executor")
	if err := os.WriteFile(binPath, []byte("fake"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &fakePodmanRunner{
		binPath:    binPath,
		containers: make(map[string]*fakeContainer),
	}
	t.Cleanup(func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, c := range r.containers {
			_ = c.daemon.Close()
		}
	})
	return r
}

func (r *fakePodmanRunner) HostArch(context.Context) (string, string, error) {
	return "x86_64", "amd64", nil
}

func (r *fakePodmanRunner) EnsureExecutorBinary(context.Context, string, string, func(string)) (string, error) {
	return r.binPath, nil
}

func (r *fakePodmanRunner) PullImage(_ context.Context, imageRef string, onLine func(string)) error {
	r.mu.Lock()
	r.pulledImages = append(r.pulledImages, imageRef)
	lines := append([]string(nil), r.pullLines...)
	r.mu.Unlock()
	for _, l := range lines {
		if onLine != nil {
			onLine(l)
		}
	}
	return nil
}

func (r *fakePodmanRunner) BuildContainerfile(_ context.Context, containerfilePath, imageTag string, onLine func(string)) error {
	r.mu.Lock()
	r.builtFiles = append(r.builtFiles, containerfilePath)
	r.builtTags = append(r.builtTags, imageTag)
	lines := append([]string(nil), r.buildLines...)
	r.mu.Unlock()
	for _, l := range lines {
		if onLine != nil {
			onLine(l)
		}
	}
	return nil
}

func (r *fakePodmanRunner) RunContainer(_ context.Context, spec podman.ContainerRunSpec, _ func(string)) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.runErr != nil {
		return "", r.runErr
	}
	r.containerSeq++
	cid := "ctr-" + string(rune('0'+r.containerSeq))
	daemon := executor.NewDaemon("test-version", time.Minute)
	r.containers[cid] = &fakeContainer{running: true, daemon: daemon}
	r.runSpecs = append(r.runSpecs, spec)
	r.lastCID = cid
	return cid, nil
}

func (r *fakePodmanRunner) IsContainerRunning(_ context.Context, containerID string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.containers[containerID]
	if !ok {
		return false, nil
	}
	return c.running, nil
}

func (r *fakePodmanRunner) RemoveContainer(_ context.Context, containerID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.removed = append(r.removed, containerID)
	if c, ok := r.containers[containerID]; ok {
		c.running = false
		_ = c.daemon.Close()
	}
	return nil
}

func (r *fakePodmanRunner) StartExecStream(_ context.Context, containerID string, _ []string) (io.ReadWriteCloser, error) {
	r.mu.Lock()
	c, ok := r.containers[containerID]
	r.mu.Unlock()
	if !ok || !c.running {
		return nil, errors.New("container is not running")
	}
	clientConn, serverConn := net.Pipe()
	go c.daemon.ServeConn(serverConn)
	return clientConn, nil
}

func (r *fakePodmanRunner) lastContainerID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastCID
}

func (r *fakePodmanRunner) setRunning(cid string, running bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.containers[cid]; ok {
		c.running = running
		if !running {
			_ = c.daemon.Close()
		}
	}
}

func (r *fakePodmanRunner) removedList() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.removed...)
}

func quoteString(s string) string {
	return `"` + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`) + `"`
}

func TestEnsureHostExecutorBinaryReusesMatchingCache(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	cacheDir := filepath.Join(home, ".local", "share", "golemmus", "bin")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cacheBin := filepath.Join(cacheDir, "golemmus-executor-linux-amd64")
	script := "#!/bin/sh\nif [ \"$1\" = \"version\" ]; then echo \"v-cached-123\"; exit 0; fi\nexit 1\n"
	if err := os.WriteFile(cacheBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	got, err := podman.EnsureHostExecutorBinary(context.Background(), "amd64", "v-cached-123", nil)
	if err != nil {
		t.Fatalf("EnsureHostExecutorBinary: %v", err)
	}
	if got != cacheBin {
		t.Fatalf("EnsureHostExecutorBinary = %q, want %q", got, cacheBin)
	}
}
