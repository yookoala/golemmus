package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMCPListCommand(t *testing.T) {
	dir := t.TempDir()

	// Empty MCP config.
	emptyCfg := filepath.Join(dir, "empty.yaml")
	if err := os.WriteFile(emptyCfg, []byte("providers: {}\n"), 0600); err != nil {
		t.Fatalf("write empty config: %v", err)
	}
	var out bytes.Buffer
	cmd := newMCPCommand()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"list", "--config", emptyCfg})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("mcp list empty failed: %v", err)
	}
	if !strings.Contains(out.String(), "No MCP servers configured.") {
		t.Fatalf("unexpected empty output: %q", out.String())
	}

	// Populated MCP config.
	cfgPath := filepath.Join(dir, "mcp.yaml")
	yamlContent := `
providers: {}
mcp:
  servers:
    github:
      command: npx
      args: ["-y", "@modelcontextprotocol/server-github"]
    docs:
      url: https://docs.example.com/mcp
      always_load: true
      timeout: 45s
`
	if err := os.WriteFile(cfgPath, []byte(yamlContent), 0600); err != nil {
		t.Fatalf("write mcp config: %v", err)
	}
	out.Reset()
	cmd = newMCPCommand()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"list", "--config", cfgPath})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("mcp list populated failed: %v", err)
	}
	got := out.String()
	for _, want := range []string{"NAME", "docs", "http", "eager", "45s", "github", "stdio", "deferred", "30s"} {
		if !strings.Contains(got, want) {
			t.Fatalf("mcp list output missing %q:\n%s", want, got)
		}
	}
}
