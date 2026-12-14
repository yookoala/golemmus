package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/tmc/langchaingo/llms"
)

const (
	toolStallCheckTimeout  = 15 * time.Second
	toolStallMinNextCheck  = 30 * time.Second
	toolStallMaxTailBytes  = 4096
	toolStallMaxTailLines  = 50
)

// ToolStallAction is the typed decision returned by a ToolStallChecker.
type ToolStallAction string

const (
	ToolStallActionWait      ToolStallAction = "wait"
	ToolStallActionTerminate ToolStallAction = "terminate"
)

// Valid reports whether a is one of the recognized ToolStallAction values.
func (a ToolStallAction) Valid() bool {
	return a == ToolStallActionWait || a == ToolStallActionTerminate
}

// ToolStallCheckRequest provides bounded, stateless metadata about a running
// tool call that has produced no output for a prolonged period.
type ToolStallCheckRequest struct {
	ToolName        string
	Command         string
	Description     string
	Elapsed         time.Duration
	IdleSinceOutput time.Duration
	StdoutTail      string // bounded tail (~4KB / ~50 lines)
	StderrTail      string // bounded tail (~4KB / ~50 lines)
}

// ToolStallVerdict is the judge's decision for a quiet running tool call.
type ToolStallVerdict struct {
	Action    ToolStallAction `json:"action"`
	Reason    string          `json:"reason,omitempty"`
	NextCheck time.Duration   `json:"-"` // derived from next_check_seconds, clamped to [30s, MaxCheckInterval]
}

// ToolStallChecker classifies whether a quiet running tool command should keep
// waiting or be terminated as stalled.
type ToolStallChecker interface {
	Check(ctx context.Context, req ToolStallCheckRequest) (ToolStallVerdict, error)
}

type rawToolStallVerdict struct {
	Action           string `json:"action"`
	Reason           string `json:"reason"`
	NextCheckSeconds int    `json:"next_check_seconds"`
}

// parseToolStallVerdict parses the judge JSON response with fail-safe fallback
// to ToolStallActionWait on any parse error or unrecognized action.
func parseToolStallVerdict(raw string, maxCheckInterval time.Duration) ToolStallVerdict {
	if maxCheckInterval <= 0 {
		maxCheckInterval = 6 * time.Minute
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ToolStallVerdict{Action: ToolStallActionWait, Reason: "empty judge response"}
	}
	// Strip optional markdown code fences or surrounding prose by locating the
	// outermost JSON object.
	start := strings.IndexByte(trimmed, '{')
	end := strings.LastIndexByte(trimmed, '}')
	if start < 0 || end <= start {
		return ToolStallVerdict{Action: ToolStallActionWait, Reason: "non-JSON judge response"}
	}
	var parsed rawToolStallVerdict
	if err := json.Unmarshal([]byte(trimmed[start:end+1]), &parsed); err != nil {
		return ToolStallVerdict{Action: ToolStallActionWait, Reason: "invalid JSON judge response"}
	}
	action := ToolStallAction(strings.ToLower(strings.TrimSpace(parsed.Action)))
	if !action.Valid() {
		return ToolStallVerdict{Action: ToolStallActionWait, Reason: "unrecognized judge action"}
	}
	verdict := ToolStallVerdict{
		Action: action,
		Reason: strings.TrimSpace(parsed.Reason),
	}
	if parsed.NextCheckSeconds > 0 {
		next := time.Duration(parsed.NextCheckSeconds) * time.Second
		if next < toolStallMinNextCheck {
			next = toolStallMinNextCheck
		}
		if next > maxCheckInterval {
			next = maxCheckInterval
		}
		verdict.NextCheck = next
	}
	return verdict
}

// LLMToolStallChecker is a lightweight stateless micro-judge (~500 tokens, zero
// conversation history) that asks the active model whether a quiet command is
// legitimately working or genuinely stalled.
type LLMToolStallChecker struct {
	resolveLLM       func(ctx context.Context) (llms.Model, error)
	maxCheckInterval time.Duration
	timeout          time.Duration
}

// NewLLMToolStallChecker constructs a stateless LLM-backed ToolStallChecker.
func NewLLMToolStallChecker(resolveLLM func(ctx context.Context) (llms.Model, error), maxCheckInterval time.Duration) *LLMToolStallChecker {
	if maxCheckInterval <= 0 {
		maxCheckInterval = 6 * time.Minute
	}
	return &LLMToolStallChecker{
		resolveLLM:       resolveLLM,
		maxCheckInterval: maxCheckInterval,
		timeout:          toolStallCheckTimeout,
	}
}

func (c *LLMToolStallChecker) Check(ctx context.Context, req ToolStallCheckRequest) (ToolStallVerdict, error) {
	if c == nil || c.resolveLLM == nil {
		return ToolStallVerdict{Action: ToolStallActionWait}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := c.timeout
	if timeout <= 0 {
		timeout = toolStallCheckTimeout
	}
	checkCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	model, err := c.resolveLLM(checkCtx)
	if err != nil || model == nil {
		return ToolStallVerdict{Action: ToolStallActionWait}, err
	}

	systemPrompt := "You are a stateless command-stall classifier. Decide if a quiet shell command is legitimately still running (e.g. compiling, running tests, downloading, indexing) or genuinely stuck (e.g. waiting for interactive stdin prompt [y/N]/password, deadlocked, hung server). When unsure, ALWAYS choose \"wait\". Reply with ONLY a single JSON object: {\"action\":\"wait\"|\"terminate\",\"reason\":\"short explanation\",\"next_check_seconds\":180}."
	userPrompt := fmt.Sprintf(
		"Tool: %s\nCommand: %s\nDescription: %s\nElapsed: %s\nIdle since last output: %s\nStdout tail:\n%s\nStderr tail:\n%s",
		req.ToolName,
		truncateForJudge(req.Command, 512),
		truncateForJudge(req.Description, 256),
		req.Elapsed.Round(time.Second),
		req.IdleSinceOutput.Round(time.Second),
		boundTail(req.StdoutTail, toolStallMaxTailBytes, toolStallMaxTailLines),
		boundTail(req.StderrTail, toolStallMaxTailBytes, toolStallMaxTailLines),
	)

	resp, err := model.GenerateContent(checkCtx, []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, systemPrompt),
		llms.TextParts(llms.ChatMessageTypeHuman, userPrompt),
	}, llms.WithTemperature(0))
	if err != nil {
		return ToolStallVerdict{Action: ToolStallActionWait}, err
	}
	if resp == nil || len(resp.Choices) == 0 || resp.Choices[0] == nil {
		return ToolStallVerdict{Action: ToolStallActionWait}, nil
	}
	return parseToolStallVerdict(resp.Choices[0].Content, c.maxCheckInterval), nil
}

func truncateForJudge(s string, maxBytes int) string {
	s = strings.TrimSpace(s)
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	return s[:maxBytes] + "..."
}

func boundTail(s string, maxBytes, maxLines int) string {
	if s == "" {
		return "(empty)"
	}
	if maxBytes > 0 && len(s) > maxBytes {
		s = s[len(s)-maxBytes:]
	}
	if maxLines > 0 {
		lines := strings.Split(s, "\n")
		if len(lines) > maxLines {
			lines = lines[len(lines)-maxLines:]
		}
		s = strings.Join(lines, "\n")
	}
	return s
}
