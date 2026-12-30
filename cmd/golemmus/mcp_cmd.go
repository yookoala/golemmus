package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"github.com/yookoala/golemmus/pkg/config"
)

func newMCPCommand() *cobra.Command {
	mcpCmd := &cobra.Command{
		Use:   "mcp",
		Short: "Inspect configured MCP servers",
	}
	mcpCmd.AddCommand(newMCPListCommand())
	return mcpCmd
}

func newMCPListCommand() *cobra.Command {
	var configPath string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List configured MCP servers from config.yaml",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path := strings.TrimSpace(configPath)
			if path == "" {
				path = filepath.Join(os.ExpandEnv("$HOME"), ".config", "golemmus", "config.yaml")
			}
			cfg, err := config.Load(path)
			if err != nil {
				return fmt.Errorf("load config %q: %w", path, err)
			}
			return writeMCPServerConfigTable(cmd.OutOrStdout(), cfg.MCP)
		},
	}
	cmd.Flags().StringVarP(&configPath, "config", "c", "", "Path to the config.yaml file")
	return cmd
}

func writeMCPServerConfigTable(out io.Writer, mcpCfg config.MCPConfig) error {
	if len(mcpCfg.Servers) == 0 {
		_, err := fmt.Fprintln(out, "No MCP servers configured.")
		return err
	}
	names := make([]string, 0, len(mcpCfg.Servers))
	for name := range mcpCfg.Servers {
		names = append(names, name)
	}
	sort.Strings(names)

	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tTRANSPORT\tENABLED\tMODE\tTIMEOUT\tTARGET")
	for _, name := range names {
		srv := mcpCfg.Servers[name]
		mode := "deferred"
		if srv.AlwaysLoad {
			mode = "eager"
		}
		timeout, err := srv.EffectiveTimeout()
		timeoutStr := config.DefaultMCPTimeout.String()
		if err == nil {
			timeoutStr = timeout.String()
		}
		target := srv.Command
		if target != "" && len(srv.Args) > 0 {
			target = target + " " + strings.Join(srv.Args, " ")
		}
		if target == "" {
			target = srv.URL
		}
		fmt.Fprintf(tw, "%s\t%s\t%t\t%s\t%s\t%s\n",
			name, srv.EffectiveTransport(), srv.IsEnabled(), mode, timeoutStr, target)
	}
	return tw.Flush()
}
