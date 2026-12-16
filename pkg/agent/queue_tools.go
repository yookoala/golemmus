package agent

// The queue_status tool: the control-plane tool the branch-out (decision 012,
// pkg/hub/branchout.go) asks the LLM to call in order to report the outcome of
// a queued instruction (QueueStateMachine.tla ActionBranchOutDone /
// ActionBranchOutPendingUser). It is a control-plane tool, not a conversation
// tool: it is built on-demand for the one-shot branch-out call and NEVER
// registered in the agent's general tool registry, so ordinary turns never see
// it and its responses never enter history.
//
// Writes go through the hub runtime's queue via the QueueStatusWriter
// interface the hub's *Queue satisfies; the tool result text returned to the
// LLM is deliberately minimal.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/tool"
)

// QueueStatusResult is the outcome a queued instruction can report through the
// queue_status tool.
type QueueStatusResult string

const (
	// QueueStatusPendingUser parks the item in pending_user: the LLM ended its
	// turn needing an answer, a decision, or an approval.
	QueueStatusPendingUser QueueStatusResult = "pending_user"
	// QueueStatusDone marks the item done: the LLM explicitly reported
	// completion via a tool call.
	QueueStatusDone QueueStatusResult = "done"
)

// QueueStatusWriter writes a queue item's terminal branch-out state. The hub's
// *Queue satisfies it (MarkPendingUser / MarkDone).
type QueueStatusWriter interface {
	MarkPendingUser(itemID string) error
	MarkDone(itemID string) error
}

// QueueStatusToolSchema returns the queue_status function schema bound to one
// queue item. Branch-out passes it to the model as the only tool option of the
// minimal-context call.
func QueueStatusToolSchema(itemID string) llms.Tool {
	return llms.Tool{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        "queue_status",
			Description: "Report the outcome of the queued instruction being reviewed.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"item_id": map[string]any{
						"type":        "string",
						"description": "The queue item id being reported.",
					},
					"result": map[string]any{
						"type":        "string",
						"enum":        []string{string(QueueStatusPendingUser), string(QueueStatusDone)},
						"description": "pending_user if the instruction needs a user answer, decision, or approval; done if the instruction finished.",
					},
				},
				"required": []string{"item_id", "result"},
			},
		},
	}
}

// NewQueueStatusTool constructs the queue_status tool bound to one queue item
// and one writer. The tool is control-plane only: it is used by the branch-out
// call and never registered in a general tool registry.
func NewQueueStatusTool(itemID string, writer QueueStatusWriter) tool.Tool {
	return &queueStatusTool{itemID: itemID, writer: writer}
}

type queueStatusTool struct {
	itemID string
	writer QueueStatusWriter
}

func (t *queueStatusTool) Info() llms.Tool {
	return QueueStatusToolSchema(t.itemID)
}

func (t *queueStatusTool) Describe(_ context.Context, input string) string {
	var args struct {
		ItemID string `json:"item_id"`
		Result string `json:"result"`
	}
	_ = json.Unmarshal([]byte(input), &args)
	if args.Result != "" {
		return fmt.Sprintf("Report queued item %s as %s", args.ItemID, args.Result)
	}
	return fmt.Sprintf("Report outcome of queued item %s", t.itemID)
}

func (t *queueStatusTool) Use(ctx context.Context, input string) (any, error) {
	var args struct {
		ItemID string `json:"item_id"`
		Result string `json:"result"`
	}
	if err := decodeQueueStatusArgs(input, &args); err != nil {
		return "", err
	}
	if t.itemID != "" && args.ItemID != "" && args.ItemID != t.itemID {
		return "", fmt.Errorf("queue_status: item_id %q does not match the reviewed item %q", args.ItemID, t.itemID)
	}
	if args.Result != string(QueueStatusPendingUser) && args.Result != string(QueueStatusDone) {
		return "", fmt.Errorf("queue_status: result %q is invalid; expected %q or %q", args.Result, QueueStatusPendingUser, QueueStatusDone)
	}
	// An omitted item_id defaults to the reviewed item: the schema requires it,
	// but a model that omits it should still land on the only doing item.
	if args.ItemID == "" {
		args.ItemID = t.itemID
	}
	if t.writer == nil {
		return "", fmt.Errorf("queue_status: no queue writer attached")
	}
	switch QueueStatusResult(args.Result) {
	case QueueStatusPendingUser:
		if err := t.writer.MarkPendingUser(args.ItemID); err != nil {
			return "", fmt.Errorf("queue_status: %w", err)
		}
	case QueueStatusDone:
		if err := t.writer.MarkDone(args.ItemID); err != nil {
			return "", fmt.Errorf("queue_status: %w", err)
		}
	}
	// Minimal result: the LLM's job ends the moment this returns.
	return `{"status":"ok"}`, nil
}

func decodeQueueStatusArgs(input string, target any) error {
	if strings.TrimSpace(input) == "" {
		input = "{}"
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(input), &fields); err != nil {
		return fmt.Errorf("queue_status: invalid arguments: %w", err)
	}
	if fields == nil {
		return fmt.Errorf("queue_status: arguments must be a JSON object")
	}
	for key := range fields {
		if key != "item_id" && key != "result" {
			return fmt.Errorf("queue_status: unknown argument %q", key)
		}
	}
	if err := json.Unmarshal([]byte(input), target); err != nil {
		return fmt.Errorf("queue_status: invalid arguments: %w", err)
	}
	return nil
}
// QueueStatusTool is the tool.Tool the branch-out builds for one queue item
// (NewQueueStatusTool). Hub code holds it as this alias for readability.
type QueueStatusTool = tool.Tool
