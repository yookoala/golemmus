package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/yookoala/golemmus/pkg/wire"
)

func (h *Hub) handleMCPList() (any, string) {
	if h == nil || h.sup == nil || h.sup.mcpManager == nil {
		return wire.MCPListResult{Servers: []wire.MCPServerStatus{}}, ""
	}
	snap := h.sup.mcpManager.Snapshot()
	out := make([]wire.MCPServerStatus, 0, len(snap))
	for _, s := range snap {
		out = append(out, wire.MCPServerStatusFrom(s))
	}
	return wire.MCPListResult{Servers: out}, ""
}

func (h *Hub) handleMCPReconnect(request wire.Request) (any, string) {
	if h == nil || h.sup == nil || h.sup.mcpManager == nil {
		return nil, "no MCP servers configured"
	}
	var params wire.MCPReconnectParams
	if len(request.Params) > 0 {
		if err := json.Unmarshal(request.Params, &params); err != nil {
			return nil, fmt.Sprintf("decode mcp.reconnect params: %v", err)
		}
	}
	target := strings.TrimSpace(params.Server)
	if err := h.sup.mcpManager.Reconnect(context.Background(), target); err != nil {
		// Sync any partial updates before returning the error.
		h.sup.syncAllRuntimesMCPTools()
		return nil, err.Error()
	}
	h.sup.syncAllRuntimesMCPTools()
	snap := h.sup.mcpManager.Snapshot()
	out := make([]wire.MCPServerStatus, 0, len(snap))
	for _, s := range snap {
		out = append(out, wire.MCPServerStatusFrom(s))
	}
	return wire.MCPReconnectResult{Servers: out}, ""
}
