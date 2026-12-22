package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/yookoala/golemmus/pkg/executor"
	"github.com/yookoala/golemmus/pkg/tool"
)

type toolCallIDContextKey struct{}
type toolOutcomeMetaContextKey struct{}

// WithToolCallID attaches the active tool call ID to ctx.
func WithToolCallID(ctx context.Context, callID string) context.Context {
	if callID == "" {
		return ctx
	}
	return context.WithValue(ctx, toolCallIDContextKey{}, callID)
}

// ToolCallIDFrom returns the active tool call ID from ctx, if present.
func ToolCallIDFrom(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(toolCallIDContextKey{}).(string)
	return v
}

type toolOutcomeMeta struct {
	mu           sync.Mutex
	BashJobID    string
	BashState    string
	BashExitCode *int
	OutputChunks []BashEventChunk
}

func (m *toolOutcomeMeta) setBash(jobID, state string, exitCode *int, chunks []BashEventChunk) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.BashJobID = jobID
	m.BashState = state
	if exitCode != nil {
		code := *exitCode
		m.BashExitCode = &code
	}
	if len(chunks) > 0 {
		m.OutputChunks = make([]BashEventChunk, len(chunks))
		copy(m.OutputChunks, chunks)
	}
}

func (m *toolOutcomeMeta) applyTo(ev *ToolCallEvent) {
	if m == nil || ev == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	ev.BashJobID = m.BashJobID
	ev.BashState = m.BashState
	if m.BashExitCode != nil {
		code := *m.BashExitCode
		ev.BashExitCode = &code
	}
	if len(m.OutputChunks) > 0 {
		ev.OutputChunks = make([]BashEventChunk, len(m.OutputChunks))
		copy(ev.OutputChunks, m.OutputChunks)
	}
}

// WithToolOutcomeMeta attaches a metadata collector to ctx so tools can attach
// structured transcript metadata without modifying the LLM response JSON.
func WithToolOutcomeMeta(ctx context.Context, meta *toolOutcomeMeta) context.Context {
	if meta == nil {
		return ctx
	}
	return context.WithValue(ctx, toolOutcomeMetaContextKey{}, meta)
}

func toolOutcomeMetaFrom(ctx context.Context) *toolOutcomeMeta {
	if ctx == nil {
		return nil
	}
	meta, _ := ctx.Value(toolOutcomeMetaContextKey{}).(*toolOutcomeMeta)
	return meta
}

// BashEventChunk is a single streamed chunk of bash output.
type BashEventChunk struct {
	Seq    int64  `json:"seq"`
	Stream string `json:"stream"`
	Data   string `json:"data"`
}

// BashEvent is emitted on EventKindBash for bash job lifecycle and streaming output updates.
type BashEvent struct {
	JobID       string           `json:"job_id"`
	CallID      string           `json:"call_id,omitempty"`
	Command     string           `json:"command,omitempty"`
	Description string           `json:"description,omitempty"`
	Background  bool             `json:"background,omitempty"`
	State       string           `json:"state"`
	ExitCode    *int             `json:"exit_code,omitempty"`
	Error       string           `json:"error,omitempty"`
	StartedAt   time.Time        `json:"started_at"`
	FinishedAt  *time.Time       `json:"finished_at,omitempty"`
	Truncated   bool             `json:"truncated,omitempty"`
	Reset       bool             `json:"reset,omitempty"`
	Chunks      []BashEventChunk `json:"chunks,omitempty"`
}

// BashJobSnapshot is a complete point-in-time snapshot of a managed bash job.
type BashJobSnapshot struct {
	JobID       string           `json:"job_id"`
	CallID      string           `json:"call_id,omitempty"`
	Command     string           `json:"command"`
	Description string           `json:"description,omitempty"`
	Background  bool             `json:"background"`
	State       string           `json:"state"`
	ExitCode    *int             `json:"exit_code,omitempty"`
	Error       string           `json:"error,omitempty"`
	StartedAt   time.Time        `json:"started_at"`
	FinishedAt  *time.Time       `json:"finished_at,omitempty"`
	Truncated   bool             `json:"truncated,omitempty"`
	Chunks      []BashEventChunk `json:"chunks,omitempty"`
}

type bashBackgroundResponse struct {
	Status     string `json:"status"`
	JobID      string `json:"job_id"`
	State      string `json:"state"`
	Background bool   `json:"background"`
	Message    string `json:"message"`
}

type managedBashJob struct {
	id          string
	callID      string
	command     string
	description string
	runner      executor.BashRunner
	startedAt   time.Time
	done        chan struct{}
	detachOnce  sync.Once
	detachCh    chan struct{}

	mu           sync.Mutex
	background   bool
	canceled     bool
	state        string
	exitCode     *int
	errMsg       string
	finishedAt   *time.Time
	lastOutputAt time.Time
	truncated    bool
	chunks       []BashEventChunk
}

func (j *managedBashJob) lastOutput() time.Time {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.lastOutputAt.IsZero() {
		return j.startedAt
	}
	return j.lastOutputAt
}

func (j *managedBashJob) snapshot(includeChunks bool) BashJobSnapshot {
	j.mu.Lock()
	defer j.mu.Unlock()
	snap := BashJobSnapshot{
		JobID:       j.id,
		CallID:      j.callID,
		Command:     j.command,
		Description: j.description,
		Background:  j.background,
		State:       j.state,
		Error:       j.errMsg,
		StartedAt:   j.startedAt,
		Truncated:   j.truncated,
	}
	if j.exitCode != nil {
		code := *j.exitCode
		snap.ExitCode = &code
	}
	if j.finishedAt != nil {
		ft := *j.finishedAt
		snap.FinishedAt = &ft
	}
	if includeChunks && len(j.chunks) > 0 {
		snap.Chunks = make([]BashEventChunk, len(j.chunks))
		copy(snap.Chunks, j.chunks)
	}
	return snap
}

func (j *managedBashJob) splitStreams() (stdout, stderr string, chunks []BashEventChunk) {
	j.mu.Lock()
	defer j.mu.Unlock()
	var outBuf, errBuf strings.Builder
	chunks = make([]BashEventChunk, len(j.chunks))
	copy(chunks, j.chunks)
	for _, c := range j.chunks {
		if c.Stream == string(executor.BashStreamStderr) {
			errBuf.WriteString(c.Data)
		} else {
			outBuf.WriteString(c.Data)
		}
	}
	return outBuf.String(), errBuf.String(), chunks
}

// BashJobManager owns live and completed bash jobs for an Agent.
type BashJobManager struct {
	agent *Agent

	ctx    context.Context
	cancel context.CancelFunc

	mu            sync.RWMutex
	jobs          map[string]*managedBashJob
	byCallID      map[string]string
	order         []string
	localFallback *executor.LocalBashRunner
	closed        bool
}

func newBashJobManager(a *Agent) *BashJobManager {
	ctx, cancel := context.WithCancel(context.Background())
	return &BashJobManager{
		agent:    a,
		ctx:      ctx,
		cancel:   cancel,
		jobs:     make(map[string]*managedBashJob),
		byCallID: make(map[string]string),
	}
}

func (m *BashJobManager) resolveRunner() (executor.BashRunner, tool.ToolExecutor) {
	if m.agent != nil {
		if m.agent.tools != nil {
			if exec := m.agent.tools.Executor(); exec != nil {
				if runner, ok := exec.(executor.BashRunner); ok {
					return runner, nil
				}
				if raw, ok := exec.(executor.Executor); ok {
					if runner, ok := unwrapExecutor(raw).(executor.BashRunner); ok {
						return runner, nil
					}
				}
				return nil, exec
			}
		}
		if exec := m.agent.spec.ActiveExecutor(); exec != nil {
			if runner, ok := unwrapExecutor(exec).(executor.BashRunner); ok {
				return runner, nil
			}
			return nil, exec
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.localFallback == nil {
		workDir := ""
		var localEnv map[string]string
		if m.agent != nil {
			workDir = m.agent.spec.WorkDir()
			localEnv = m.agent.localExecutorEnv()
		}
		m.localFallback = executor.NewLocalBashRunnerWithEnv(workDir, localEnv)
	}
	return m.localFallback, nil
}

// Start launches a bash command in foreground or background mode.
func (m *BashJobManager) Start(ctx context.Context, callID, command, description string, background bool, rawInput string) (any, error) {
	if command == "" {
		return "", tool.ErrorResponse{Message: "missing or invalid 'command' argument"}
	}
	runner, fallbackExec := m.resolveRunner()
	if runner == nil && fallbackExec != nil {
		if background {
			return "", tool.ErrorResponse{Message: "active executor does not support background bash execution"}
		}
		res, err := fallbackExec.ExecuteWorkspaceTool(ctx, "bash", rawInput)
		if err != nil {
			return "", err
		}
		if res.Status == "error" {
			return "", tool.ErrorResponse{Message: res.Message, Stdout: res.Stdout, Stderr: res.Stderr}
		}
		return tool.SuccessResponse{Message: res.Message, Stdout: res.Stdout, Stderr: res.Stderr}, nil
	}

	workDir := tool.WorkDirFrom(ctx)
	if workDir == "" && m.agent != nil {
		workDir = m.agent.spec.WorkDir()
	}
	req := executor.BashStartRequest{
		Command:  command,
		WorkDir:  workDir,
		Security: executor.SecuritySnapshotFromContext(ctx),
	}
	jobID, err := runner.StartBash(ctx, req)
	if err != nil {
		return "", tool.ErrorResponse{Message: err.Error()}
	}

	now := time.Now().UTC()
	job := &managedBashJob{
		id:           jobID,
		callID:       callID,
		command:      command,
		description:  tool.SummarizeBashDescription(description),
		runner:       runner,
		startedAt:    now,
		lastOutputAt: now,
		done:         make(chan struct{}),
		detachCh:     make(chan struct{}),
		background:   background,
		state:        string(executor.BashJobStateRunning),
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		termCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = runner.TerminateBash(termCtx, jobID)
		cancel()
		return "", tool.ErrorResponse{Message: "bash manager is closed"}
	}
	m.jobs[jobID] = job
	if callID != "" {
		m.byCallID[callID] = jobID
	}
	m.order = append(m.order, jobID)
	m.mu.Unlock()

	m.emitBashEvent(&BashEvent{
		JobID:       job.id,
		CallID:      job.callID,
		Command:     job.command,
		Description: job.description,
		Background:  background,
		State:       string(executor.BashJobStateRunning),
		StartedAt:   job.startedAt,
		Reset:       true,
	})

	go m.watchJob(job, runner)

	meta := toolOutcomeMetaFrom(ctx)
	if background {
		meta.setBash(job.id, string(executor.BashJobStateRunning), nil, nil)
		msg := fmt.Sprintf("Started background bash command %s; you will be notified automatically when it completes. Use bash_inspect to check output or bash_terminate to stop it.", job.id)
		return bashBackgroundResponse{
			Status:     "success",
			JobID:      job.id,
			State:      string(executor.BashJobStateRunning),
			Background: true,
			Message:    msg,
		}, nil
	}

	finishDone := func() (any, error) {
		stdout, stderr, chunks := job.splitStreams()
		snap := job.snapshot(false)
		meta.setBash(job.id, snap.State, snap.ExitCode, chunks)
		if snap.State == string(executor.BashJobStateSucceeded) {
			return tool.SuccessResponse{Stdout: stdout, Stderr: stderr}, nil
		}
		errMsg := snap.Error
		if errMsg == "" {
			errMsg = fmt.Sprintf("bash command %s", snap.State)
		}
		return "", tool.ErrorResponse{Message: errMsg, Stdout: stdout, Stderr: stderr}
	}

	checker, initialCheckAfter, maxCheckInterval := m.toolStallConfig()
	nextDelay := initialCheckAfter
	var checkTimer *time.Timer
	var checkTimerCh <-chan time.Time
	if checker != nil && initialCheckAfter > 0 {
		checkTimer = time.NewTimer(nextDelay)
		checkTimerCh = checkTimer.C
		defer checkTimer.Stop()
	}

	type checkOutcome struct {
		verdict ToolStallVerdict
		err     error
	}
	var checkCancel context.CancelFunc
	var checkResultCh chan checkOutcome
	cancelInFlight := func() {
		if checkCancel != nil {
			checkCancel()
			checkCancel = nil
		}
		checkResultCh = nil
	}
	defer cancelInFlight()

	for {
		select {
		case <-job.done:
			cancelInFlight()
			return finishDone()

		case <-job.detachCh:
			cancelInFlight()
			job.mu.Lock()
			job.background = true
			state := job.state
			job.mu.Unlock()
			m.emitBashEvent(&BashEvent{
				JobID:       job.id,
				CallID:      job.callID,
				Command:     job.command,
				Description: job.description,
				Background:  true,
				State:       state,
				StartedAt:   job.startedAt,
			})
			meta.setBash(job.id, state, nil, nil)
			return bashBackgroundResponse{
				Status:     "success",
				JobID:      job.id,
				State:      state,
				Background: true,
				Message:    fmt.Sprintf("Bash command %s moved to background; you will be notified automatically when it completes. Use bash_inspect to check output or bash_terminate to stop it.", job.id),
			}, nil

		case <-ctx.Done():
			cancelInFlight()
			job.mu.Lock()
			job.canceled = true
			job.mu.Unlock()
			termCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = runner.TerminateBash(termCtx, job.id)
			cancel()
			select {
			case <-job.done:
			case <-time.After(2 * time.Second):
			}
			_, _, chunks := job.splitStreams()
			snap := job.snapshot(false)
			state := snap.State
			if state == "" || state == string(executor.BashJobStateRunning) || state == string(executor.BashJobStateTerminated) {
				state = string(executor.BashJobStateCanceled)
			}
			meta.setBash(job.id, state, snap.ExitCode, chunks)
			return "", fmt.Errorf("bash command canceled: %w", context.Canceled)

		case <-checkTimerCh:
			if m.agent != nil && m.agent.IsPausedOrPausing() {
				checkTimerCh = nil
				continue
			}
			idle := time.Since(job.lastOutput())
			if idle < nextDelay {
				remaining := nextDelay - idle
				if remaining < 10*time.Millisecond {
					remaining = 10 * time.Millisecond
				}
				checkTimer.Reset(remaining)
				continue
			}
			stdout, stderr, _ := job.splitStreams()
			checkReq := ToolStallCheckRequest{
				ToolName:        "bash",
				Command:         job.command,
				Description:     job.description,
				Elapsed:         time.Since(job.startedAt),
				IdleSinceOutput: idle,
				StdoutTail:      boundTail(stdout, toolStallMaxTailBytes, toolStallMaxTailLines),
				StderrTail:      boundTail(stderr, toolStallMaxTailBytes, toolStallMaxTailLines),
			}
			checkCtx, cancel := context.WithCancel(ctx)
			checkCancel = cancel
			resCh := make(chan checkOutcome, 1)
			checkResultCh = resCh
			checkTimerCh = nil
			go func() {
				verdict, checkErr := checker.Check(checkCtx, checkReq)
				resCh <- checkOutcome{verdict: verdict, err: checkErr}
			}()

		case outcome := <-checkResultCh:
			cancelInFlight()
			// If the job already finished while the judge was running, discard
			// the verdict and return the real completion outcome.
			select {
			case <-job.done:
				return finishDone()
			default:
			}
			verdict := outcome.verdict
			if outcome.err != nil || !verdict.Action.Valid() {
				verdict = ToolStallVerdict{Action: ToolStallActionWait}
			}
			if verdict.Action == ToolStallActionTerminate {
				termCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				_ = runner.TerminateBash(termCtx, job.id)
				cancel()
				select {
				case <-job.done:
				case <-time.After(2 * time.Second):
				}
				stdout, stderr, chunks := job.splitStreams()
				snap := job.snapshot(false)
				meta.setBash(job.id, string(executor.BashJobStateTerminated), snap.ExitCode, chunks)
				reason := strings.TrimSpace(verdict.Reason)
				if reason == "" {
					reason = "command appeared stalled with no output"
				}
				return "", tool.ErrorResponse{
					Message: "bash command terminated as stalled: " + reason,
					Stdout:  stdout,
					Stderr:  stderr,
				}
			}
			// Wait verdict: schedule next check with exponential backoff.
			if verdict.NextCheck > 0 {
				nextDelay = verdict.NextCheck
			} else {
				nextDelay = nextDelay * 2
			}
			if maxCheckInterval > 0 && nextDelay > maxCheckInterval {
				nextDelay = maxCheckInterval
			}
			if nextDelay < 10*time.Millisecond {
				nextDelay = 10 * time.Millisecond
			}
			if m.agent != nil && m.agent.events != nil {
				detail := "bash still running"
				if reason := strings.TrimSpace(verdict.Reason); reason != "" {
					detail = reason
				}
				m.agent.events.Emit(&Event{
					Type:   EventTypeOperation,
					Phase:  TurnPhaseExecutingTool,
					Detail: detail,
				})
			}
			checkTimer.Reset(nextDelay)
			checkTimerCh = checkTimer.C
		}
	}
}

func (m *BashJobManager) toolStallConfig() (ToolStallChecker, time.Duration, time.Duration) {
	if m == nil || m.agent == nil {
		return nil, 0, 0
	}
	policy := stallPolicyFor(m.agent.stallPolicies, StallClassTool)
	if policy.Action != StallActionCheckTool || policy.CheckAfter <= 0 {
		return nil, 0, 0
	}
	maxInterval := policy.MaxCheckInterval
	if maxInterval < policy.CheckAfter {
		maxInterval = policy.CheckAfter
	}
	return m.agent.toolStallChecker, policy.CheckAfter, maxInterval
}

func (m *BashJobManager) watchJob(job *managedBashJob, runner executor.BashRunner) {
	defer close(job.done)

	var (
		nextSeq       int64
		pendingChunks []BashEventChunk
		lastEmit      time.Time
	)
	const coalesceWindow = 50 * time.Millisecond

	for {
		snap, err := runner.ReadBash(m.ctx, job.id, nextSeq, 100*time.Millisecond)
		if err != nil {
			if m.ctx.Err() != nil {
				return
			}
			now := time.Now().UTC()
			job.mu.Lock()
			job.state = string(executor.BashJobStateFailed)
			job.errMsg = err.Error()
			job.finishedAt = &now
			bg := job.background
			job.mu.Unlock()
			m.emitBashEvent(&BashEvent{
				JobID:       job.id,
				CallID:      job.callID,
				Command:     job.command,
				Description: job.description,
				Background:  bg,
				State:       string(executor.BashJobStateFailed),
				Error:       err.Error(),
				StartedAt:   job.startedAt,
				FinishedAt:  &now,
				Chunks:      pendingChunks,
			})
			if bg {
				m.notifyCompletion(job)
			}
			return
		}

		if len(snap.Chunks) > 0 {
			converted := make([]BashEventChunk, len(snap.Chunks))
			for i, c := range snap.Chunks {
				converted[i] = BashEventChunk{
					Seq:    c.Seq,
					Stream: string(c.Stream),
					Data:   c.Data,
				}
			}
			job.mu.Lock()
			job.chunks = append(job.chunks, converted...)
			job.lastOutputAt = time.Now().UTC()
			job.truncated = snap.Truncated
			job.mu.Unlock()
			pendingChunks = append(pendingChunks, converted...)
			nextSeq = snap.NextSeq
		}

		if snap.State.IsTerminal() {
			job.mu.Lock()
			finalState := string(snap.State)
			if job.canceled && snap.State == executor.BashJobStateTerminated {
				finalState = string(executor.BashJobStateCanceled)
			}
			job.state = finalState
			if snap.ExitCode != nil {
				code := *snap.ExitCode
				job.exitCode = &code
			}
			job.errMsg = snap.Error
			if snap.FinishedAt != nil {
				ft := *snap.FinishedAt
				job.finishedAt = &ft
			} else {
				now := time.Now().UTC()
				job.finishedAt = &now
			}
			job.truncated = snap.Truncated
			bg := job.background
			exitCode := job.exitCode
			finishedAt := job.finishedAt
			job.mu.Unlock()

			m.emitBashEvent(&BashEvent{
				JobID:       job.id,
				CallID:      job.callID,
				Command:     job.command,
				Description: job.description,
				Background:  bg,
				State:       finalState,
				ExitCode:    exitCode,
				Error:       snap.Error,
				StartedAt:   job.startedAt,
				FinishedAt:  finishedAt,
				Truncated:   snap.Truncated,
				Chunks:      pendingChunks,
			})
			if bg {
				m.notifyCompletion(job)
			}
			return
		}

		if len(pendingChunks) > 0 && (lastEmit.IsZero() || time.Since(lastEmit) >= coalesceWindow || len(snap.Chunks) == 0) {
			job.mu.Lock()
			bg := job.background
			truncated := job.truncated
			job.mu.Unlock()
			m.emitBashEvent(&BashEvent{
				JobID:       job.id,
				CallID:      job.callID,
				Command:     job.command,
				Description: job.description,
				Background:  bg,
				State:       string(executor.BashJobStateRunning),
				StartedAt:   job.startedAt,
				Truncated:   truncated,
				Chunks:      pendingChunks,
			})
			pendingChunks = nil
			lastEmit = time.Now()
		}
	}
}

func (m *BashJobManager) emitBashEvent(ev *BashEvent) {
	if m.agent == nil || m.agent.events == nil || ev == nil {
		return
	}
	m.agent.events.EmitStandalone(&Event{
		Kind: EventKindBash,
		Type: EventTypeOperation,
		Bash: ev,
	})
}

func (m *BashJobManager) notifyCompletion(job *managedBashJob) {
	if m == nil || m.agent == nil {
		return
	}
	m.mu.RLock()
	closed := m.closed
	m.mu.RUnlock()
	if closed || (m.agent.gate != nil && m.agent.gate.IsShuttingDown()) {
		return
	}
	snap := job.snapshot(true)
	label := snap.Description
	if label == "" {
		label = snap.JobID
	}
	exitInfo := ""
	if snap.ExitCode != nil {
		exitInfo = fmt.Sprintf(" (exit %d)", *snap.ExitCode)
	}
	tail := tailMixedOutput(snap.Chunks, 5, 400)
	notice := fmt.Sprintf("[Background bash job %s (%s) %s%s]", snap.JobID, label, snap.State, exitInfo)
	if tail != "" {
		notice += "\nOutput tail:\n" + tail
	}
	target := m.agent
	go func() {
		_ = target.Send(&Request{Kind: RequestKindBashEvent, Content: notice})
	}()
}

// HasActiveBashJobs reports whether any managed bash job is currently running.
func (m *BashJobManager) HasActiveBashJobs() bool {
	if m == nil {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, job := range m.jobs {
		if job == nil {
			continue
		}
		job.mu.Lock()
		running := job.state == string(executor.BashJobStateRunning)
		job.mu.Unlock()
		if running {
			return true
		}
	}
	return false
}

// RunningBackgroundCount returns the number of detached background bash jobs
// currently running.
func (m *BashJobManager) RunningBackgroundCount() int {
	if m == nil {
		return 0
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	count := 0
	for _, job := range m.jobs {
		if job == nil {
			continue
		}
		job.mu.Lock()
		runningBG := job.background && job.state == string(executor.BashJobStateRunning)
		job.mu.Unlock()
		if runningBG {
			count++
		}
	}
	return count
}

// BackgroundForeground detaches any active foreground bash job so it continues
// running in the background while its tool call returns immediately.
func (m *BashJobManager) BackgroundForeground() bool {
	m.mu.RLock()
	jobs := make([]*managedBashJob, 0, len(m.order))
	for _, id := range m.order {
		if j := m.jobs[id]; j != nil {
			jobs = append(jobs, j)
		}
	}
	m.mu.RUnlock()

	detached := false
	for _, job := range jobs {
		job.mu.Lock()
		isFgRunning := !job.background && job.state == string(executor.BashJobStateRunning)
		job.mu.Unlock()
		if isFgRunning {
			job.detachOnce.Do(func() {
				close(job.detachCh)
				detached = true
			})
		}
	}
	return detached
}

// List returns snapshots of all managed bash jobs in creation order.
func (m *BashJobManager) List() []BashJobSnapshot {
	m.mu.RLock()
	jobs := make([]*managedBashJob, 0, len(m.order))
	for _, id := range m.order {
		if j := m.jobs[id]; j != nil {
			jobs = append(jobs, j)
		}
	}
	m.mu.RUnlock()

	result := make([]BashJobSnapshot, 0, len(jobs))
	for _, job := range jobs {
		result = append(result, job.snapshot(true))
	}
	return result
}

func (m *BashJobManager) findJob(idOrCallID string) *managedBashJob {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if job, ok := m.jobs[idOrCallID]; ok {
		return job
	}
	if jobID, ok := m.byCallID[idOrCallID]; ok {
		return m.jobs[jobID]
	}
	return nil
}

// Inspect returns a full snapshot for a bash job identified by JobID or CallID.
func (m *BashJobManager) Inspect(idOrCallID string) (BashJobSnapshot, bool) {
	job := m.findJob(idOrCallID)
	if job == nil {
		return BashJobSnapshot{}, false
	}
	return job.snapshot(true), true
}

// Terminate stops a running bash job identified by JobID or CallID.
func (m *BashJobManager) Terminate(ctx context.Context, idOrCallID string) error {
	job := m.findJob(idOrCallID)
	if job == nil {
		return fmt.Errorf("bash job %q not found", idOrCallID)
	}
	return job.runner.TerminateBash(ctx, job.id)
}

// Close stops all watchers and terminates any still-running bash jobs.
func (m *BashJobManager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	jobs := make([]*managedBashJob, 0, len(m.jobs))
	for _, j := range m.jobs {
		jobs = append(jobs, j)
	}
	fallback := m.localFallback
	m.mu.Unlock()

	m.cancel()
	termCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, job := range jobs {
		job.mu.Lock()
		running := job.state == string(executor.BashJobStateRunning)
		job.mu.Unlock()
		if running && job.runner != nil {
			_ = job.runner.TerminateBash(termCtx, job.id)
		}
	}
	if fallback != nil {
		_ = fallback.Close()
	}
	return nil
}

func tailMixedOutput(chunks []BashEventChunk, maxLines, maxChars int) string {
	var b strings.Builder
	for _, c := range chunks {
		b.WriteString(c.Data)
	}
	text := strings.TrimSpace(b.String())
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	if maxLines > 0 && len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	out := strings.Join(lines, "\n")
	if maxChars > 0 && len(out) > maxChars {
		out = out[len(out)-maxChars:]
	}
	return out
}

func filterAndTailChunks(chunks []BashEventChunk, stream string, tailLines int) string {
	var b strings.Builder
	for _, c := range chunks {
		switch stream {
		case "stdout":
			if c.Stream != "stdout" {
				continue
			}
		case "stderr":
			if c.Stream != "stderr" {
				continue
			}
		}
		b.WriteString(c.Data)
	}
	text := b.String()
	if tailLines <= 0 || text == "" {
		return text
	}
	lines := strings.Split(text, "\n")
	if len(lines) > tailLines {
		lines = lines[len(lines)-tailLines:]
	}
	return strings.Join(lines, "\n")
}

// Ensure bashBackgroundResponse marshals cleanly.
var _ json.Marshaler = (*tool.SuccessResponse)(nil)
