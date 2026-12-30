package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/tool"
)

// ToolAdapter adapts a single MCP server tool to golemmus's tool.Tool interface.
type ToolAdapter struct {
	manager        *Manager
	server         string
	rawName        string
	canonicalName  string
	description    string
	inputSchema    map[string]any
	timeout        time.Duration
	maxOutputBytes int
}

// CanonicalToolName builds the canonical golemmus tool name mcp__<server>__<tool>.
func CanonicalToolName(server, rawTool string) string {
	return "mcp__" + sanitizeToolSegment(server, "server") + "__" + sanitizeToolSegment(rawTool, "tool")
}

func sanitizeToolSegment(raw, fallback string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback
	}
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return fallback
	}
	return out
}

func buildAdapters(manager *Manager, server string, rawTools []*sdkmcp.Tool, timeout time.Duration, maxOutputBytes int) []*ToolAdapter {
	if len(rawTools) == 0 {
		return nil
	}
	if timeout <= 0 {
		timeout = config.DefaultMCPTimeout
	}
	if maxOutputBytes <= 0 {
		maxOutputBytes = config.DefaultMCPMaxOutputBytes
	}

	sorted := make([]*sdkmcp.Tool, 0, len(rawTools))
	for _, rt := range rawTools {
		if rt == nil || strings.TrimSpace(rt.Name) == "" {
			continue
		}
		sorted = append(sorted, rt)
	}
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Name < sorted[j].Name
	})

	used := make(map[string]int, len(sorted))
	adapters := make([]*ToolAdapter, 0, len(sorted))
	for _, rt := range sorted {
		base := CanonicalToolName(server, rt.Name)
		canonical := base
		if count, exists := used[base]; exists {
			count++
			used[base] = count
			canonical = fmt.Sprintf("%s_%d", base, count)
			for _, dup := used[canonical]; dup; _, dup = used[canonical] {
				count++
				canonical = fmt.Sprintf("%s_%d", base, count)
			}
			used[canonical] = 1
		} else {
			used[base] = 1
		}

		desc := strings.TrimSpace(rt.Description)
		if desc == "" {
			desc = fmt.Sprintf("MCP tool %s from server %s", rt.Name, server)
		}

		adapters = append(adapters, &ToolAdapter{
			manager:        manager,
			server:         server,
			rawName:        rt.Name,
			canonicalName:  canonical,
			description:    desc,
			inputSchema:    normalizeInputSchema(rt.InputSchema),
			timeout:        timeout,
			maxOutputBytes: maxOutputBytes,
		})
	}
	sort.Slice(adapters, func(i, j int) bool {
		return adapters[i].canonicalName < adapters[j].canonicalName
	})
	return adapters
}

func normalizeInputSchema(raw any) map[string]any {
	var schema map[string]any
	switch v := raw.(type) {
	case map[string]any:
		// Deep copy via JSON round-trip so callers cannot mutate shared state.
		if data, err := json.Marshal(v); err == nil {
			_ = json.Unmarshal(data, &schema)
		}
	case nil:
		schema = map[string]any{}
	default:
		if data, err := json.Marshal(v); err == nil {
			_ = json.Unmarshal(data, &schema)
		}
	}
	if schema == nil {
		schema = map[string]any{}
	}
	if t, ok := schema["type"].(string); !ok || strings.TrimSpace(t) == "" {
		schema["type"] = "object"
	}
	if _, ok := schema["properties"]; !ok && schema["type"] == "object" {
		schema["properties"] = map[string]any{}
	}
	return schema
}

// Info implements tool.Tool.
func (a *ToolAdapter) Info() llms.Tool {
	return llms.Tool{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        a.canonicalName,
			Description: a.description,
			Parameters:  a.inputSchema,
		},
	}
}

// Use implements tool.Tool.
func (a *ToolAdapter) Use(ctx context.Context, input string) (any, error) {
	if !tool.CanUseTool(ctx, a.canonicalName) {
		return nil, tool.ErrorResponse{
			Message: fmt.Sprintf("agent is not permitted to use tool %q", a.canonicalName),
		}
	}

	args := map[string]any{}
	if trimmed := strings.TrimSpace(input); trimmed != "" {
		if err := json.Unmarshal([]byte(trimmed), &args); err != nil {
			return nil, tool.ErrorResponse{
				Message: fmt.Sprintf("invalid JSON arguments for %s: %v", a.canonicalName, err),
			}
		}
	}

	callCtx := ctx
	var cancel context.CancelFunc
	if a.timeout > 0 {
		callCtx, cancel = context.WithTimeout(ctx, a.timeout)
		defer cancel()
	}

	res, err := a.manager.CallTool(callCtx, a.server, a.rawName, args)
	if err != nil {
		return nil, tool.ErrorResponse{
			Message: fmt.Sprintf("MCP tool %s/%s failed: %v", a.server, a.rawName, err),
		}
	}

	formatted := formatCallToolResult(res, a.maxOutputBytes)
	if res != nil && res.IsError {
		if formatted == "" {
			formatted = fmt.Sprintf("MCP tool %s/%s returned an error", a.server, a.rawName)
		}
		return nil, tool.ErrorResponse{Message: formatted}
	}
	return tool.SuccessResponse{Message: formatted}, nil
}

// Describe implements tool.Tool.
func (a *ToolAdapter) Describe(_ context.Context, input string) string {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" || trimmed == "{}" {
		return fmt.Sprintf("MCP %s: %s", a.server, a.rawName)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(trimmed), &args); err != nil || len(args) == 0 {
		return fmt.Sprintf("MCP %s: %s", a.server, a.rawName)
	}
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		val := fmt.Sprint(args[k])
		if len(val) > 40 {
			val = val[:37] + "..."
		}
		parts = append(parts, fmt.Sprintf("%s=%s", k, val))
		if len(parts) >= 3 {
			if len(keys) > 3 {
				parts = append(parts, "...")
			}
			break
		}
	}
	return fmt.Sprintf("MCP %s: %s (%s)", a.server, a.rawName, strings.Join(parts, ", "))
}

func formatCallToolResult(res *sdkmcp.CallToolResult, maxBytes int) string {
	if res == nil {
		return ""
	}
	var parts []string
	for _, c := range res.Content {
		switch item := c.(type) {
		case *sdkmcp.TextContent:
			if item != nil && item.Text != "" {
				parts = append(parts, item.Text)
			}
		case *sdkmcp.ImageContent:
			if item != nil {
				parts = append(parts, fmt.Sprintf("[image: %s, %d bytes]", item.MIMEType, len(item.Data)))
			}
		case *sdkmcp.AudioContent:
			if item != nil {
				parts = append(parts, fmt.Sprintf("[audio: %s, %d bytes]", item.MIMEType, len(item.Data)))
			}
		case *sdkmcp.ResourceLink:
			if item != nil {
				label := item.Name
				if label == "" {
					label = item.Title
				}
				if label != "" {
					parts = append(parts, fmt.Sprintf("[resource_link: %s (%s)]", label, item.URI))
				} else {
					parts = append(parts, fmt.Sprintf("[resource_link: %s]", item.URI))
				}
			}
		case *sdkmcp.EmbeddedResource:
			if item != nil && item.Resource != nil {
				if item.Resource.Text != "" {
					parts = append(parts, item.Resource.Text)
				} else {
					parts = append(parts, fmt.Sprintf("[embedded_resource: %s (%s, %d bytes)]", item.Resource.URI, item.Resource.MIMEType, len(item.Resource.Blob)))
				}
			}
		default:
			if data, err := json.Marshal(c); err == nil && len(data) > 0 {
				parts = append(parts, string(data))
			}
		}
	}
	if len(parts) == 0 && res.StructuredContent != nil {
		if data, err := json.Marshal(res.StructuredContent); err == nil {
			parts = append(parts, string(data))
		}
	}
	out := strings.Join(parts, "\n")
	if maxBytes > 0 && len(out) > maxBytes {
		notice := fmt.Sprintf("\n... [truncated: output exceeded %d bytes]", maxBytes)
		cut := maxBytes
		if cut > len(out) {
			cut = len(out)
		}
		for cut > 0 && !utf8.RuneStart(out[cut]) {
			cut--
		}
		out = out[:cut] + notice
	}
	return out
}
