package agent

import (
	"context"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/yookoala/golemmus/pkg/mcp"
)

type mcpCommand struct{ a *Agent }

func newMCPCommand(a *Agent) *mcpCommand { return &mcpCommand{a: a} }

func (c *mcpCommand) Name() CommandName { return CommandMCP }

func (c *mcpCommand) Description() string { return "List or reconnect MCP servers" }

func (c *mcpCommand) Handle(request *Request) {
	if request == nil || request.Command == nil {
		c.a.emitCommandEvent(request, CommandStatusRejected, "invalid_request", "mcp command payload is missing")
		return
	}
	args := request.Command.Arguments
	if len(args) == 0 || strings.EqualFold(strings.TrimSpace(args[0]), "list") {
		if len(args) > 1 {
			c.a.emitCommandEvent(request, CommandStatusRejected, "invalid_arguments", "usage: /mcp [list | reconnect <server|all>]")
			return
		}
		c.handleList(request)
		return
	}
	if strings.EqualFold(strings.TrimSpace(args[0]), "reconnect") {
		if len(args) > 2 {
			c.a.emitCommandEvent(request, CommandStatusRejected, "invalid_arguments", "usage: /mcp reconnect <server|all>")
			return
		}
		target := "all"
		if len(args) == 2 && strings.TrimSpace(args[1]) != "" {
			target = strings.TrimSpace(args[1])
		}
		c.handleReconnect(request, target)
		return
	}
	c.a.emitCommandEvent(request, CommandStatusRejected, "invalid_arguments", "usage: /mcp [list | reconnect <server|all>]")
}

func (c *mcpCommand) handleList(request *Request) {
	mgr := c.a.MCPManager()
	if mgr == nil {
		c.a.emitCommandEvent(request, CommandStatusSucceeded, "", "No MCP servers configured.")
		return
	}
	snap := mgr.Snapshot()
	if len(snap) == 0 {
		c.a.emitCommandEvent(request, CommandStatusSucceeded, "", "No MCP servers configured.")
		return
	}
	c.a.emitCommandEvent(request, CommandStatusSucceeded, "", formatMCPStatusTable(snap))
}

func (c *mcpCommand) handleReconnect(request *Request, target string) {
	mgr := c.a.MCPManager()
	if mgr == nil {
		c.a.emitCommandEvent(request, CommandStatusFailed, "no_mcp_manager", "No MCP servers configured.")
		return
	}
	ctx := c.a.spec.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	err := mgr.Reconnect(ctx, target)
	c.a.SyncMCPTools()
	if err != nil {
		c.a.emitCommandEvent(request, CommandStatusFailed, "reconnect_failed", fmt.Sprintf("MCP reconnect (%s) failed: %v", target, err))
		return
	}
	msg := fmt.Sprintf("Reconnected MCP (%s).\n\n%s", target, formatMCPStatusTable(mgr.Snapshot()))
	c.a.emitCommandEvent(request, CommandStatusSucceeded, "", msg)
}

func formatMCPStatusTable(servers []mcp.ServerStatus) string {
	var b strings.Builder
	tw := tabwriter.NewWriter(&b, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "SERVER\tTRANSPORT\tSTATE\tTOOLS\tMODE\tERROR")
	for _, s := range servers {
		mode := "deferred"
		if s.AlwaysLoad {
			mode = "eager"
		}
		errMsg := s.LastError
		if errMsg == "" {
			errMsg = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\n", s.Name, s.Transport, s.State, s.ToolCount, mode, errMsg)
	}
	_ = tw.Flush()
	return strings.TrimRight(b.String(), "\n")
}
