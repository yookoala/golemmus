package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"

	sasha "github.com/sashabaranov/go-openai"
	"github.com/tmc/langchaingo/llms"
)

// CustomOpenAILLM implements llms.Model using sashabaranov/go-openai
//
// This is necessary because the default OpenAI implementation in langchaingo does not support passing on the underlying
// streaming types from OpenAI API (e.g. text, tool calls, reasoning). Better signaling of type leads to better formatting
// of streamed output.
type CustomOpenAILLM struct {
	client *sasha.Client
	model  string
}

// NewCustomOpenAILLM creates a new instance of CustomOpenAILLM with the provided API key, base URL, and model name.
func NewCustomOpenAILLM(apiKey, baseURL, model string) *CustomOpenAILLM {
	config := sasha.DefaultConfig(apiKey)
	if baseURL != "" {
		config.BaseURL = baseURL
	}
	return &CustomOpenAILLM{
		client: sasha.NewClientWithConfig(config),
		model:  model,
	}
}

// Call implements the llms.Model interface. It generates a response based on the provided prompt and options.
func (w *CustomOpenAILLM) Call(ctx context.Context, prompt string, options ...llms.CallOption) (string, error) {
	return llms.GenerateFromSinglePrompt(ctx, w, prompt, options...)
}

// convertRole converts llms.ChatMessageType to sasha.ChatMessageRole.
func convertRole(role llms.ChatMessageType) string {
	switch role {
	case llms.ChatMessageTypeSystem:
		return sasha.ChatMessageRoleSystem
	case llms.ChatMessageTypeAI:
		return sasha.ChatMessageRoleAssistant
	case llms.ChatMessageTypeHuman:
		return sasha.ChatMessageRoleUser
	case llms.ChatMessageTypeTool:
		return sasha.ChatMessageRoleTool
	default:
		return sasha.ChatMessageRoleUser
	}
}

// contextKeyType used to identify the type of content being used in this subpackage
// for context.Context.
type contextKeyType int

// StreamContextKey is the context key for passing the stream content type.
const (
	StreamContextKey contextKeyType = iota
	StreamToolCallKey
)

type StreamToolCallInfo struct {
	Index int
	ID    string
	Name  string
}

// StreamContentType represents the type of content currently streaming.
type StreamContentType int

const (
	// StreamContentTypeText indicates that the content being streamed is regular text.
	StreamContentTypeText StreamContentType = iota

	// StreamContentTypeToolCall indicates that the content being streamed is a tool call.
	StreamContentTypeToolCall

	// StreamContentTypeReasoning indicates that the content being streamed is reasoning content.
	StreamContentTypeReasoning
)

// GenerateContent implements the llms.Model interface. It generates a response based on the provided messages and options.
func (w *CustomOpenAILLM) GenerateContent(ctx context.Context, messages []llms.MessageContent, options ...llms.CallOption) (*llms.ContentResponse, error) {
	opts := &llms.CallOptions{}
	for _, opt := range options {
		opt(opts)
	}

	req := sasha.ChatCompletionRequest{
		Model:               w.model,
		Temperature:         float32(opts.Temperature),
		MaxCompletionTokens: opts.MaxTokens,
	}
	if req.Model == "" {
		req.Model = sasha.GPT4o
	}

	// Convert messages
	for _, m := range messages {
		sm := sasha.ChatCompletionMessage{
			Role: convertRole(m.Role),
		}
		for _, p := range m.Parts {
			switch part := p.(type) {
			case llms.TextContent:
				sm.Content += part.Text
			case llms.ToolCall:
				sm.ToolCalls = append(sm.ToolCalls, sasha.ToolCall{
					ID:   part.ID,
					Type: sasha.ToolType(part.Type),
					Function: sasha.FunctionCall{
						Name:      part.FunctionCall.Name,
						Arguments: part.FunctionCall.Arguments,
					},
				})
			case llms.ToolCallResponse:
				sm.ToolCallID = part.ToolCallID
				sm.Name = part.Name
				sm.Content += part.Content
			}
		}
		req.Messages = append(req.Messages, sm)
	}

	// Convert tools
	for _, t := range opts.Tools {
		if t.Function == nil {
			return nil, errors.New("tool definition is missing its function")
		}
		b, err := json.Marshal(t.Function.Parameters)
		if err != nil {
			return nil, fmt.Errorf("encode schema for tool %q: %w", t.Function.Name, err)
		}
		var params interface{}
		if err := json.Unmarshal(b, &params); err != nil {
			return nil, fmt.Errorf("decode schema for tool %q: %w", t.Function.Name, err)
		}

		req.Tools = append(req.Tools, sasha.Tool{
			Type: sasha.ToolType(t.Type),
			Function: &sasha.FunctionDefinition{
				Name:        t.Function.Name,
				Description: t.Function.Description,
				Parameters:  params,
			},
		})
	}

	if opts.StreamingFunc != nil {
		req.Stream = true
		stream, err := w.client.CreateChatCompletionStream(ctx, req)
		if err != nil {
			return nil, err
		}
		defer stream.Close()

		var textResponse string
		toolCalls := make(map[int]*sasha.ToolCall)
		var finishReason string
		var reasoningResponse string

		for {
			resp, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, err
			}

			if len(resp.Choices) == 0 {
				continue
			}

			choice := resp.Choices[0]
			if choice.FinishReason != "" {
				finishReason = string(choice.FinishReason)
			}
			delta := choice.Delta

			// Handle tool calls
			for _, tc := range delta.ToolCalls {
				idx := 0
				if tc.Index != nil {
					idx = *tc.Index
				}
				if idx < 0 {
					return nil, fmt.Errorf("invalid streamed tool-call index: %d", idx)
				}
				if toolCalls[idx] == nil {
					toolCalls[idx] = &sasha.ToolCall{Type: sasha.ToolTypeFunction}
				}

				if tc.ID != "" {
					toolCalls[idx].ID = tc.ID
				}
				if tc.Function.Name != "" {
					toolCalls[idx].Function.Name += tc.Function.Name
				}
				if tc.Type != "" {
					toolCalls[idx].Type = tc.Type
				}
				if tc.Function.Arguments != "" {
					toolCalls[idx].Function.Arguments += tc.Function.Arguments
					// Inject tool call type into the context before calling the streaming function
					ctxWithMeta := context.WithValue(ctx, StreamContextKey, StreamContentTypeToolCall)
					ctxWithMeta = context.WithValue(ctxWithMeta, StreamToolCallKey, StreamToolCallInfo{Index: idx, ID: toolCalls[idx].ID, Name: toolCalls[idx].Function.Name})
					if err := opts.StreamingFunc(ctxWithMeta, []byte(tc.Function.Arguments)); err != nil {
						return nil, err
					}
				}
			}

			// Handle reasoning content
			if delta.ReasoningContent != "" {
				reasoningResponse += delta.ReasoningContent
				// Inject reasoning type into the context
				ctxWithMeta := context.WithValue(ctx, StreamContextKey, StreamContentTypeReasoning)
				if err := opts.StreamingFunc(ctxWithMeta, []byte(delta.ReasoningContent)); err != nil {
					return nil, err
				}
			}

			// Handle regular text
			if delta.Content != "" {
				textResponse += delta.Content
				// Inject text type into the context before calling the streaming function
				ctxWithMeta := context.WithValue(ctx, StreamContextKey, StreamContentTypeText)
				if err := opts.StreamingFunc(ctxWithMeta, []byte(delta.Content)); err != nil {
					return nil, err
				}
			}
		}

		if finishReason == "" {
			return nil, errors.New("provider stream ended without a finish reason; response may be incomplete")
		}
		respChoice := &llms.ContentChoice{
			Content:          textResponse,
			StopReason:       finishReason,
			ReasoningContent: reasoningResponse,
		}
		indexes := make([]int, 0, len(toolCalls))
		for index := range toolCalls {
			indexes = append(indexes, index)
		}
		sort.Ints(indexes)
		for _, index := range indexes {
			tc := toolCalls[index]
			respChoice.ToolCalls = append(respChoice.ToolCalls, llms.ToolCall{
				ID:   tc.ID,
				Type: string(tc.Type),
				FunctionCall: &llms.FunctionCall{
					Name:      tc.Function.Name,
					Arguments: tc.Function.Arguments,
				},
			})
		}

		return &llms.ContentResponse{
			Choices: []*llms.ContentChoice{respChoice},
		}, nil
	}

	// Non-streaming fallback
	resp, err := w.client.CreateChatCompletion(ctx, req)
	if err != nil {
		return nil, err
	}

	if len(resp.Choices) == 0 {
		return nil, errors.New("no choices returned")
	}

	choice := resp.Choices[0]
	respChoice := &llms.ContentChoice{
		Content:          choice.Message.Content,
		StopReason:       string(choice.FinishReason),
		ReasoningContent: choice.Message.ReasoningContent,
	}
	for _, tc := range choice.Message.ToolCalls {
		respChoice.ToolCalls = append(respChoice.ToolCalls, llms.ToolCall{
			ID:   tc.ID,
			Type: string(tc.Type),
			FunctionCall: &llms.FunctionCall{
				Name:      tc.Function.Name,
				Arguments: tc.Function.Arguments,
			},
		})
	}

	return &llms.ContentResponse{
		Choices: []*llms.ContentChoice{respChoice},
	}, nil
}
