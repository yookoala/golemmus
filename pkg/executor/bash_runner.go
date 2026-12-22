package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/tool"
)

// BashOutputStream identifies the standard stream a bash output chunk came from.
type BashOutputStream string

const (
	BashStreamStdout BashOutputStream = "stdout"
	BashStreamStderr BashOutputStream = "stderr"
)

// BashOutputChunk is a chronologically ordered chunk of output from a bash job.
type BashOutputChunk struct {
	Seq    int64            `json:"seq"`
	Stream BashOutputStream `json:"stream"`
	Data   string           `json:"data"`
}

// BashJobState describes the lifecycle state of a streaming bash job.
type BashJobState string

const (
	BashJobStateRunning    BashJobState = "running"
	BashJobStateSucceeded  BashJobState = "succeeded"
	BashJobStateFailed     BashJobState = "failed"
	BashJobStateTerminated BashJobState = "terminated"
	BashJobStateCanceled   BashJobState = "canceled"
)

// IsTerminal reports whether the bash job has finished running.
func (s BashJobState) IsTerminal() bool {
	switch s {
	case BashJobStateSucceeded, BashJobStateFailed, BashJobStateTerminated, BashJobStateCanceled:
		return true
	default:
		return false
	}
}

// BashStartRequest describes a streaming/background bash execution request.
type BashStartRequest struct {
	Command  string            `json:"command"`
	WorkDir  string            `json:"work_dir,omitempty"`
	Security *SecuritySnapshot `json:"security,omitempty"`
}

// BashJobSnapshot is a point-in-time snapshot of a bash job and its output chunks from a sequence offset.
type BashJobSnapshot struct {
	JobID      string            `json:"job_id"`
	Command    string            `json:"command"`
	State      BashJobState      `json:"state"`
	ExitCode   *int              `json:"exit_code,omitempty"`
	Error      string            `json:"error,omitempty"`
	StartedAt  time.Time         `json:"started_at"`
	FinishedAt *time.Time        `json:"finished_at,omitempty"`
	Truncated  bool              `json:"truncated,omitempty"`
	NextSeq    int64             `json:"next_seq"`
	Chunks     []BashOutputChunk `json:"chunks,omitempty"`
}

// BashRunner provides executor-neutral streaming and background bash execution.
type BashRunner interface {
	StartBash(ctx context.Context, req BashStartRequest) (string, error)
	ReadBash(ctx context.Context, jobID string, fromSeq int64, wait time.Duration) (BashJobSnapshot, error)
	TerminateBash(ctx context.Context, jobID string) error
}

const (
	defaultMaxBashBufferBytes = 2 * 1024 * 1024 // 2 MB
	bashTerminateGrace        = 1500 * time.Millisecond
)

type localBashJob struct {
	id         string
	command    string
	cmd        *exec.Cmd
	startedAt  time.Time
	done       chan struct{}
	mu         sync.Mutex
	state      BashJobState
	exitCode   *int
	errMsg     string
	finishedAt *time.Time
	truncated  bool
	totalBytes int
	nextSeq    int64
	chunks     []BashOutputChunk
	notify     chan struct{}
	terminated bool
}

func (j *localBashJob) broadcastLocked() {
	close(j.notify)
	j.notify = make(chan struct{})
}

func (j *localBashJob) appendChunk(stream BashOutputStream, data string, maxBytes int) {
	if data == "" {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if maxBytes > 0 && j.totalBytes >= maxBytes {
		j.truncated = true
		return
	}
	if maxBytes > 0 && j.totalBytes+len(data) > maxBytes {
		remaining := maxBytes - j.totalBytes
		if remaining > 0 {
			data = data[:remaining]
		} else {
			data = ""
		}
		j.truncated = true
	}
	if data == "" {
		return
	}
	j.totalBytes += len(data)
	j.chunks = append(j.chunks, BashOutputChunk{
		Seq:    j.nextSeq,
		Stream: stream,
		Data:   data,
	})
	j.nextSeq++
	j.broadcastLocked()
}

func (j *localBashJob) snapshotLocked(fromSeq int64) BashJobSnapshot {
	snap := BashJobSnapshot{
		JobID:     j.id,
		Command:   j.command,
		State:     j.state,
		Error:     j.errMsg,
		StartedAt: j.startedAt,
		Truncated: j.truncated,
		NextSeq:   j.nextSeq,
	}
	if j.exitCode != nil {
		code := *j.exitCode
		snap.ExitCode = &code
	}
	if j.finishedAt != nil {
		ft := *j.finishedAt
		snap.FinishedAt = &ft
	}
	if fromSeq < 0 {
		fromSeq = 0
	}
	if fromSeq < j.nextSeq && len(j.chunks) > 0 {
		// Find first chunk with Seq >= fromSeq.
		startIdx := 0
		if firstSeq := j.chunks[0].Seq; fromSeq > firstSeq {
			offset := int(fromSeq - firstSeq)
			if offset >= len(j.chunks) {
				startIdx = len(j.chunks)
			} else {
				startIdx = offset
			}
		}
		if startIdx < len(j.chunks) {
			snap.Chunks = make([]BashOutputChunk, len(j.chunks)-startIdx)
			copy(snap.Chunks, j.chunks[startIdx:])
		}
	}
	return snap
}

// LocalBashRunner runs streaming and background bash jobs in the local OS process environment.
type LocalBashRunner struct {
	defaultWorkDir string
	env            map[string]string
	maxBufferBytes int
	mu             sync.RWMutex
	jobs           map[string]*localBashJob
	closed         bool
}

// NewLocalBashRunner creates a LocalBashRunner rooted at defaultWorkDir.
func NewLocalBashRunner(defaultWorkDir string) *LocalBashRunner {
	return NewLocalBashRunnerWithEnv(defaultWorkDir, nil)
}

// NewLocalBashRunnerWithEnv creates a LocalBashRunner rooted at defaultWorkDir
// with extra environment variables merged into spawned bash subprocesses.
func NewLocalBashRunnerWithEnv(defaultWorkDir string, env map[string]string) *LocalBashRunner {
	if defaultWorkDir == "" {
		defaultWorkDir, _ = os.Getwd()
	}
	if abs, err := filepath.Abs(defaultWorkDir); err == nil {
		defaultWorkDir = abs
	}
	return &LocalBashRunner{
		defaultWorkDir: defaultWorkDir,
		env:            cloneEnvMap(env),
		maxBufferBytes: defaultMaxBashBufferBytes,
		jobs:           make(map[string]*localBashJob),
	}
}

// StartBash starts a bash command in its own process group and returns its job ID.
func (r *LocalBashRunner) StartBash(ctx context.Context, req BashStartRequest) (string, error) {
	if req.Command == "" {
		return "", errors.New("missing or invalid 'command' argument")
	}
	r.mu.RLock()
	closed := r.closed
	r.mu.RUnlock()
	if closed {
		return "", errors.New("bash runner is closed")
	}

	workDir := req.WorkDir
	var security *tool.SecurityContext
	if req.Security != nil {
		security = req.Security.securityContext()
	} else {
		security = tool.SecurityContextFrom(ctx)
	}
	if workDir == "" && security != nil {
		workDir = security.WorkDir
	}
	if workDir == "" {
		workDir = tool.WorkDirFrom(ctx)
	}
	if workDir == "" {
		workDir = r.defaultWorkDir
	}

	toolCtx := tool.WithWorkDir(ctx, workDir)
	if security != nil {
		for current := security; current != nil; current = current.Parent {
			current.WorkDir = workDir
		}
		toolCtx = tool.WithSecurityContext(toolCtx, security)
	}
	if err := tool.CheckCommandPermission(toolCtx, "bash", req.Command); err != nil {
		return "", err
	}

	cmd := exec.Command("bash", "-c", req.Command)
	cmd.Dir = workDir
	if len(r.env) > 0 {
		cmd.Env = tool.MergeEnv(os.Environ(), r.env)
	}
	setBashProcessGroup(cmd)

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return "", fmt.Errorf("create bash stdout pipe: %w", err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return "", fmt.Errorf("create bash stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("start bash command: %w", err)
	}

	jobID := "bash-" + uuid.NewString()[:8]
	job := &localBashJob{
		id:        jobID,
		command:   req.Command,
		cmd:       cmd,
		startedAt: time.Now().UTC(),
		done:      make(chan struct{}),
		state:     BashJobStateRunning,
		notify:    make(chan struct{}),
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		terminateBashProcessGroup(cmd, job.done, 200*time.Millisecond)
		_ = cmd.Wait()
		return "", errors.New("bash runner is closed")
	}
	r.jobs[jobID] = job
	r.mu.Unlock()

	maxBytes := r.maxBufferBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxBashBufferBytes
	}

	var readWG sync.WaitGroup
	readWG.Add(2)
	readStream := func(pipe io.ReadCloser, stream BashOutputStream) {
		defer readWG.Done()
		buf := make([]byte, 4096)
		for {
			n, readErr := pipe.Read(buf)
			if n > 0 {
				job.appendChunk(stream, string(buf[:n]), maxBytes)
			}
			if readErr != nil {
				return
			}
		}
	}
	go readStream(stdoutPipe, BashStreamStdout)
	go readStream(stderrPipe, BashStreamStderr)

	go func() {
		defer close(job.done)
		readWG.Wait()
		waitErr := cmd.Wait()
		finished := time.Now().UTC()

		job.mu.Lock()
		job.finishedAt = &finished
		if job.terminated {
			job.state = BashJobStateTerminated
			if waitErr != nil {
				var exitErr *exec.ExitError
				if errors.As(waitErr, &exitErr) {
					code := exitErr.ExitCode()
					job.exitCode = &code
				}
			}
			job.errMsg = "terminated"
		} else if waitErr == nil {
			code := 0
			job.exitCode = &code
			job.state = BashJobStateSucceeded
		} else {
			job.state = BashJobStateFailed
			var exitErr *exec.ExitError
			if errors.As(waitErr, &exitErr) {
				code := exitErr.ExitCode()
				job.exitCode = &code
			}
			job.errMsg = waitErr.Error()
		}
		job.broadcastLocked()
		job.mu.Unlock()
	}()

	return jobID, nil
}

// ReadBash reads a job snapshot starting at fromSeq, optionally long-polling up to wait.
func (r *LocalBashRunner) ReadBash(ctx context.Context, jobID string, fromSeq int64, wait time.Duration) (BashJobSnapshot, error) {
	r.mu.RLock()
	job := r.jobs[jobID]
	r.mu.RUnlock()
	if job == nil {
		return BashJobSnapshot{}, fmt.Errorf("bash job %q not found", jobID)
	}

	var timer *time.Timer
	var deadline <-chan time.Time
	if wait > 0 {
		timer = time.NewTimer(wait)
		defer timer.Stop()
		deadline = timer.C
	}

	for {
		job.mu.Lock()
		if job.nextSeq > fromSeq || job.state.IsTerminal() || wait <= 0 {
			snap := job.snapshotLocked(fromSeq)
			job.mu.Unlock()
			return snap, nil
		}
		notify := job.notify
		job.mu.Unlock()

		select {
		case <-notify:
			continue
		case <-deadline:
			job.mu.Lock()
			snap := job.snapshotLocked(fromSeq)
			job.mu.Unlock()
			return snap, nil
		case <-ctx.Done():
			return BashJobSnapshot{}, ctx.Err()
		}
	}
}

// TerminateBash terminates a running bash job's process group cleanly (SIGTERM then SIGKILL).
func (r *LocalBashRunner) TerminateBash(ctx context.Context, jobID string) error {
	r.mu.RLock()
	job := r.jobs[jobID]
	r.mu.RUnlock()
	if job == nil {
		return fmt.Errorf("bash job %q not found", jobID)
	}

	job.mu.Lock()
	if job.state.IsTerminal() {
		job.mu.Unlock()
		return nil
	}
	job.terminated = true
	cmd := job.cmd
	done := job.done
	job.mu.Unlock()

	terminateBashProcessGroup(cmd, done, bashTerminateGrace)
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close terminates all running jobs owned by this runner.
func (r *LocalBashRunner) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	jobs := make([]*localBashJob, 0, len(r.jobs))
	for _, j := range r.jobs {
		jobs = append(jobs, j)
	}
	r.mu.Unlock()

	var wg sync.WaitGroup
	for _, job := range jobs {
		job.mu.Lock()
		running := !job.state.IsTerminal()
		if running {
			job.terminated = true
		}
		cmd := job.cmd
		done := job.done
		job.mu.Unlock()
		if !running {
			continue
		}
		wg.Add(1)
		go func(cmd *exec.Cmd, done <-chan struct{}) {
			defer wg.Done()
			terminateBashProcessGroup(cmd, done, 500*time.Millisecond)
			<-done
		}(cmd, done)
	}
	wg.Wait()
	return nil
}

// SecuritySnapshotFromContext converts the tool.SecurityContext in ctx into a SecuritySnapshot.
func SecuritySnapshotFromContext(ctx context.Context) *SecuritySnapshot {
	return securitySnapshot(tool.SecurityContextFrom(ctx))
}
