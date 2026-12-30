package config

import (
	"fmt"
	"math"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/yookoala/golemmus/pkg/provider"
	"gopkg.in/yaml.v3"
)

type Config struct {
	Listen          string                             `yaml:"listen,omitempty"`
	APIKey          string                             `yaml:"api_key,omitempty"`
	ProxyURL        string                             `yaml:"proxy_url,omitempty"`
	DefaultProvider string                             `yaml:"default_provider"`
	Providers       map[string]provider.ProviderConfig `yaml:"providers"`
	Database        DatabaseConfig                     `yaml:"database"`
	Session         SessionConfig                      `yaml:"session"`
	TUI             TUIConfig                          `yaml:"tui,omitempty"`
	Hub             HubConfig                          `yaml:"hub,omitempty"`
	Catalog         CatalogConfig                      `yaml:"catalog,omitempty"`
	Tools           ToolsConfig                        `yaml:"tools,omitempty"`
	MCP             MCPConfig                          `yaml:"mcp,omitempty"`
}

// HubConfig carries the hub daemon's persistent settings. Token overrides the
// generated token file; WorkDir sets the hub's default session directory.
const (
	// HubModeSemiPersistent keeps the local hub alive while any session is
	// running after clients disconnect, and exits cleanly once all sessions are
	// idle. This is the default when hub.mode is unset.
	HubModeSemiPersistent = "semi-persistent"
	// HubModePersistent keeps the local hub running indefinitely across TUI
	// exits (no idle auto-exit) until explicitly stopped.
	HubModePersistent = "persistent"
	// HubModeEphemeral runs a private hub per TUI process and terminates it
	// immediately when the client exits.
	HubModeEphemeral = "ephemeral"
	// DefaultLightSandboxImage is the default container image used by the hub's
	// built-in Light Sandbox devcontainer profile.
	DefaultLightSandboxImage = "ghcr.io/golemmus/devcontainer:latest"
)

var remotePresetNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ValidateRemotePresetName validates a hub.remotes preset name. Names must be
// 1..64 characters starting with an alphanumeric character and containing only
// alphanumerics, '.', '_', or '-' so they never collide with CLI flags,
// relative paths, socket paths, host:port addresses, or ssh:// URIs.
func ValidateRemotePresetName(name string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("remote preset name must not be empty")
	}
	if !remotePresetNamePattern.MatchString(name) {
		return fmt.Errorf("invalid remote preset name %q: must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$", name)
	}
	return nil
}

type HubRemoteConfig struct {
	Host    string `yaml:"host"`
	User    string `yaml:"user,omitempty"`
	Port    int    `yaml:"port,omitempty"`
	KeyFile string `yaml:"key_file,omitempty"`
}

type ICEServerConfig struct {
	URLs       []string `yaml:"urls"`
	Username   string   `yaml:"username,omitempty"`
	Credential string   `yaml:"credential,omitempty"`
}

type HubWebConfig struct {
	Listen       string   `yaml:"listen,omitempty"`
	WebURL       string   `yaml:"web_url,omitempty"`
	AllowOrigins []string `yaml:"allow_origins,omitempty"`
	StaticDir    string   `yaml:"static_dir,omitempty"`
}

type HubWebRTCConfig struct {
	Enabled    bool              `yaml:"enabled,omitempty"`
	HubID      string            `yaml:"hub_id,omitempty"`
	SignalURL  string            `yaml:"signal_url,omitempty"`
	ICEServers []ICEServerConfig `yaml:"ice_servers,omitempty"`
}

type HubGlobalExecutorConfig struct {
	Env map[string]string `yaml:"env,omitempty"`
}

type HubLocalExecutorConfig struct {
	Env map[string]string `yaml:"env,omitempty"`
}

type HubLightSandboxConfig struct {
	DefaultImage string            `yaml:"default_image,omitempty"`
	Env          map[string]string `yaml:"env,omitempty"`
}

type HubExecutorConfig struct {
	AllowLocal   bool                    `yaml:"allow_local,omitempty"`
	Global       HubGlobalExecutorConfig `yaml:"_global,omitempty"`
	Local        HubLocalExecutorConfig  `yaml:"local,omitempty"`
	LightSandbox HubLightSandboxConfig   `yaml:"light_sandbox,omitempty"`
}

type HubConfig struct {
	Token    string                     `yaml:"token,omitempty"`
	WorkDir  string                     `yaml:"work_dir,omitempty"`
	Mode     string                     `yaml:"mode,omitempty"`
	Remotes  map[string]HubRemoteConfig `yaml:"remotes,omitempty"`
	Web      HubWebConfig               `yaml:"web,omitempty"`
	WebRTC   HubWebRTCConfig            `yaml:"webrtc,omitempty"`
	Executor HubExecutorConfig          `yaml:"executor,omitempty"`
}

func (cfg Config) AllowLocalExecutor() bool {
	return cfg.Hub.Executor.AllowLocal
}

func (cfg Config) DefaultLightSandboxImage() string {
	if img := strings.TrimSpace(cfg.Hub.Executor.LightSandbox.DefaultImage); img != "" {
		return img
	}
	return DefaultLightSandboxImage
}

// ValidateExecutorEnv validates environment variable key/value pairs configured
// under hub.executor.*.env so they cannot corrupt --env-file formatting or OS
// execve environment blocks.
func ValidateExecutorEnv(env map[string]string) error {
	for k, v := range env {
		if k == "" {
			return fmt.Errorf("environment variable key must not be empty")
		}
		if strings.ContainsAny(k, "=\n\r\x00") {
			return fmt.Errorf("invalid environment variable key %q: must not contain '=', newline, carriage return, or NUL", k)
		}
		if strings.ContainsAny(v, "\n\r\x00") {
			return fmt.Errorf("invalid environment variable value for %q: must not contain newline, carriage return, or NUL", k)
		}
	}
	return nil
}

func (cfg Config) validateExecutorEnv() error {
	if err := ValidateExecutorEnv(cfg.Hub.Executor.Global.Env); err != nil {
		return fmt.Errorf("hub.executor._global.env: %w", err)
	}
	if err := ValidateExecutorEnv(cfg.Hub.Executor.Local.Env); err != nil {
		return fmt.Errorf("hub.executor.local.env: %w", err)
	}
	if err := ValidateExecutorEnv(cfg.Hub.Executor.LightSandbox.Env); err != nil {
		return fmt.Errorf("hub.executor.light_sandbox.env: %w", err)
	}
	return nil
}

// ExecutorEnv returns the merged default environment variables for an executor
// kind ("local" or "light_sandbox"), overlaying kind-specific entries on top of
// hub.executor._global.env. Returns nil if no entries apply.
func (cfg Config) ExecutorEnv(kind string) map[string]string {
	var specific map[string]string
	switch kind {
	case "local":
		specific = cfg.Hub.Executor.Local.Env
	case "light_sandbox":
		specific = cfg.Hub.Executor.LightSandbox.Env
	}
	total := len(cfg.Hub.Executor.Global.Env) + len(specific)
	if total == 0 {
		return nil
	}
	merged := make(map[string]string, total)
	for k, v := range cfg.Hub.Executor.Global.Env {
		merged[k] = v
	}
	for k, v := range specific {
		merged[k] = v
	}
	return merged
}

func (cfg Config) HubMode() (string, error) {
	switch strings.TrimSpace(cfg.Hub.Mode) {
	case "", HubModeSemiPersistent:
		return HubModeSemiPersistent, nil
	case HubModePersistent:
		return HubModePersistent, nil
	case HubModeEphemeral:
		return HubModeEphemeral, nil
	default:
		return "", fmt.Errorf("invalid hub.mode %q: must be %q, %q, or %q", cfg.Hub.Mode, HubModeSemiPersistent, HubModePersistent, HubModeEphemeral)
	}
}

type TUIConfig struct {
	EnterKeyMode string `yaml:"enter_key_mode,omitempty"`
}

func (cfg Config) EnterKeyMode() (string, error) {
	switch cfg.TUI.EnterKeyMode {
	case "", "submit":
		return "submit", nil
	case "newline":
		return "newline", nil
	default:
		return "", fmt.Errorf("tui.enter_key_mode must be either submit or newline")
	}
}

const (
	// DefaultCatalogURL is the default models.dev canonical catalog endpoint.
	DefaultCatalogURL = "https://models.dev/models.json"
	// DefaultCatalogRefresh is the default TTL before revalidating the cached catalog.
	DefaultCatalogRefresh = 24 * time.Hour
)

// MatchRule maps served model IDs (optionally constrained by provider key
// and/or provider type) to a canonical models.dev reference and/or tags.
type MatchRule struct {
	Provider string            `yaml:"provider,omitempty"` // exact provider map key; "" = any
	Type     string            `yaml:"type,omitempty"`     // exact provider type; "" = any
	Model    string            `yaml:"model"`              // glob on served ID (required)
	Ref      string            `yaml:"ref,omitempty"`      // canonical ID; "" = tag-only rule
	Tags     map[string]string `yaml:"tags,omitempty"`
}

// CatalogConfig configures the optional models.dev catalog enrichment.
type CatalogConfig struct {
	Enabled *bool  `yaml:"enabled,omitempty"`
	URL     string `yaml:"url,omitempty"`
	Refresh string `yaml:"refresh,omitempty"`
	AutoTag *bool  `yaml:"auto_tag,omitempty"`
	// Matches is an ordered list of global model match rules.
	// Cumulative match semantics apply: every matching rule contributes its
	// tags in list order (later rules override earlier ones per key), and the
	// canonical ref is the last non-empty Ref among all matches (empty ref
	// everywhere means a tag-only rule).
	// Convention: place broad/base rules early and specific overrides later.
	Matches []MatchRule `yaml:"matches,omitempty"`
}

// CatalogPolicy is the validated, defaulted catalog configuration.
type CatalogPolicy struct {
	Enabled bool
	URL     string
	Refresh time.Duration
	AutoTag bool
	Matches []MatchRule
}

// CatalogPolicy validates and resolves the catalog section with defaults.
func (cfg Config) CatalogPolicy() (CatalogPolicy, error) {
	policy := CatalogPolicy{
		Enabled: true,
		URL:     DefaultCatalogURL,
		Refresh: DefaultCatalogRefresh,
		AutoTag: true,
	}
	if cfg.Catalog.Enabled != nil {
		policy.Enabled = *cfg.Catalog.Enabled
	}
	if u := strings.TrimSpace(cfg.Catalog.URL); u != "" {
		policy.URL = u
	}
	if rawRefresh := strings.TrimSpace(cfg.Catalog.Refresh); rawRefresh != "" {
		d, err := time.ParseDuration(rawRefresh)
		if err != nil {
			return CatalogPolicy{}, fmt.Errorf("catalog.refresh must be a duration: %w", err)
		}
		if d <= 0 {
			return CatalogPolicy{}, fmt.Errorf("catalog.refresh must be positive")
		}
		policy.Refresh = d
	}
	if cfg.Catalog.AutoTag != nil {
		policy.AutoTag = *cfg.Catalog.AutoTag
	}
	if len(cfg.Catalog.Matches) > 0 {
		matches := make([]MatchRule, 0, len(cfg.Catalog.Matches))
		for i, rule := range cfg.Catalog.Matches {
			model := strings.TrimSpace(rule.Model)
			if model == "" {
				return CatalogPolicy{}, fmt.Errorf("catalog.matches[%d].model must not be empty", i)
			}
			var tags map[string]string
			if len(rule.Tags) > 0 {
				tags = make(map[string]string, len(rule.Tags))
				for k, v := range rule.Tags {
					if strings.TrimSpace(k) == "" {
						return CatalogPolicy{}, fmt.Errorf("catalog.matches[%d].tags key must not be empty", i)
					}
					if strings.TrimSpace(v) == "" {
						return CatalogPolicy{}, fmt.Errorf("catalog.matches[%d].tags[%q] value must not be empty", i, k)
					}
					tags[k] = v
				}
			}
			matches = append(matches, MatchRule{
				Provider: strings.TrimSpace(rule.Provider),
				Type:     strings.TrimSpace(rule.Type),
				Model:    model,
				Ref:      strings.TrimSpace(rule.Ref),
				Tags:     tags,
			})
		}
		policy.Matches = matches
	}
	return policy, nil
}

const (
	LazyLoadModeOff    = "off"
	LazyLoadModeAuto   = "auto"
	LazyLoadModeAlways = "always"

	ToolSearchModeBoth  = "both"
	ToolSearchModeBM25  = "bm25"
	ToolSearchModeRegex = "regex"

	DefaultLazyLoadAutoThresholdPercent = 10
	DefaultLazyLoadAutoMinTools         = 15
	DefaultLazyLoadMaxResults           = 5
	MaxLazyLoadMaxResults               = 20
)

// ToolsConfig configures tool loading and discovery behavior.
type ToolsConfig struct {
	LazyLoad LazyLoadConfig `yaml:"lazy_load,omitempty"`
}

// LazyLoadConfig configures on-demand deferred tool loading and tool_search.
type LazyLoadConfig struct {
	Mode                 string   `yaml:"mode,omitempty"`
	AutoThresholdPercent *int     `yaml:"auto_threshold_percent,omitempty"`
	AutoMinTools         *int     `yaml:"auto_min_tools,omitempty"`
	SearchMode           string   `yaml:"search_mode,omitempty"`
	DefaultAlgorithm     string   `yaml:"default_algorithm,omitempty"`
	MaxResults           *int     `yaml:"max_results,omitempty"`
	AlwaysLoad           []string `yaml:"always_load,omitempty"`
	Defer                []string `yaml:"defer,omitempty"`
}

// LazyLoadPolicy is the validated, defaulted lazy tool loading policy.
type LazyLoadPolicy struct {
	Mode                 string
	AutoThresholdPercent int
	AutoMinTools         int
	SearchMode           string
	DefaultAlgorithm     string
	MaxResults           int
	AlwaysLoad           []string
	Defer                []string
}

// DefaultLazyLoadPolicy returns the default lazy tool loading policy.
func DefaultLazyLoadPolicy() LazyLoadPolicy {
	return LazyLoadPolicy{
		Mode:                 LazyLoadModeAuto,
		AutoThresholdPercent: DefaultLazyLoadAutoThresholdPercent,
		AutoMinTools:         DefaultLazyLoadAutoMinTools,
		SearchMode:           ToolSearchModeBoth,
		DefaultAlgorithm:     ToolSearchModeBM25,
		MaxResults:           DefaultLazyLoadMaxResults,
	}
}

// LazyLoadPolicy validates and resolves the tools.lazy_load section with defaults.
func (cfg Config) LazyLoadPolicy() (LazyLoadPolicy, error) {
	policy := DefaultLazyLoadPolicy()
	ll := cfg.Tools.LazyLoad

	switch mode := strings.ToLower(strings.TrimSpace(ll.Mode)); mode {
	case "", LazyLoadModeAuto:
		policy.Mode = LazyLoadModeAuto
	case LazyLoadModeOff:
		policy.Mode = LazyLoadModeOff
	case LazyLoadModeAlways:
		policy.Mode = LazyLoadModeAlways
	default:
		return LazyLoadPolicy{}, fmt.Errorf("tools.lazy_load.mode %q must be %q, %q, or %q", ll.Mode, LazyLoadModeOff, LazyLoadModeAuto, LazyLoadModeAlways)
	}

	if ll.AutoThresholdPercent != nil {
		if *ll.AutoThresholdPercent < 1 || *ll.AutoThresholdPercent > 100 {
			return LazyLoadPolicy{}, fmt.Errorf("tools.lazy_load.auto_threshold_percent must be between 1 and 100")
		}
		policy.AutoThresholdPercent = *ll.AutoThresholdPercent
	}

	if ll.AutoMinTools != nil {
		if *ll.AutoMinTools < 1 {
			return LazyLoadPolicy{}, fmt.Errorf("tools.lazy_load.auto_min_tools must be at least 1")
		}
		policy.AutoMinTools = *ll.AutoMinTools
	}

	switch searchMode := strings.ToLower(strings.TrimSpace(ll.SearchMode)); searchMode {
	case "", ToolSearchModeBoth:
		policy.SearchMode = ToolSearchModeBoth
	case ToolSearchModeBM25:
		policy.SearchMode = ToolSearchModeBM25
	case ToolSearchModeRegex:
		policy.SearchMode = ToolSearchModeRegex
	default:
		return LazyLoadPolicy{}, fmt.Errorf("tools.lazy_load.search_mode %q must be %q, %q, or %q", ll.SearchMode, ToolSearchModeBoth, ToolSearchModeBM25, ToolSearchModeRegex)
	}

	switch alg := strings.ToLower(strings.TrimSpace(ll.DefaultAlgorithm)); alg {
	case "":
		if policy.SearchMode == ToolSearchModeRegex {
			policy.DefaultAlgorithm = ToolSearchModeRegex
		} else {
			policy.DefaultAlgorithm = ToolSearchModeBM25
		}
	case ToolSearchModeBM25, ToolSearchModeRegex:
		if policy.SearchMode != ToolSearchModeBoth && alg != policy.SearchMode {
			return LazyLoadPolicy{}, fmt.Errorf("tools.lazy_load.default_algorithm %q conflicts with search_mode %q", ll.DefaultAlgorithm, policy.SearchMode)
		}
		policy.DefaultAlgorithm = alg
	default:
		return LazyLoadPolicy{}, fmt.Errorf("tools.lazy_load.default_algorithm %q must be %q or %q", ll.DefaultAlgorithm, ToolSearchModeBM25, ToolSearchModeRegex)
	}

	if ll.MaxResults != nil {
		if *ll.MaxResults < 1 || *ll.MaxResults > MaxLazyLoadMaxResults {
			return LazyLoadPolicy{}, fmt.Errorf("tools.lazy_load.max_results must be between 1 and %d", MaxLazyLoadMaxResults)
		}
		policy.MaxResults = *ll.MaxResults
	}

	if len(ll.AlwaysLoad) > 0 {
		patterns := make([]string, 0, len(ll.AlwaysLoad))
		for i, raw := range ll.AlwaysLoad {
			p := strings.TrimSpace(raw)
			if p == "" {
				return LazyLoadPolicy{}, fmt.Errorf("tools.lazy_load.always_load[%d] must not be empty", i)
			}
			patterns = append(patterns, p)
		}
		policy.AlwaysLoad = patterns
	}

	if len(ll.Defer) > 0 {
		patterns := make([]string, 0, len(ll.Defer))
		for i, raw := range ll.Defer {
			p := strings.TrimSpace(raw)
			if p == "" {
				return LazyLoadPolicy{}, fmt.Errorf("tools.lazy_load.defer[%d] must not be empty", i)
			}
			patterns = append(patterns, p)
		}
		policy.Defer = patterns
	}

	return policy, nil
}

const (
	MCPTransportStdio = "stdio"
	MCPTransportHTTP  = "http"
	MCPTransportSSE   = "sse"

	DefaultMCPTimeout        = 30 * time.Second
	DefaultMCPMaxOutputBytes = 65536
)

var mcpServerNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

// ValidateMCPServerName validates an mcp.servers.<name> key.
func ValidateMCPServerName(name string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("MCP server name must not be empty")
	}
	if !mcpServerNamePattern.MatchString(name) {
		return fmt.Errorf("invalid MCP server name %q: must match ^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$", name)
	}
	return nil
}

// MCPConfig configures external Model Context Protocol (MCP) servers.
type MCPConfig struct {
	Servers map[string]MCPServerConfig `yaml:"servers,omitempty"`
}

// MCPServerConfig configures a single external MCP server.
type MCPServerConfig struct {
	Transport      string            `yaml:"transport,omitempty"`
	Command        string            `yaml:"command,omitempty"`
	Args           []string          `yaml:"args,omitempty"`
	Env            map[string]string `yaml:"env,omitempty"`
	Cwd            string            `yaml:"cwd,omitempty"`
	URL            string            `yaml:"url,omitempty"`
	Headers        map[string]string `yaml:"headers,omitempty"`
	Enabled        *bool             `yaml:"enabled,omitempty"`
	AlwaysLoad     bool              `yaml:"always_load,omitempty"`
	Timeout        string            `yaml:"timeout,omitempty"`
	MaxOutputBytes *int              `yaml:"max_output_bytes,omitempty"`
}

// IsEnabled reports whether the server is enabled (defaults to true when omitted).
func (s MCPServerConfig) IsEnabled() bool {
	if s.Enabled == nil {
		return true
	}
	return *s.Enabled
}

// EffectiveTransport returns the normalized transport ("stdio", "http", or "sse"),
// auto-inferring from command vs url when transport is omitted.
func (s MCPServerConfig) EffectiveTransport() string {
	if t := strings.ToLower(strings.TrimSpace(s.Transport)); t != "" {
		return t
	}
	if strings.TrimSpace(s.Command) != "" {
		return MCPTransportStdio
	}
	if strings.TrimSpace(s.URL) != "" {
		return MCPTransportHTTP
	}
	return ""
}

// EffectiveTimeout parses and returns the per-call timeout (default 30s).
func (s MCPServerConfig) EffectiveTimeout() (time.Duration, error) {
	raw := strings.TrimSpace(s.Timeout)
	if raw == "" {
		return DefaultMCPTimeout, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("timeout must be a duration: %w", err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("timeout must be positive")
	}
	return d, nil
}

// EffectiveMaxOutputBytes returns the configured output byte cap (default 65536).
func (s MCPServerConfig) EffectiveMaxOutputBytes() int {
	if s.MaxOutputBytes == nil {
		return DefaultMCPMaxOutputBytes
	}
	return *s.MaxOutputBytes
}

// ValidateMCP validates all configured MCP servers in cfg.MCP.
func (cfg Config) ValidateMCP() error {
	for name, srv := range cfg.MCP.Servers {
		if err := ValidateMCPServerName(name); err != nil {
			return fmt.Errorf("mcp.servers: %w", err)
		}
		if _, err := srv.EffectiveTimeout(); err != nil {
			return fmt.Errorf("mcp.servers.%s: %w", name, err)
		}
		if srv.MaxOutputBytes != nil && *srv.MaxOutputBytes <= 0 {
			return fmt.Errorf("mcp.servers.%s.max_output_bytes must be positive", name)
		}
		if err := ValidateExecutorEnv(srv.Env); err != nil {
			return fmt.Errorf("mcp.servers.%s.env: %w", name, err)
		}
		for k, v := range srv.Headers {
			if strings.TrimSpace(k) == "" {
				return fmt.Errorf("mcp.servers.%s.headers: header name must not be empty", name)
			}
			if strings.ContainsAny(k, "\r\n\x00") || strings.ContainsAny(v, "\r\n\x00") {
				return fmt.Errorf("mcp.servers.%s.headers[%q]: must not contain newline, carriage return, or NUL", name, k)
			}
		}

		transport := strings.ToLower(strings.TrimSpace(srv.Transport))
		if transport != "" && transport != MCPTransportStdio && transport != MCPTransportHTTP && transport != MCPTransportSSE {
			return fmt.Errorf("mcp.servers.%s.transport %q must be %q, %q, or %q", name, srv.Transport, MCPTransportStdio, MCPTransportHTTP, MCPTransportSSE)
		}

		hasCmd := strings.TrimSpace(srv.Command) != ""
		hasURL := strings.TrimSpace(srv.URL) != ""

		if srv.IsEnabled() {
			if hasCmd && hasURL {
				return fmt.Errorf("mcp.servers.%s: cannot set both command and url", name)
			}
			if !hasCmd && !hasURL {
				return fmt.Errorf("mcp.servers.%s: must set either command (stdio) or url (http/sse)", name)
			}
		}

		switch transport {
		case MCPTransportStdio:
			if hasURL {
				return fmt.Errorf("mcp.servers.%s: transport %q cannot be combined with url", name, transport)
			}
			if srv.IsEnabled() && !hasCmd {
				return fmt.Errorf("mcp.servers.%s: transport %q requires command", name, transport)
			}
		case MCPTransportHTTP, MCPTransportSSE:
			if hasCmd {
				return fmt.Errorf("mcp.servers.%s: transport %q cannot be combined with command", name, transport)
			}
			if srv.IsEnabled() && !hasURL {
				return fmt.Errorf("mcp.servers.%s: transport %q requires url", name, transport)
			}
		}

		if hasURL {
			u, err := url.Parse(strings.TrimSpace(srv.URL))
			if err != nil {
				return fmt.Errorf("mcp.servers.%s.url: %w", name, err)
			}
			scheme := strings.ToLower(u.Scheme)
			if (scheme != "http" && scheme != "https") || u.Host == "" {
				return fmt.Errorf("mcp.servers.%s.url %q must be an http:// or https:// URL with a host", name, srv.URL)
			}
		}
	}
	return nil
}

type DatabaseConfig struct {
	BackupInterval string `yaml:"backup_interval"`
	BackupKeep     *int   `yaml:"backup_keep"`
}

type SessionConfig struct {
	Retention          string           `yaml:"retention"`
	MaxToolGenerations int              `yaml:"max_tool_generations,omitempty"`
	Compaction         CompactionConfig `yaml:"compaction"`
	Rules              []SessionRule    `yaml:"rules"`
}

type BackupPolicy struct {
	Interval time.Duration
	Keep     int
}

type SessionPolicy struct {
	Retention          time.Duration
	MaxToolGenerations int
	Compaction         CompactionPolicy
}

type CompactionConfig struct {
	Auto         *bool                `yaml:"auto"`
	Threshold    *CompactionThreshold `yaml:"threshold"`
	RefreshTurns int                  `yaml:"refresh_turns"`
}

func (c *CompactionConfig) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.MappingNode {
		for i := 0; i < len(node.Content); i += 2 {
			if node.Content[i].Value == "rules" {
				return fmt.Errorf("session.compaction.rules has moved to session.rules")
			}
		}
	}
	type compactionConfig CompactionConfig
	return node.Decode((*compactionConfig)(c))
}

type SessionRule struct {
	Match      CompactionMatches  `yaml:"match"`
	Compaction CompactionOverride `yaml:"compaction"`
}

type CompactionOverride struct {
	Auto      *bool                `yaml:"auto"`
	Threshold *CompactionThreshold `yaml:"threshold"`
}

type CompactionRule struct {
	Match     CompactionMatches    `yaml:"match"`
	Auto      *bool                `yaml:"auto"`
	Threshold *CompactionThreshold `yaml:"threshold"`
}

// CompactionMatches accepts either one match entry or a sequence of entries.
type CompactionMatches []CompactionMatch

type CompactionMatch struct {
	ID           string
	Provider     string
	ProviderType string
}

// CompactionThreshold contains either a relative percentage or an absolute
// token limit. Its YAML form is deliberately explicit to avoid interpreting
// bare floating-point values as percentages.
type CompactionThreshold struct {
	ratio  float64
	tokens int
}

type CompactionPolicy struct {
	Auto         bool
	Threshold    CompactionThreshold
	RefreshTurns int
	Rules        []CompactionRule
}

func DefaultBackupPolicy() BackupPolicy {
	return BackupPolicy{Interval: 24 * time.Hour, Keep: 7}
}

func DefaultSessionPolicy() SessionPolicy {
	return SessionPolicy{
		Retention: 30 * 24 * time.Hour,
		Compaction: CompactionPolicy{
			Auto: true, Threshold: CompactionThreshold{ratio: 0.8}, RefreshTurns: 5,
		},
	}
}

func (cfg Config) SessionPolicy() (SessionPolicy, error) {
	retentionValue := cfg.Session.Retention
	if retentionValue == "" {
		retentionValue = "30d"
	}
	retention, err := parseSessionDuration(retentionValue)
	if err != nil {
		return SessionPolicy{}, fmt.Errorf("session.retention must be a duration: %w", err)
	}
	if retention <= 0 {
		return SessionPolicy{}, fmt.Errorf("session.retention must be positive")
	}
	if cfg.Session.MaxToolGenerations < 0 {
		return SessionPolicy{}, fmt.Errorf("session.max_tool_generations must not be negative")
	}
	compaction, err := cfg.CompactionPolicy()
	if err != nil {
		return SessionPolicy{}, err
	}
	return SessionPolicy{
		Retention:          retention,
		MaxToolGenerations: cfg.Session.MaxToolGenerations,
		Compaction:         compaction,
	}, nil
}

func (cfg Config) CompactionPolicy() (CompactionPolicy, error) {
	defaults := CompactionPolicy{Auto: true, Threshold: CompactionThreshold{ratio: 0.8}, RefreshTurns: 5}
	configured := cfg.Session.Compaction
	if configured.Auto != nil {
		defaults.Auto = *configured.Auto
	}
	if configured.Threshold != nil {
		defaults.Threshold = *configured.Threshold
	}
	if configured.RefreshTurns < 0 {
		return CompactionPolicy{}, fmt.Errorf("session.compaction.refresh_turns must not be negative")
	}
	if configured.RefreshTurns > 0 {
		defaults.RefreshTurns = configured.RefreshTurns
	}
	defaults.Rules = make([]CompactionRule, 0, len(cfg.Session.Rules))
	for i, rule := range cfg.Session.Rules {
		if len(rule.Match) == 0 {
			return CompactionPolicy{}, fmt.Errorf("session.rules[%d].match must not be empty", i)
		}
		if rule.Compaction.Auto == nil && rule.Compaction.Threshold == nil {
			return CompactionPolicy{}, fmt.Errorf("session.rules[%d].compaction must set auto or threshold", i)
		}
		defaults.Rules = append(defaults.Rules, CompactionRule{
			Match: rule.Match, Auto: rule.Compaction.Auto, Threshold: rule.Compaction.Threshold,
		})
	}
	return defaults, nil
}

func (cfg Config) ResolveCompactionPolicy(providerKey, providerType, modelID string) (CompactionPolicy, error) {
	sessionPolicy, err := cfg.SessionPolicy()
	if err != nil {
		return CompactionPolicy{}, err
	}
	return sessionPolicy.ResolveCompactionPolicy(providerKey, providerType, modelID), nil
}

func (p SessionPolicy) ResolveCompactionPolicy(providerKey, providerType, modelID string) CompactionPolicy {
	return p.Compaction.Resolve(providerKey, providerType, modelID)
}

func (p SessionPolicy) TriggerTokens(contextSize int) int {
	return p.Compaction.TriggerTokens(contextSize)
}

func (p SessionPolicy) NeedsContextSize() bool {
	return p.Compaction.NeedsContextSize()
}

func (p CompactionPolicy) Resolve(providerKey, providerType, modelID string) CompactionPolicy {
	resolved := p
	resolved.Rules = nil
	for _, rule := range p.Rules {
		matched := false
		for _, match := range rule.Match {
			if match.Matches(providerKey, providerType, modelID) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		if rule.Auto != nil {
			resolved.Auto = *rule.Auto
		}
		if rule.Threshold != nil {
			resolved.Threshold = *rule.Threshold
		}
	}
	return resolved
}

func (m CompactionMatch) Matches(providerKey, providerType, modelID string) bool {
	return wildcardMatch(m.ID, modelID) &&
		(m.Provider == "" || wildcardMatch(m.Provider, providerKey)) &&
		(m.ProviderType == "" || wildcardMatch(m.ProviderType, providerType))
}

func (p CompactionPolicy) TriggerTokens(contextSize int) int {
	if !p.Auto {
		return 0
	}
	if p.Threshold.IsPercentage() {
		if contextSize <= 0 {
			return 0
		}
		return int(float64(contextSize) * p.Threshold.ratio)
	}
	return p.Threshold.tokens
}

func (p CompactionPolicy) NeedsContextSize() bool {
	return p.Auto && p.Threshold.IsPercentage()
}

func (t CompactionThreshold) IsPercentage() bool { return t.ratio > 0 }

func (t CompactionThreshold) TokenLimit() int { return t.tokens }

func (t CompactionThreshold) Ratio() float64 { return t.ratio }

func (t *CompactionThreshold) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode {
		return fmt.Errorf("threshold must be a scalar percentage or token limit")
	}
	value := strings.TrimSpace(node.Value)
	if strings.HasSuffix(value, "%") {
		percentage, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(value, "%")), 64)
		if err != nil || math.IsNaN(percentage) || math.IsInf(percentage, 0) || percentage <= 0 || percentage > 100 {
			return fmt.Errorf("threshold percentage %q must be greater than 0 and at most 100%%", node.Value)
		}
		t.ratio, t.tokens = percentage/100, 0
		return nil
	}
	if node.Tag == "!!int" {
		tokens, err := strconv.ParseInt(value, 0, 64)
		if err != nil || tokens <= 0 || tokens > int64(maxInt()) {
			return fmt.Errorf("threshold token limit %q must be a positive integer", node.Value)
		}
		t.tokens, t.ratio = int(tokens), 0
		return nil
	}
	if strings.HasSuffix(value, "k") || strings.HasSuffix(value, "K") {
		number := strings.TrimSpace(value[:len(value)-1])
		count, err := strconv.ParseFloat(number, 64)
		if err != nil || math.IsNaN(count) || math.IsInf(count, 0) || count <= 0 {
			return fmt.Errorf("threshold %q must be a positive token count with k/K suffix", node.Value)
		}
		scaled := count * 1000
		if scaled < 1 || scaled >= float64(maxInt()) {
			return fmt.Errorf("threshold %q must resolve to a positive token count", node.Value)
		}
		t.tokens, t.ratio = int(scaled), 0
		return nil
	}
	// Quoted decimal integers are useful in generated configuration, but quoted
	// floats remain invalid just like YAML floating-point scalars.
	tokens, err := strconv.ParseInt(value, 10, 64)
	if err != nil || tokens <= 0 || tokens > int64(maxInt()) {
		return fmt.Errorf("threshold %q must be a positive integer, a percentage ending in %%, or a k/K token count", node.Value)
	}
	t.tokens, t.ratio = int(tokens), 0
	return nil
}

func maxInt() int { return int(^uint(0) >> 1) }

func (m *CompactionMatches) UnmarshalYAML(node *yaml.Node) error {
	var nodes []*yaml.Node
	if node.Kind == yaml.SequenceNode {
		nodes = node.Content
	} else {
		nodes = []*yaml.Node{node}
	}
	entries := make(CompactionMatches, 0, len(nodes))
	for i, entry := range nodes {
		match, err := parseCompactionMatch(entry)
		if err != nil {
			return fmt.Errorf("match[%d]: %w", i, err)
		}
		entries = append(entries, match)
	}
	*m = entries
	return nil
}

func parseCompactionMatch(node *yaml.Node) (CompactionMatch, error) {
	if node.Kind == yaml.ScalarNode && node.Tag == "!!str" {
		pattern := strings.TrimSpace(node.Value)
		if pattern == "" {
			return CompactionMatch{}, fmt.Errorf("model ID pattern must not be empty")
		}
		return CompactionMatch{ID: pattern}, nil
	}
	if node.Kind != yaml.MappingNode {
		return CompactionMatch{}, fmt.Errorf("match entry must be a string or mapping")
	}
	values := make(map[string]string, 3)
	for i := 0; i < len(node.Content); i += 2 {
		key, value := node.Content[i].Value, node.Content[i+1]
		if key != "id" && key != "provider" && key != "provider_type" {
			return CompactionMatch{}, fmt.Errorf("unknown match field %q", key)
		}
		if value.Kind != yaml.ScalarNode || value.Tag != "!!str" {
			return CompactionMatch{}, fmt.Errorf("match field %q must be a string", key)
		}
		if strings.TrimSpace(value.Value) == "" {
			return CompactionMatch{}, fmt.Errorf("match field %q must not be empty", key)
		}
		values[key] = value.Value
	}
	if len(values) == 0 {
		return CompactionMatch{}, fmt.Errorf("match mapping must specify id, provider, or provider_type")
	}
	if values["id"] == "" {
		values["id"] = "*"
	}
	return CompactionMatch{ID: values["id"], Provider: values["provider"], ProviderType: values["provider_type"]}, nil
}

func wildcardMatch(pattern, value string) bool {
	if pattern == "" {
		return false
	}
	var expression strings.Builder
	expression.WriteString("^")
	for _, character := range pattern {
		switch character {
		case '*':
			expression.WriteString(".*")
		case '?':
			expression.WriteByte('.')
		default:
			expression.WriteString(regexp.QuoteMeta(string(character)))
		}
	}
	expression.WriteString("$")
	matched, err := regexp.MatchString(expression.String(), value)
	return err == nil && matched
}

func parseSessionDuration(value string) (time.Duration, error) {
	if strings.HasSuffix(value, "d") {
		days, err := strconv.ParseInt(strings.TrimSuffix(value, "d"), 10, 64)
		if err != nil {
			return 0, err
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	return time.ParseDuration(value)
}

func (cfg Config) BackupPolicy() (BackupPolicy, error) {
	defaults := DefaultBackupPolicy()
	intervalValue := cfg.Database.BackupInterval
	if intervalValue == "" {
		intervalValue = defaults.Interval.String()
	}
	interval, err := time.ParseDuration(intervalValue)
	if err != nil {
		return BackupPolicy{}, fmt.Errorf("database.backup_interval must be a duration: %w", err)
	}
	if interval < 0 {
		return BackupPolicy{}, fmt.Errorf("database.backup_interval must not be negative")
	}
	keep := defaults.Keep
	if cfg.Database.BackupKeep != nil {
		keep = *cfg.Database.BackupKeep
	}
	if interval > 0 && keep < 1 {
		return BackupPolicy{}, fmt.Errorf("database.backup_keep must be positive when backups are enabled")
	}
	return BackupPolicy{Interval: interval, Keep: keep}, nil
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return LoadBytes(data)
}

func LoadBytes(data []byte) (*Config, error) {
	// Create a new expanded string to support env variables like ${OPENAI_API_KEY}
	expanded := os.ExpandEnv(string(data))

	defaultKeep := DefaultBackupPolicy().Keep
	cfg := Config{
		Database: DatabaseConfig{BackupInterval: DefaultBackupPolicy().Interval.String(), BackupKeep: &defaultKeep},
		Session:  SessionConfig{Retention: "30d"},
	}
	if err := yaml.Unmarshal([]byte(expanded), &cfg); err != nil {
		return nil, err
	}
	if _, err := cfg.BackupPolicy(); err != nil {
		return nil, err
	}
	if _, err := cfg.SessionPolicy(); err != nil {
		return nil, err
	}
	if _, err := cfg.EnterKeyMode(); err != nil {
		return nil, err
	}
	if _, err := cfg.HubMode(); err != nil {
		return nil, err
	}
	if _, err := cfg.CatalogPolicy(); err != nil {
		return nil, err
	}
	if _, err := cfg.LazyLoadPolicy(); err != nil {
		return nil, err
	}
	if err := cfg.ValidateMCP(); err != nil {
		return nil, err
	}
	for name := range cfg.Hub.Remotes {
		if err := ValidateRemotePresetName(name); err != nil {
			return nil, fmt.Errorf("hub.remotes: %w", err)
		}
	}
	if err := cfg.validateExecutorEnv(); err != nil {
		return nil, err
	}

	// Post-process to set default names from map keys and validate provider options
	for key, providerCfg := range cfg.Providers {
		if err := providerCfg.ValidateReasoningRetention(); err != nil {
			return nil, fmt.Errorf("providers.%s: %w", key, err)
		}
		if providerCfg.Name == "" {
			providerCfg.Name = key
			cfg.Providers[key] = providerCfg
		}
	}

	return &cfg, nil
}
