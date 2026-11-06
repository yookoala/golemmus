package agent

import (
	"strings"
	"testing"

	"github.com/tmc/langchaingo/llms"
)

func TestValidateOneShotResponse(t *testing.T) {
	tests := []struct {
		name     string
		response *llms.ContentResponse
		purpose  string
		want     string
		wantErr  string
	}{
		{
			name: "valid response is trimmed",
			response: &llms.ContentResponse{Choices: []*llms.ContentChoice{{
				Content: "  concise summary \n", StopReason: "stop",
			}}},
			want: "concise summary",
		},
		{name: "zero choices", response: &llms.ContentResponse{}, wantErr: "no compaction summary"},
		{name: "zero choices on title path", response: &llms.ContentResponse{}, purpose: "session title", wantErr: "no session title"},
		{
			name: "tool call response",
			response: &llms.ContentResponse{Choices: []*llms.ContentChoice{{
				StopReason: "stop", ToolCalls: []llms.ToolCall{{}},
			}}},
			wantErr: "tool calls",
		},
		{
			name: "non-stop finish reason",
			response: &llms.ContentResponse{Choices: []*llms.ContentChoice{{
				Content: "summary", StopReason: "length",
			}}},
			wantErr: "finish reason",
		},
		{
			name: "empty content",
			response: &llms.ContentResponse{Choices: []*llms.ContentChoice{{
				Content: " \n\t ", StopReason: "stop",
			}}},
			wantErr: "empty",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			purpose := test.purpose
			if purpose == "" {
				purpose = "compaction summary"
			}
			got, err := validateOneShotResponse(test.response, purpose)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("validateOneShotResponse() error = %v, want containing %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != test.want {
				t.Fatalf("validateOneShotResponse() = %q, want %q", got, test.want)
			}
		})
	}
}
