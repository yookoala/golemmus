package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/executor"
	"github.com/yookoala/golemmus/pkg/tool"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

const (
	DefaultSimSeed               int64 = 20261008
	DefaultSimInterval                 = 25 * time.Millisecond
	DefaultSimMinParagraphs            = 10
	DefaultSimMaxParagraphs            = 20
	DefaultSimModelName                = "Simulated Model"
	DefaultSimProviderName             = "ACME Provider"
	minimumSimParagraphWords           = 24
	maximumSimParagraphWords           = 40
	minimumSimInlineSectionWords       = 5
	maximumSimInlineSectionWords       = 15
	minimumSimListItems                = 3
	maximumSimListItems                = 5
	maximumSimCodeSpans                = 2
	minimumSimCodeLines                = 2
	maximumSimCodeLines                = 5
)

type simSectionKind int

const (
	simSectionBold simSectionKind = iota
	simSectionItalic
	simSectionCode
)

type simSection struct {
	kind  simSectionKind
	start int
	end   int
}

func (s simSection) marker() string {
	if s.kind == simSectionBold {
		return "**"
	}
	if s.kind == simSectionItalic {
		return "*"
	}
	return "`"
}

// simSectionsCompatible reports whether two inline sections may coexist:
// disjoint with at least one word of gap, or properly nested with at least
// one word of margin. Partial overlap is never allowed.
func simSectionsCompatible(a, b simSection) bool {
	if a.start > b.end+1 || b.start > a.end+1 {
		return true
	}
	if a.start >= b.start+1 && b.end >= a.end+1 {
		return true
	}
	if b.start >= a.start+1 && a.end >= b.end+1 {
		return true
	}
	return false
}

type simParagraphStyle int

const (
	simStylePlain simParagraphStyle = iota
	simStyleBold
	simStyleItalic
	simStyleBoldItalic
	simStyleOrderedList
	simStyleUnorderedList
	simStyleCodeBlock
	simStyleHorizontalRule
	simStyleHeading
	simStyleTable
)

var simThinkingStyles = []simParagraphStyle{
	simStylePlain,
	simStyleBold,
	simStyleItalic,
	simStyleBoldItalic,
	simStyleOrderedList,
	simStyleUnorderedList,
	simStyleCodeBlock,
	simStyleHeading,
	simStyleTable,
}

var simThinkingNonHeadingStyles = []simParagraphStyle{
	simStylePlain,
	simStyleBold,
	simStyleItalic,
	simStyleBoldItalic,
	simStyleOrderedList,
	simStyleUnorderedList,
	simStyleCodeBlock,
	simStyleTable,
}

// simAnswerProseStyles is the style pool for the opening answer paragraph.
var simAnswerProseStyles = []simParagraphStyle{
	simStyleBold,
	simStyleItalic,
	simStyleBoldItalic,
}

func (s simParagraphStyle) String() string {
	switch s {
	case simStylePlain:
		return "plain"
	case simStyleBold:
		return "bold"
	case simStyleItalic:
		return "italic"
	case simStyleBoldItalic:
		return "bold-italic"
	case simStyleOrderedList:
		return "ordered-list"
	case simStyleUnorderedList:
		return "unordered-list"
	case simStyleCodeBlock:
		return "code-block"
	case simStyleHorizontalRule:
		return "horizontal-rule"
	case simStyleHeading:
		return "heading"
	case simStyleTable:
		return "table"
	}
	return "unknown"
}

// simParagraphPlan is one generated paragraph before streaming: its words,
// inline section ranges (word indices), list item sizes, and — for code blocks —
// the fence language and code lines.
type simParagraphPlan struct {
	style      simParagraphStyle
	words      []string
	sections   []simSection
	itemSizes  []int
	proseWords int
	lang       string
	lines      []string
}

var defaultSimWords = []string{
	"amber", "birch", "cobalt", "delta", "ember", "fjord", "garden",
	"harbor", "island", "juniper", "kinetic", "lantern", "meadow", "north",
	"orbit", "prairie", "quartz", "river", "signal", "timber", "upland",
	"violet", "willow", "xenon", "yellow", "zephyr",
	"01234567890123456789012345678901234567890123456789012345678901234567890123456789",
	"\x1b[31mcontrol\x1b[0m",
}

// defaultSimCodeWords are single word units that read like code references.
var defaultSimCodeWords = []string{
	"nextChunk", "buildSimParagraph", "rand.Intn", "context.WithCancel",
	"sim_agent_client.go", "main.go", "--sim-stream-seed", "--sim-stream-interval",
	"go test ./... -count=1", "golemmus tui mock", "strings.TrimSpace",
	"25 * time.Millisecond",
}

// simCodeBlockLanguages are the fence language tags; the empty tag is allowed.
var simCodeBlockLanguages = []string{"go", "bash", ""}

// simCodeBlockLines are template code lines for code blocks, one chunk per line.
var simCodeBlockLines = []string{
	"func main() {",
	"ctx, cancel := context.WithCancel(ctx)",
	"defer cancel()",
	"for _, word := range words {",
	"\tlog.Println(word)",
	"}",
	"seed := rand.New(rand.NewSource(42))",
	"interval := 25 * time.Millisecond",
	"if err := client.Send(request); err != nil {",
	"\treturn err",
	"golemmus tui mock --sim-stream-seed 42",
	"go test ./pkg/ui/tui/... -count=1",
}

var defaultSimTraditionalChineseWords = []string{
	"終端畫面", "持續更新", "隨機段落", "穩定輸出", "測試介面", "保持捲動",
	"完整文字", "畫面寬度", "快速回應", "清楚閱讀", "保留位置", "重新排版",
	"繁體中文", "隨機種子", "文字串流", "狀態列", "段落切換", "方便驗證",
	"流暢顯示", "長篇內容", "寬字元", "視窗大小", "複製文字", "持續追蹤",
	"鍵盤操作", "輸出內容", "畫面更新", "段落結尾", "使用者體驗", "執行測試",
}

var simToolExamples = []agent.ToolCallEvent{
	{
		Name:      "search",
		Arguments: `{"query":"terminal layout"}`,
		Intent:    "Search simulation notes for terminal layout",
		Result:    "Found three simulation notes about terminal layout.",
	},
	{
		Name:      "read_file",
		Arguments: `{"path":"sample.txt"}`,
		Intent:    "Read the simulation sample file",
		Result:    "Simulation sample content for output rendering.",
	},
	{
		Name:      "list_directory",
		Arguments: `{"path":"./examples"}`,
		Intent:    "List the simulation examples directory",
		Result:    "sample.txt\nnotes.md\n",
	},
}

// SimAgentConfig controls a reproducible simulation used to exercise the TUI.
type SimAgentConfig struct {
	Seed          int64
	Interval      time.Duration
	MinParagraphs int
	MaxParagraphs int
	Words         []string
	ModelName     string
	ProviderName  string

	// ticks is a test seam. A nil channel uses a real ticker.
	ticks <-chan time.Time
}

// SimAgentClient produces ordinary agent events for a simulation without an AI provider.
type SimAgentClient struct {
	mu sync.Mutex

	config             SimAgentConfig
	random             *rand.Rand
	simProfiles        []wire.ExecutorProfileInfo
	simSandboxProfiles []wire.SandboxProfileInfo
	simSessionSandbox  *wire.SandboxSessionStateInfo
	simSandboxCancel   context.CancelFunc
	simDirs            map[string][]string
	simKnownDirs       map[string]bool
	simActiveExecutor  agent.ExecutorState
	simSessionDir      string
	simSessionID       string

	events              chan *agent.Event
	subscriptionContext context.Context
	cancelSubscription  context.CancelFunc
	subscriptionClosed  bool
	subscriptionDone    chan struct{}

	activeGenerationID string
	cancelGeneration   context.CancelFunc
	nextGeneration     uint64

	traditionalChineseParagraph bool
	simParagraph                simParagraphPlan
	simParagraphChunks          []string
	simParagraphIndex           int

	workers sync.WaitGroup
}

func NewSimAgentClient(config SimAgentConfig) *SimAgentClient {
	if config.Seed == 0 {
		config.Seed = DefaultSimSeed
	}
	if config.Interval <= 0 {
		config.Interval = DefaultSimInterval
	}
	if config.MinParagraphs <= 0 {
		config.MinParagraphs = DefaultSimMinParagraphs
	}
	if config.MaxParagraphs <= 0 {
		config.MaxParagraphs = DefaultSimMaxParagraphs
	}
	if config.MaxParagraphs < config.MinParagraphs {
		config.MaxParagraphs = config.MinParagraphs
	}
	if config.ModelName == "" {
		config.ModelName = DefaultSimModelName
	}
	if config.ProviderName == "" {
		config.ProviderName = DefaultSimProviderName
	}
	if len(config.Words) == 0 {
		config.Words = append([]string(nil), defaultSimWords...)
	} else {
		config.Words = append([]string(nil), config.Words...)
	}
	words := config.Words[:0]
	for _, word := range config.Words {
		if strings.TrimSpace(word) != "" {
			words = append(words, word)
		}
	}
	if len(words) == 0 {
		words = append(words, defaultSimWords...)
	}
	config.Words = words
	random := rand.New(rand.NewSource(config.Seed))
	simDir := string(os.PathSeparator)
	if cwd, err := os.Getwd(); err == nil && strings.TrimSpace(cwd) != "" {
		if resolved, evalErr := filepath.EvalSymlinks(cwd); evalErr == nil && resolved != "" {
			cwd = resolved
		}
		simDir = cwd
	}
	return &SimAgentClient{
		config:                      config,
		random:                      random,
		simDirs:                     map[string][]string{"~/": {"~/workspace"}},
		simKnownDirs:                map[string]bool{"~/": true, "~/workspace": true},
		simActiveExecutor:           agent.ExecutorState{ID: "local", Label: "local"},
		simSessionDir:               simDir,
		simSessionID:                "sim-session-1",
		traditionalChineseParagraph: random.Intn(2) == 1,
	}
}

func (c *SimAgentClient) Commands() []agent.CommandInfo {
	return []agent.CommandInfo{
		{Name: agent.CommandModel, Description: "Show or switch the active model"},
		{Name: agent.CommandCompact, Description: "Compact the conversation to free context"},
		{Name: agent.CommandCompactFlush, Description: "Flush the cached model context size"},
		{Name: agent.CommandAgents, Description: "Switch the active agent"},
	}
}

func (c *SimAgentClient) ContextUsage(_ context.Context) (agent.ContextUsageSnapshot, error) {
	c.mu.Lock()
	providerName := c.config.ProviderName
	modelName := c.config.ModelName
	c.mu.Unlock()
	if providerName == "" {
		providerName = "sim"
	}
	if modelName == "" {
		modelName = "sim-model"
	}
	return agent.ContextUsageSnapshot{
		ProviderName:     providerName,
		ModelID:          modelName,
		ContextSize:      200000,
		TriggerTokens:    160000,
		TotalTokens:      84600,
		SystemTokens:     12400,
		ToolSchemaTokens: 18200,
		UserTokens:       6800,
		AssistantTokens:  21400,
		ToolIOTokens:     25800,
		MessageCount:     24,
		UserCount:        9,
		AssistantCount:   10,
		ToolCallCount:    31,
		ToolSchemaCount:  20,
		Estimated:        true,
	}, nil
}

func (c *SimAgentClient) SessionSkills(_ context.Context) (agent.SkillsSnapshot, error) {
	workDir, _ := os.Getwd()
	candidates := tool.SkillDirsForWorkdir(workDir)
	existing := make([]string, 0, len(candidates))
	for _, dir := range candidates {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			existing = append(existing, dir)
		}
	}
	skills, _ := tool.DiscoverSkills(existing...)
	ag := agent.NewAgent(agent.WithSkills(skills))
	return ag.LoadedSkills(workDir), nil
}

func (c *SimAgentClient) SessionTools(_ context.Context) (agent.ToolsSnapshot, error) {
	return agent.ToolsSnapshot{
		AgentProfile: "default",
		Executor:     "local (sim)",
		Tools: []agent.ToolInspectionEntry{
			{Name: "bash", Description: "Execute shell commands in the active workspace."},
			{Name: "edit_file", Description: "Apply targeted text replacements to an existing file."},
			{Name: "glob_search", Description: "Find files matching a glob pattern."},
			{Name: "grep", Description: "Search file contents with regular expressions."},
			{Name: "list_skills", Description: "List available skills."},
			{Name: "read", Description: "Read file contents from the workspace."},
			{Name: "skill", Description: "Load instructions for a named skill."},
			{Name: "write_file", Description: "Create or overwrite a file in the workspace."},
		},
	}, nil
}

func (c *SimAgentClient) ModelInfo(_ context.Context, providerKey, modelID string) (agent.ModelDetails, error) {
	c.mu.Lock()
	providerName := c.config.ProviderName
	if providerName == "" {
		providerName = providerKey
	}
	if modelID == "" {
		modelID = c.config.ModelName
	}
	c.mu.Unlock()
	if providerKey == "" {
		providerKey = "sim"
	}
	if providerName == "" {
		providerName = "sim"
	}
	return agent.ModelDetails{
		ProviderKey:  providerKey,
		ProviderName: providerName,
		ProviderType: "sim",
		ModelID:      modelID,
		ContextSize:  200000,
		Attributes: map[string]any{
			"status":      "loaded",
			"total_slots": 4,
		},
	}, nil
}

func (c *SimAgentClient) Subscribe() (<-chan *agent.Event, func()) {
	c.mu.Lock()
	if c.events != nil {
		events := c.events
		c.mu.Unlock()
		return events, c.cancelSubscriptionAndWait
	}
	c.subscriptionContext, c.cancelSubscription = context.WithCancel(context.Background())
	c.events = make(chan *agent.Event, 1)
	c.subscriptionDone = make(chan struct{})
	events := c.events
	// Publish the model state synchronously into the buffered channel so it is
	// always the first event, even before any turn starts (auto-start off).
	c.events <- &agent.Event{
		Kind:       agent.EventKindModelState,
		ModelState: &agent.ModelState{ModelID: c.config.ModelName, ProviderName: c.config.ProviderName},
	}
	c.mu.Unlock()
	return events, c.cancelSubscriptionAndWait
}

func (c *SimAgentClient) Send(request *agent.Request) error {
	if request == nil {
		return errors.New("simulation agent requires a request")
	}
	if request.Kind == agent.RequestKindCommand {
		return errors.New("commands are unavailable in simulation mode")
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.events == nil || c.subscriptionClosed {
		return errors.New("simulation agent is not subscribed")
	}
	if c.cancelGeneration != nil {
		return errors.New("simulation agent is already streaming")
	}
	turnID := request.TurnID
	if turnID == "" {
		return errors.New("simulation agent request has no turn ID")
	}
	paragraphCount := c.config.MinParagraphs + c.random.Intn(c.config.MaxParagraphs-c.config.MinParagraphs+1)
	c.nextGeneration++
	generationID := fmt.Sprintf("sim-generation-%d", c.nextGeneration)
	generationContext, cancelGeneration := context.WithCancel(c.subscriptionContext)
	c.activeGenerationID = generationID
	c.cancelGeneration = cancelGeneration
	c.workers.Add(1)
	go c.stream(generationContext, turnID, generationID, paragraphCount)
	return nil
}

func (c *SimAgentClient) Terminate() {
	c.mu.Lock()
	cancel := c.cancelGeneration
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (c *SimAgentClient) Pause() (agent.PauseStatus, error) {
	return agent.PauseStatus{State: agent.PauseStatePaused}, nil
}

func (c *SimAgentClient) Unpause() (agent.PauseStatus, error) {
	return agent.PauseStatus{State: agent.PauseStateActive}, nil
}

func (c *SimAgentClient) HasActiveSubagents() bool { return false }

func (c *SimAgentClient) SessionDirectory() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.simSessionDir
}

func (c *SimAgentClient) SessionID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.simSessionID
}

func (c *SimAgentClient) CreateSession(directory string) (wire.SessionsAttachResult, error) {
	dir := strings.TrimSpace(directory)
	if dir == "" {
		dir = c.SessionDirectory()
	}
	c.mu.Lock()
	c.simSessionDir = dir
	c.simSessionID = "sim-session-" + uuid.NewString()[:8]
	id := c.simSessionID
	c.mu.Unlock()
	return wire.SessionsAttachResult{
		SessionID: id,
		Role:      "controller",
		Session: &wire.SessionSummary{
			ID:        id,
			Directory: dir,
		},
	}, nil
}

func (c *SimAgentClient) AttachSession(string) (wire.SessionsAttachResult, error) {
	return wire.SessionsAttachResult{}, errors.New("session browsing is unavailable in simulation mode")
}

func (c *SimAgentClient) ViewSession(string) (wire.SessionsAttachResult, error) {
	return wire.SessionsAttachResult{}, errors.New("session browsing is unavailable in simulation mode")
}

func (c *SimAgentClient) DetachSession(string) error { return nil }

func (c *SimAgentClient) DeleteSession(string) error {
	return errors.New("session delete is unavailable in simulation mode")
}

func (c *SimAgentClient) WatchSession(wire.SessionsAttachResult) (wire.EventsSubscribeResult, error) {
	return wire.EventsSubscribeResult{}, nil
}

func (c *SimAgentClient) CommitHubRestore(string) (wire.PrepareRestoreResult, error) {
	return wire.PrepareRestoreResult{}, errors.New("session restore is unavailable in simulation mode")
}

func (c *SimAgentClient) TranscriptWindow(string, int, string) (wire.TranscriptTailResult, error) {
	return wire.TranscriptTailResult{}, errors.New("transcript paging is unavailable in simulation mode")
}

func (c *SimAgentClient) SessionsList(string) ([]component.SessionBrowserRow, error) {
	return nil, errors.New("session browsing is unavailable in simulation mode")
}

func (c *SimAgentClient) SessionsDirectories() ([]string, error) { return nil, nil }

func (c *SimAgentClient) HubDirs(params wire.HubDirsParams) (wire.HubDirsResult, error) {
	return listLocalDirsForSim(params)
}

func (c *SimAgentClient) HubRecentDirs() (wire.HubRecentDirsResult, error) {
	return wire.HubRecentDirsResult{
		Home:        simLocalHome(),
		Directories: []wire.HubRecentDir{},
	}, nil
}

func (c *SimAgentClient) HubMkdir(params wire.HubMkdirParams) (wire.HubMkdirResult, error) {
	return createLocalDirForSim(params)
}

func simLocalHome() string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		if cwd, cwdErr := os.Getwd(); cwdErr == nil && cwd != "" {
			home = cwd
		} else {
			home = string(os.PathSeparator)
		}
	}
	if canonicalHome, evalErr := filepath.EvalSymlinks(home); evalErr == nil && canonicalHome != "" {
		home = canonicalHome
	}
	return home
}

func createLocalDirForSim(params wire.HubMkdirParams) (wire.HubMkdirResult, error) {
	home := simLocalHome()
	targetParent := strings.TrimSpace(params.Parent)
	switch {
	case targetParent == "" || targetParent == "~":
		targetParent = home
	case strings.HasPrefix(targetParent, "~/"):
		targetParent = filepath.Join(home, targetParent[2:])
	}
	absParent, err := filepath.Abs(targetParent)
	if err != nil {
		return wire.HubMkdirResult{}, err
	}
	resolvedParent := filepath.Clean(absParent)
	if evalPath, evalErr := filepath.EvalSymlinks(resolvedParent); evalErr == nil && evalPath != "" {
		resolvedParent = evalPath
	}
	info, err := os.Stat(resolvedParent)
	if err != nil {
		return wire.HubMkdirResult{}, err
	}
	if !info.IsDir() {
		return wire.HubMkdirResult{}, fmt.Errorf("%q is not a directory", resolvedParent)
	}
	name := strings.TrimSpace(params.Name)
	if name == "" {
		return wire.HubMkdirResult{}, errors.New("directory name cannot be empty")
	}
	if name == "." || name == ".." {
		return wire.HubMkdirResult{}, fmt.Errorf("invalid directory name %q", name)
	}
	if strings.ContainsAny(name, `/\`) || strings.ContainsRune(name, '\x00') {
		return wire.HubMkdirResult{}, fmt.Errorf("directory name %q must be a single folder name", name)
	}
	target := filepath.Join(resolvedParent, name)
	if err := os.Mkdir(target, 0o755); err != nil {
		return wire.HubMkdirResult{}, fmt.Errorf("create directory %q: %w", name, err)
	}
	created := filepath.Clean(target)
	if evalPath, evalErr := filepath.EvalSymlinks(created); evalErr == nil && evalPath != "" {
		created = evalPath
	}
	return wire.HubMkdirResult{Path: created}, nil
}

func listLocalDirsForSim(params wire.HubDirsParams) (wire.HubDirsResult, error) {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		if cwd, cwdErr := os.Getwd(); cwdErr == nil && cwd != "" {
			home = cwd
		} else {
			home = string(os.PathSeparator)
		}
	}
	if canonicalHome, evalErr := filepath.EvalSymlinks(home); evalErr == nil && canonicalHome != "" {
		home = canonicalHome
	}
	target := strings.TrimSpace(params.Path)
	switch {
	case target == "":
		target = home
	case target == "~":
		target = home
	case strings.HasPrefix(target, "~/"):
		target = filepath.Join(home, target[2:])
	}
	absPath, err := filepath.Abs(target)
	if err != nil {
		return wire.HubDirsResult{}, err
	}
	resolved := filepath.Clean(absPath)
	if evalPath, evalErr := filepath.EvalSymlinks(resolved); evalErr == nil && evalPath != "" {
		resolved = evalPath
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return wire.HubDirsResult{}, err
	}
	if !info.IsDir() {
		return wire.HubDirsResult{}, fmt.Errorf("%q is not a directory", resolved)
	}
	dirEntries, err := os.ReadDir(resolved)
	if err != nil {
		return wire.HubDirsResult{}, err
	}
	entries := make([]wire.HubDirEntry, 0, len(dirEntries))
	for _, de := range dirEntries {
		name := de.Name()
		hidden := strings.HasPrefix(name, ".")
		if hidden && !params.ShowHidden {
			continue
		}
		fullPath := filepath.Join(resolved, name)
		isDir := de.IsDir()
		if !isDir && (de.Type()&os.ModeSymlink != 0) {
			if st, statErr := os.Stat(fullPath); statErr == nil && st.IsDir() {
				isDir = true
			}
		}
		if !isDir {
			continue
		}
		entries = append(entries, wire.HubDirEntry{Name: name, Path: fullPath, Hidden: hidden})
	}
	sort.Slice(entries, func(i, j int) bool {
		li, lj := strings.ToLower(entries[i].Name), strings.ToLower(entries[j].Name)
		if li != lj {
			return li < lj
		}
		return entries[i].Name < entries[j].Name
	})
	parent := filepath.Dir(resolved)
	if parent == resolved {
		parent = ""
	}
	return wire.HubDirsResult{Path: resolved, Parent: parent, Home: home, Entries: entries}, nil
}

func (c *SimAgentClient) SubagentsState(string) (wire.SubagentsStateResult, error) {
	return wire.SubagentsStateResult{}, nil
}

func (c *SimAgentClient) TerminateSubagent(string, string) error {
	return nil
}

func (c *SimAgentClient) BackgroundSubagent(string) (bool, error) {
	return false, nil
}

func (c *SimAgentClient) BashJobsState(string) (wire.BashJobsStateResult, error) {
	return wire.BashJobsStateResult{}, nil
}

func (c *SimAgentClient) BashJobInspect(string, string) (wire.BashJobInspectResult, error) {
	return wire.BashJobInspectResult{}, nil
}

func (c *SimAgentClient) BashJobTerminate(string, string) error {
	return nil
}

func (c *SimAgentClient) BackgroundBash() bool {
	return false
}

func simExecutorLabel(nickname, user, host string) string {
	target := host
	if user != "" {
		target = user + "@" + host
	}
	if nickname != "" {
		return nickname + " (" + target + ")"
	}
	return target
}

func (c *SimAgentClient) ensureSimExecutorsLocked() {
	if c.simDirs == nil {
		c.simDirs = map[string][]string{"~/": {"~/workspace"}}
	}
	if c.simKnownDirs == nil {
		c.simKnownDirs = map[string]bool{"~/": true, "~/workspace": true}
	}
	if c.simActiveExecutor.ID == "" {
		c.simActiveExecutor = agent.ExecutorState{ID: "local", Label: "local"}
	}
}

func (c *SimAgentClient) ExecutorsList() (wire.ExecutorsListResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureSimExecutorsLocked()
	var sessSandbox *wire.SandboxSessionStateInfo
	if c.simSessionSandbox != nil {
		cp := *c.simSessionSandbox
		cp.Mounts = append([]wire.SandboxMountDTO(nil), c.simSessionSandbox.Mounts...)
		sessSandbox = &cp
	}
	return wire.ExecutorsListResult{
		AllowLocal:      true,
		Profiles:        append([]wire.ExecutorProfileInfo(nil), c.simProfiles...),
		SandboxProfiles: append([]wire.SandboxProfileInfo(nil), c.simSandboxProfiles...),
		SessionSandbox:  sessSandbox,
	}, nil
}

func (c *SimAgentClient) ExecutorsConnect(profileID string) (wire.ExecutorsOpResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureSimExecutorsLocked()
	for _, profile := range c.simProfiles {
		if profile.ID == profileID {
			return wire.ExecutorsOpResult{
				Executor: wire.ExecutorSummary{
					ID: profile.ID, Label: profile.Label, IsRemote: true,
					Host: profile.Host, User: profile.User, Nickname: profile.Nickname,
					WorkDir: profile.LastWorkDir, Ready: true,
				},
			}, nil
		}
	}
	return wire.ExecutorsOpResult{}, fmt.Errorf("unknown simulated executor profile %q", profileID)
}

func (c *SimAgentClient) ExecutorsCreate(params wire.ExecutorsCreateParams) (wire.ExecutorsOpResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureSimExecutorsLocked()
	var profile wire.ExecutorProfileInfo
	foundIdx := -1
	if params.ProfileID != "" {
		for index, candidate := range c.simProfiles {
			if candidate.ID == params.ProfileID {
				profile = candidate
				foundIdx = index
				break
			}
		}
	}
	if foundIdx < 0 {
		id := params.ProfileID
		if id == "" {
			id = uuid.NewString()
		}
		profile = wire.ExecutorProfileInfo{
			ID:       id,
			Label:    simExecutorLabel(params.Nickname, params.User, params.Host),
			Host:     params.Host,
			User:     params.User,
			KeyFile:  params.KeyFile,
			Nickname: params.Nickname,
		}
	}
	profile.LastWorkDir = params.WorkDir
	if foundIdx >= 0 {
		c.simProfiles[foundIdx] = profile
	} else {
		c.simProfiles = append(c.simProfiles, profile)
	}
	if params.WorkDir != "" {
		c.simKnownDirs[params.WorkDir] = true
	}
	return wire.ExecutorsOpResult{
		Executor: wire.ExecutorSummary{
			ID: profile.ID, Label: profile.Label, IsRemote: true,
			Host: profile.Host, User: profile.User, Nickname: profile.Nickname,
			WorkDir: profile.LastWorkDir, Ready: true,
		},
	}, nil
}

func (c *SimAgentClient) ExecutorsDelete(profileID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	kept := c.simProfiles[:0]
	for _, profile := range c.simProfiles {
		if profile.ID != profileID {
			kept = append(kept, profile)
		}
	}
	c.simProfiles = kept
	return nil
}

func (c *SimAgentClient) ExecutorsDirs(params wire.ExecutorsDirsParams) (wire.ExecutorsDirsResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureSimExecutorsLocked()
	return wire.ExecutorsDirsResult{
		Directories: append([]string(nil), c.simDirs[params.Prefix]...),
		ExactExists: c.simKnownDirs[params.Prefix],
	}, nil
}

func (c *SimAgentClient) ExecutorSwitch(executorID string) (wire.ExecutorSwitchResult, error) {
	c.mu.Lock()
	c.ensureSimExecutorsLocked()
	state := agent.ExecutorState{ID: "local", Label: "local"}
	if executorID != "" && executorID != "local" {
		matched := false
		for _, profile := range c.simProfiles {
			if profile.ID == executorID {
				state = agent.ExecutorState{
					ID: profile.ID, Label: profile.Label, IsRemote: true,
					Host: profile.Host, User: profile.User, WorkDir: profile.LastWorkDir,
				}
				matched = true
				break
			}
		}
		if !matched {
			c.mu.Unlock()
			return wire.ExecutorSwitchResult{}, fmt.Errorf("unknown simulated executor %q", executorID)
		}
	}
	c.simActiveExecutor = state
	c.simSessionSandbox = nil
	if c.simSandboxCancel != nil {
		c.simSandboxCancel()
		c.simSandboxCancel = nil
	}
	ctx := c.subscriptionContext
	c.mu.Unlock()
	if ctx != nil {
		c.publish(ctx, &agent.Event{
			Kind:          agent.EventKindExecutorState,
			ExecutorState: &state,
			Content:       agent.FormatExecutorSwitchTranscriptNotice(state),
		})
	}
	return wire.ExecutorSwitchResult{State: state}, nil
}

func (c *SimAgentClient) SandboxProfileCreate(params wire.SandboxProfileCreateParams) (wire.SandboxProfileInfo, error) {
	name := strings.TrimSpace(params.Name)
	if name == "" {
		return wire.SandboxProfileInfo{}, errors.New("sandbox profile name is required")
	}
	sourceType := db.LightSandboxSourceType(strings.TrimSpace(params.SourceType))
	profile := db.LightSandboxProfile{
		ID:                uuid.NewString(),
		Name:              name,
		SourceType:        sourceType,
		ImageRef:          strings.TrimSpace(params.ImageRef),
		ContainerfilePath: strings.TrimSpace(params.ContainerfilePath),
	}
	switch sourceType {
	case db.SandboxSourceImage:
		if profile.ImageRef == "" {
			return wire.SandboxProfileInfo{}, errors.New("image reference is required")
		}
		profile.ContainerfilePath = ""
	case db.SandboxSourceContainerfile:
		if profile.ContainerfilePath == "" {
			return wire.SandboxProfileInfo{}, errors.New("Containerfile path is required")
		}
		resolved, err := simValidatePath(profile.ContainerfilePath, false)
		if err != nil {
			return wire.SandboxProfileInfo{}, err
		}
		if info, statErr := os.Stat(resolved); statErr == nil && info.IsDir() {
			return wire.SandboxProfileInfo{}, fmt.Errorf("Containerfile path must be a file: %s", resolved)
		}
		profile.ContainerfilePath = resolved
		profile.ImageRef = ""
	default:
		return wire.SandboxProfileInfo{}, fmt.Errorf("unsupported source type %q", params.SourceType)
	}
	dto := wire.SandboxProfileInfo{
		ID:                profile.ID,
		Name:              profile.Name,
		Label:             profile.Label(),
		SourceType:        string(profile.SourceType),
		ImageRef:          profile.ImageRef,
		ContainerfilePath: profile.ContainerfilePath,
	}
	c.mu.Lock()
	c.simSandboxProfiles = append(c.simSandboxProfiles, dto)
	c.mu.Unlock()
	return dto, nil
}

func (c *SimAgentClient) SandboxProfileDelete(profileID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	kept := c.simSandboxProfiles[:0]
	for _, p := range c.simSandboxProfiles {
		if p.ID != profileID {
			kept = append(kept, p)
		}
	}
	c.simSandboxProfiles = kept
	return nil
}

func (c *SimAgentClient) SandboxLocalPaths(params wire.SandboxLocalPathsParams) (wire.SandboxLocalPathsResult, error) {
	suggestions, exact, isDir, err := executor.ListLocalPaths(params.Prefix, params.DirsOnly)
	if err != nil {
		return wire.SandboxLocalPathsResult{}, err
	}
	return wire.SandboxLocalPathsResult{
		Suggestions: suggestions,
		ExactExists: exact,
		IsDir:       isDir,
	}, nil
}

func (c *SimAgentClient) SandboxValidatePath(params wire.SandboxValidatePathParams) (wire.SandboxValidatePathResult, error) {
	resolved, err := simValidatePath(params.RawPath, params.DirsOnly)
	if err != nil {
		return wire.SandboxValidatePathResult{}, err
	}
	return wire.SandboxValidatePathResult{ResolvedPath: resolved}, nil
}

func (c *SimAgentClient) SandboxStart(params wire.SandboxStartParams) (wire.SandboxStartResult, error) {
	c.mu.Lock()
	var profile *wire.SandboxProfileInfo
	for i := range c.simSandboxProfiles {
		if c.simSandboxProfiles[i].ID == params.ProfileID {
			cp := c.simSandboxProfiles[i]
			profile = &cp
			break
		}
	}
	if profile == nil {
		c.mu.Unlock()
		return wire.SandboxStartResult{}, fmt.Errorf("unknown simulated sandbox profile %q", params.ProfileID)
	}
	if c.simSandboxCancel != nil {
		c.simSandboxCancel()
	}
	subCtx := c.subscriptionContext
	if subCtx == nil {
		subCtx = context.Background()
	}
	runCtx, cancel := context.WithCancel(subCtx)
	c.simSandboxCancel = cancel
	initID := uuid.NewString()
	c.mu.Unlock()

	workDir := strings.TrimSpace(params.WorkDir)
	if workDir == "" {
		workDir, _ = os.Getwd()
	}
	mounts := make([]executor.MountSpec, 0, len(params.Mounts)+1)
	seen := map[string]bool{workDir: true}
	mounts = append(mounts, executor.MountSpec{Path: workDir, ReadOnly: false})
	for _, m := range params.Mounts {
		if m.Path == "" || seen[m.Path] {
			continue
		}
		seen[m.Path] = true
		mounts = append(mounts, executor.MountSpec{Path: m.Path, ReadOnly: m.ReadOnly})
	}
	mountsJSON, _ := json.Marshal(mounts)
	source := profile.ImageRef
	if profile.SourceType == string(db.SandboxSourceContainerfile) {
		source = profile.ContainerfilePath
	}

	c.workers.Add(1)
	go func() {
		defer c.workers.Done()
		defer cancel()
		c.publish(subCtx, &agent.Event{
			Kind: agent.EventKindSandboxStatus,
			SandboxStatus: &agent.SandboxStatusEvent{
				ID:    initID,
				Label: profile.Label,
				State: agent.SandboxStateRunning,
				Text:  fmt.Sprintf("Starting sandbox %s (%s)...", profile.Label, source),
			},
		})
		if runCtx.Err() != nil {
			c.publish(subCtx, &agent.Event{
				Kind: agent.EventKindSandboxStatus,
				SandboxStatus: &agent.SandboxStatusEvent{
					ID:    initID,
					Label: profile.Label,
					State: agent.SandboxStateCanceled,
					Text:  fmt.Sprintf("Sandbox initiation canceled: %s", profile.Label),
				},
			})
			return
		}
		state := agent.ExecutorState{
			ID:         profile.ID,
			Label:      profile.Label,
			Kind:       executor.KindLightSandbox,
			WorkDir:    workDir,
			SourceType: profile.SourceType,
			Source:     source,
			MountsJSON: string(mountsJSON),
		}
		c.mu.Lock()
		c.simActiveExecutor = state
		c.simSessionSandbox = &wire.SandboxSessionStateInfo{
			ProfileID: profile.ID,
			WorkDir:   workDir,
			Mounts:    append([]wire.SandboxMountDTO(nil), params.Mounts...),
		}
		c.simSandboxCancel = nil
		c.mu.Unlock()

		c.publish(subCtx, &agent.Event{
			Kind:          agent.EventKindExecutorState,
			ExecutorState: &state,
			Content:       agent.FormatExecutorSwitchTranscriptNotice(state),
		})
		c.publish(subCtx, &agent.Event{
			Kind: agent.EventKindSandboxStatus,
			SandboxStatus: &agent.SandboxStatusEvent{
				ID:    initID,
				Label: profile.Label,
				State: agent.SandboxStateSucceeded,
				Text:  fmt.Sprintf("Sandbox ready: %s (%s)", profile.Label, source),
			},
		})
	}()

	return wire.SandboxStartResult{InitID: initID}, nil
}

func (c *SimAgentClient) SandboxCancel() error {
	c.mu.Lock()
	cancel := c.simSandboxCancel
	c.simSandboxCancel = nil
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

func simValidatePath(raw string, dirsOnly bool) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("path must not be empty")
	}
	expanded, err := executor.ExpandLocalPath(trimmed)
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(expanded)
	if err != nil {
		return "", err
	}
	clean := filepath.Clean(abs)
	info, err := os.Stat(clean)
	if err != nil {
		return "", fmt.Errorf("path does not exist: %s", clean)
	}
	if dirsOnly && !info.IsDir() {
		return "", fmt.Errorf("path must be a directory: %s", clean)
	}
	return clean, nil
}

func (c *SimAgentClient) stream(ctx context.Context, turnID, generationID string, paragraphCount int) {
	defer c.workers.Done()
	defer func() {
		c.mu.Lock()
		if c.activeGenerationID == generationID {
			c.activeGenerationID = ""
			c.cancelGeneration = nil
		}
		c.mu.Unlock()
	}()

	turnStyles, reasoningParagraphs := c.planTurnStyles(paragraphCount)
	if !c.publish(c.subscriptionContext, &agent.Event{
		Kind:            agent.EventKindTurn,
		TurnID:          turnID,
		GenerationID:    generationID,
		GenerationState: agent.GenerationStateStarted,
		Phase:           simStreamingPhase(reasoningParagraphs),
	}) {
		if ctx.Err() != nil {
			c.publishTerminal(turnID, generationID, false)
		}
		return
	}

	generationOpen := true
	toolStage := 0
	completionStage := 0
	toolCallNumber := 0
	paragraphsRemaining := paragraphCount
	var toolCall *agent.ToolCallEvent
	ticker := time.NewTicker(c.config.Interval)
	ticks := ticker.C
	if c.config.ticks != nil {
		ticker.Stop()
		ticks = c.config.ticks
	} else {
		defer ticker.Stop()
	}
	for {
		select {
		case <-ctx.Done():
			c.publishTerminal(turnID, generationID, generationOpen)
			return
		case <-c.subscriptionContext.Done():
			return
		case <-ticks:
			if completionStage > 0 {
				var event *agent.Event
				switch completionStage {
				case 1:
					event = &agent.Event{
						Kind:            agent.EventKindTurn,
						TurnID:          turnID,
						GenerationID:    generationID,
						Type:            agent.EventTypeOperation,
						GenerationState: agent.GenerationStateSucceeded,
					}
				case 2:
					c.finishActiveGeneration(generationID)
					event = &agent.Event{
						Kind:   agent.EventKindTurn,
						TurnID: turnID,
						Type:   agent.EventTypeOperation,
						Phase:  agent.TurnPhaseCompleted,
						End:    true,
					}
				}
				if !c.publish(ctx, event) {
					if ctx.Err() != nil {
						c.publishTerminal(turnID, generationID, generationOpen)
					}
					return
				}
				if completionStage == 1 {
					generationOpen = false
					completionStage = 2
					continue
				}
				return
			}
			if toolStage > 0 {
				var event *agent.Event
				switch toolStage {
				case 1:
					event = &agent.Event{
						Kind:            agent.EventKindTurn,
						TurnID:          turnID,
						GenerationID:    generationID,
						GenerationState: agent.GenerationStateSucceeded,
					}
				case 2:
					event = &agent.Event{
						Kind:         agent.EventKindTurn,
						TurnID:       turnID,
						GenerationID: generationID,
						Type:         agent.EventTypeToolCallResponse,
						Phase:        agent.TurnPhaseExecutingTool,
						Detail:       toolCall.Name,
						ToolCall:     toolCall,
					}
				case 3:
					completedToolCall := *toolCall
					completedToolCall.State = agent.ToolCallStateSucceeded
					event = &agent.Event{
						Kind:         agent.EventKindTurn,
						TurnID:       turnID,
						GenerationID: generationID,
						Type:         agent.EventTypeOperation,
						Phase:        agent.TurnPhaseExecutingTool,
						Detail:       toolCall.Name,
						ToolCall:     &completedToolCall,
					}
				case 4:
					generationID = c.nextStreamGenerationID()
					event = &agent.Event{
						Kind:            agent.EventKindTurn,
						TurnID:          turnID,
						GenerationID:    generationID,
						GenerationState: agent.GenerationStateStarted,
						Phase:           simStreamingPhase(reasoningParagraphs),
					}
				}
				if !c.publish(ctx, event) {
					if ctx.Err() != nil {
						c.publishTerminal(turnID, generationID, generationOpen)
					}
					return
				}
				if toolStage == 1 {
					generationOpen = false
				}
				if toolStage == 4 {
					generationOpen = true
				}
				toolStage++
				if toolStage == 5 {
					toolStage = 0
					toolCall = nil
				}
				continue
			}

			style := turnStyles[paragraphCount-paragraphsRemaining]
			chunkType, chunkPhase := simStreamingSection(reasoningParagraphs)
			chunk := c.nextChunk(style)
			if !c.publish(ctx, &agent.Event{
				Kind:         agent.EventKindTurn,
				TurnID:       turnID,
				GenerationID: generationID,
				Type:         chunkType,
				Content:      chunk,
				Phase:        chunkPhase,
			}) {
				if ctx.Err() != nil {
					c.publishTerminal(turnID, generationID, generationOpen)
				}
				return
			}
			if strings.HasSuffix(chunk, "\n\n") {
				if reasoningParagraphs > 0 {
					reasoningParagraphs--
				}
				paragraphsRemaining--
				if paragraphsRemaining > 0 && style != simStyleHeading && c.shouldEmitSimTool() {
					toolCallNumber++
					toolCall = c.nextSimToolCall(toolCallNumber)
					toolStage = 1
					continue
				}
				if paragraphsRemaining == 0 {
					completionStage = 1
					continue
				}
			}
		}
	}
}

func (c *SimAgentClient) finishActiveGeneration(generationID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.activeGenerationID == generationID {
		c.activeGenerationID = ""
		c.cancelGeneration = nil
	}
}

func (c *SimAgentClient) nextStreamGenerationID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextGeneration++
	generationID := fmt.Sprintf("sim-generation-%d", c.nextGeneration)
	c.activeGenerationID = generationID
	return generationID
}

func simStreamingSection(reasoningParagraphs int) (agent.EventType, agent.TurnPhase) {
	if reasoningParagraphs > 0 {
		return agent.EventTypeReasoning, agent.TurnPhaseStreamingReasoning
	}
	return agent.EventTypeText, agent.TurnPhaseStreamingText
}

func simStreamingPhase(reasoningParagraphs int) agent.TurnPhase {
	_, phase := simStreamingSection(reasoningParagraphs)
	return phase
}

func (c *SimAgentClient) shouldEmitSimTool() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.random.Intn(3) == 0
}

func (c *SimAgentClient) nextSimToolCall(number int) *agent.ToolCallEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	call := simToolExamples[c.random.Intn(len(simToolExamples))]
	call.CallID = fmt.Sprintf("sim-tool-%d", number)
	call.State = agent.ToolCallStateStarted
	return &call
}

func (c *SimAgentClient) publish(ctx context.Context, event *agent.Event) bool {
	c.mu.Lock()
	events := c.events
	subscriptionContext := c.subscriptionContext
	c.mu.Unlock()
	if events == nil || subscriptionContext == nil {
		return false
	}
	select {
	case events <- event:
		return true
	case <-ctx.Done():
		return false
	case <-subscriptionContext.Done():
		return false
	}
}

func (c *SimAgentClient) publishTerminal(turnID, generationID string, generationOpen bool) {
	c.mu.Lock()
	subscriptionContext := c.subscriptionContext
	events := c.events
	c.mu.Unlock()
	if subscriptionContext == nil || events == nil {
		return
	}
	select {
	case events <- &agent.Event{
		Kind:            agent.EventKindTurn,
		TurnID:          turnID,
		GenerationID:    generationIDIfOpen(generationID, generationOpen),
		GenerationState: generationStateIfOpen(generationOpen),
		Phase:           agent.TurnPhaseCanceled,
		End:             true,
	}:
	case <-subscriptionContext.Done():
	}
}

func generationIDIfOpen(generationID string, generationOpen bool) string {
	if !generationOpen {
		return ""
	}
	return generationID
}

func generationStateIfOpen(generationOpen bool) agent.GenerationState {
	if !generationOpen {
		return ""
	}
	return agent.GenerationStateCanceled
}

// nextChunk returns the next streamed word of the turn. The current paragraph
// is generated whole (words plus markdown plan) and then streamed one chunk
// at a time, like tokens from a real model.
func (c *SimAgentClient) nextChunk(style simParagraphStyle) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.simParagraphIndex >= len(c.simParagraphChunks) {
		c.buildSimParagraph(style)
	}
	chunk := c.simParagraphChunks[c.simParagraphIndex]
	c.simParagraphIndex++
	return chunk
}

func (c *SimAgentClient) buildSimParagraph(style simParagraphStyle) {
	chinese := c.traditionalChineseParagraph
	if style == simStyleHorizontalRule {
		c.simParagraph = simParagraphPlan{style: style}
		c.simParagraphChunks = []string{"---\n\n"}
		c.simParagraphIndex = 0
		return
	}
	if style == simStyleCodeBlock {
		c.buildSimCodeBlock(chinese)
		return
	}
	if style == simStyleHeading {
		c.buildSimHeading(chinese)
		return
	}
	if style == simStyleTable {
		c.buildSimTable(chinese)
		return
	}
	totalWords := minimumSimParagraphWords + c.random.Intn(maximumSimParagraphWords-minimumSimParagraphWords+1)

	var itemSizes []int
	listWords := 0
	if style == simStyleOrderedList || style == simStyleUnorderedList {
		itemCount := minimumSimListItems + c.random.Intn(maximumSimListItems-minimumSimListItems+1)
		for range itemCount {
			size := 1 + c.random.Intn(3)
			itemSizes = append(itemSizes, size)
			listWords += size
		}
	}
	proseWords := totalWords - listWords

	nextWord := func() string {
		if chinese {
			return defaultSimTraditionalChineseWords[c.random.Intn(len(defaultSimTraditionalChineseWords))]
		}
		return c.config.Words[c.random.Intn(len(c.config.Words))]
	}
	plan := simParagraphPlan{style: style, proseWords: proseWords, itemSizes: itemSizes}
	for range proseWords {
		plan.words = append(plan.words, nextWord())
	}
	for _, size := range itemSizes {
		for range size {
			plan.words = append(plan.words, nextWord())
		}
	}
	plan.sections = c.placeSimSections(style, proseWords, !chinese)
	for _, section := range plan.sections {
		if section.kind == simSectionCode {
			plan.words[section.start] = defaultSimCodeWords[c.random.Intn(len(defaultSimCodeWords))]
		}
	}
	c.traditionalChineseParagraph = !chinese

	chunks := make([]string, 0, len(plan.words))
	for index, word := range plan.words {
		var chunk string
		if index < plan.proseWords {
			for _, section := range plan.sections {
				if section.start == index {
					chunk += section.marker()
				}
			}
			chunk += word
			for _, section := range plan.sections {
				if section.end == index {
					chunk += section.marker()
				}
			}
		} else {
			offset := index - plan.proseWords
			for item, size := range plan.itemSizes {
				if offset < size {
					if offset == 0 {
						if style == simStyleOrderedList {
							chunk += strconv.Itoa(item+1) + ". "
						} else {
							chunk += "- "
						}
					}
					break
				}
				offset -= size
			}
			chunk += word
		}

		switch {
		case index == len(plan.words)-1:
			chunk = strings.TrimRight(chunk, " ")
			if index < plan.proseWords {
				if chinese {
					chunk += "。"
				} else {
					chunk += "."
				}
			}
			chunks = append(chunks, chunk+"\n\n")
		case c.isSimListItemEnd(plan, index):
			chunks = append(chunks, chunk+"\n")
		case index == plan.proseWords-1 && len(plan.itemSizes) > 0:
			chunks = append(chunks, chunk+"\n")
		case index >= plan.proseWords:
			chunks = append(chunks, chunk+" ")
		case chinese:
			if c.random.Intn(10) == 0 {
				chunks = append(chunks, chunk+"，")
			} else {
				chunks = append(chunks, chunk)
			}
		default:
			if c.random.Intn(10) == 0 {
				chunks = append(chunks, chunk+", ")
			} else {
				chunks = append(chunks, chunk+" ")
			}
		}
	}
	c.simParagraph = plan
	c.simParagraphChunks = chunks
	c.simParagraphIndex = 0
}

// buildSimCodeBlock builds a fenced code block paragraph. Content is English
// code even on Chinese turns, like real model output; the language toggle keeps
// the surrounding prose alternating.
func (c *SimAgentClient) buildSimCodeBlock(chinese bool) {
	lang := simCodeBlockLanguages[c.random.Intn(len(simCodeBlockLanguages))]
	lineCount := minimumSimCodeLines + c.random.Intn(maximumSimCodeLines-minimumSimCodeLines+1)
	lines := make([]string, lineCount)
	for index := range lines {
		lines[index] = simCodeBlockLines[c.random.Intn(len(simCodeBlockLines))]
	}
	c.traditionalChineseParagraph = !chinese
	chunks := make([]string, 0, lineCount+2)
	chunks = append(chunks, "```"+lang+"\n")
	for _, line := range lines {
		chunks = append(chunks, line+"\n")
	}
	chunks = append(chunks, "```\n\n")
	c.simParagraph = simParagraphPlan{style: simStyleCodeBlock, lang: lang, lines: lines}
	c.simParagraphChunks = chunks
	c.simParagraphIndex = 0
}

var simHeadingTitlesEN = []string{
	"Architecture Overview",
	"Streaming Pipeline `nextChunk`",
	"Latency & Throughput Summary",
	"Configuration Notes",
	"Verification Plan for **TUI**",
	"Edge Cases and Fallbacks",
	"Component Layout",
	"Performance Breakdown",
}

var simHeadingTitlesZH = []string{
	"系統架構總覽",
	"串流處理流程 `nextChunk`",
	"效能與延遲摘要",
	"設定與邊界條件",
	"元件排版與 **TUI** 驗證",
	"測試結果與觀察",
}

func (c *SimAgentClient) buildSimHeading(chinese bool) {
	level := 1 + c.random.Intn(4) // # .. ####
	var title string
	if chinese {
		title = simHeadingTitlesZH[c.random.Intn(len(simHeadingTitlesZH))]
	} else {
		title = simHeadingTitlesEN[c.random.Intn(len(simHeadingTitlesEN))]
	}
	line := strings.Repeat("#", level) + " " + title
	words := strings.Fields(line)
	chunks := make([]string, 0, len(words))
	for i, w := range words {
		if i == len(words)-1 {
			chunks = append(chunks, w+"\n\n")
		} else {
			chunks = append(chunks, w+" ")
		}
	}
	c.simParagraph = simParagraphPlan{style: simStyleHeading, words: words, lines: []string{line}}
	c.simParagraphChunks = chunks
	c.simParagraphIndex = 0
}

type simTableTemplate struct {
	headers    []string
	alignments []string
	rows       [][]string
}

var simTableTemplates = []simTableTemplate{
	// Compact 3-column table
	{
		headers:    []string{"Component", "Status", "Latency"},
		alignments: []string{":---", ":---:", "---:"},
		rows: [][]string{
			{"`renderer`", "**ready**", "4ms"},
			{"`outputbox`", "**ready**", "6ms"},
			{"`viewport`", "active", "2ms"},
			{"`modal`", "**ready**", "3ms"},
		},
	},
	// Compact 4-column table
	{
		headers:    []string{"Stage", "Owner", "Items", "Duration"},
		alignments: []string{":---", ":---", "---:", "---:"},
		rows: [][]string{
			{"Parse markdown", "`transcript_markdown`", "12", "1.4ms"},
			{"Wrap ANSI lines", "`transcript_renderer`", "48", "2.1ms"},
			{"Hit-test spans", "`outputbox`", "8", "0.3ms"},
			{"Render overlay", "`table_modal`", "1", "0.8ms"},
		},
	},
	// Wide 6-column table (triggers right-edge clipping at typical 80-100 col widths)
	{
		headers:    []string{"Service", "Environment", "Region", "P50 Latency", "P99 Latency", "Notes"},
		alignments: []string{":---", ":---:", ":---", "---:", "---:", ":---"},
		rows: [][]string{
			{"`api-gateway`", "**prod**", "us-east-1", "11ms", "74ms", "Primary ingress with TLS termination"},
			{"`auth-service`", "**prod**", "us-west-2", "8ms", "42ms", "JWT verification and session cache"},
			{"`billing-worker`", "staging", "eu-west-1", "24ms", "138ms", "Batch invoice reconciliation queue"},
			{"`search-indexer`", "**prod**", "ap-east-1", "16ms", "95ms", "Incremental shard compaction active"},
			{"`telemetry-sink`", "canary", "eu-central-1", "19ms", "112ms", "High-cardinality span ingestion"},
		},
	},
	// Wide 5-column table with Traditional Chinese + code cells
	{
		headers:    []string{"模組名稱", "負責檔案", "狀態", "測試數", "備註說明"},
		alignments: []string{":---", ":---", ":---:", "---:", ":---"},
		rows: [][]string{
			{"標題解析", "`transcript_markdown.go`", "**完成**", "14", "支援 ATX H1–H6 與行內樣式"},
			{"表格排版", "`transcript_markdown.go`", "**完成**", "18", "支援對齊、截斷提示與選取高亮"},
			{"視窗捲動", "`table_modal_model.go`", "**完成**", "12", "支援雙向捲動與固定標題列"},
			{"模擬串流", "`sim_agent_client.go`", "進行中", "9", "固定種子測試與混合寬窄表格"},
		},
	},
}

func (c *SimAgentClient) buildSimTable(chinese bool) {
	tmpl := simTableTemplates[c.random.Intn(len(simTableTemplates))]
	// Always emit at least 3 data rows.
	rowCount := 3
	if len(tmpl.rows) > 3 {
		rowCount = 3 + c.random.Intn(len(tmpl.rows)-3+1)
	}
	c.traditionalChineseParagraph = !chinese
	formatRow := func(cells []string) string {
		return "| " + strings.Join(cells, " | ") + " |"
	}
	lines := make([]string, 0, 2+rowCount)
	lines = append(lines, formatRow(tmpl.headers))
	lines = append(lines, formatRow(tmpl.alignments))
	for i := 0; i < rowCount; i++ {
		lines = append(lines, formatRow(tmpl.rows[i]))
	}
	chunks := make([]string, len(lines))
	for i, line := range lines {
		if i == len(lines)-1 {
			chunks[i] = line + "\n\n"
		} else {
			chunks[i] = line + "\n"
		}
	}
	c.simParagraph = simParagraphPlan{style: simStyleTable, lines: lines}
	c.simParagraphChunks = chunks
	c.simParagraphIndex = 0
}

func (c *SimAgentClient) isSimListItemEnd(plan simParagraphPlan, index int) bool {
	if index < plan.proseWords {
		return false
	}
	offset := index - plan.proseWords
	for _, size := range plan.itemSizes {
		if offset < size {
			return offset == size-1
		}
		offset -= size
	}
	return false
}

func (c *SimAgentClient) placeSimSections(style simParagraphStyle, proseWords int, allowCode bool) []simSection {
	boldCount := 0
	italicCount := 0
	switch style {
	case simStyleBold:
		boldCount = 1 + c.random.Intn(2)
	case simStyleItalic:
		italicCount = 1 + c.random.Intn(2)
	case simStyleBoldItalic:
		boldCount = 1 + c.random.Intn(2)
		italicCount = 1 + c.random.Intn(2)
	}
	var sections []simSection
	for range boldCount {
		sections = c.placeSimSection(sections, simSectionBold, minimumSimInlineSectionWords, maximumSimInlineSectionWords, proseWords)
	}
	for range italicCount {
		sections = c.placeSimSection(sections, simSectionItalic, minimumSimInlineSectionWords, maximumSimInlineSectionWords, proseWords)
	}
	if allowCode {
		for range c.random.Intn(maximumSimCodeSpans + 1) {
			sections = c.placeSimSection(sections, simSectionCode, 1, 1, proseWords)
		}
	}
	return sections
}

func (c *SimAgentClient) placeSimSection(sections []simSection, kind simSectionKind, minLength, maxLength, proseWords int) []simSection {
	var candidates []simSection
	for start := 0; start < proseWords; start++ {
		for length := minLength; length <= maxLength; length++ {
			end := start + length - 1
			if end >= proseWords {
				break
			}
			section := simSection{kind: kind, start: start, end: end}
			fits := true
			for _, existing := range sections {
				if !simSectionsCompatible(existing, section) {
					fits = false
					break
				}
			}
			if fits {
				candidates = append(candidates, section)
			}
		}
	}
	if len(candidates) == 0 {
		return sections
	}
	return append(sections, candidates[c.random.Intn(len(candidates))])
}

// planTurnStyles returns the per-paragraph styles for a turn and the count of
// leading thinking paragraphs. The answer is planned first, truncated to the
// turn, and thinking fills the rest. Headings are weighted toward the start of
// blocks and are never placed as the last paragraph of either section.
func (c *SimAgentClient) planTurnStyles(paragraphCount int) ([]simParagraphStyle, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	answerStyles := c.planAnswerStylesLocked()
	if len(answerStyles) > paragraphCount {
		answerStyles = answerStyles[:paragraphCount]
	}
	if len(answerStyles) > 0 && answerStyles[len(answerStyles)-1] == simStyleHeading {
		answerStyles[len(answerStyles)-1] = simAnswerProseStyles[c.random.Intn(len(simAnswerProseStyles))]
	}
	thinkingParagraphs := paragraphCount - len(answerStyles)
	styles := make([]simParagraphStyle, paragraphCount)
	for index := range styles {
		if index < thinkingParagraphs {
			isLastThinking := index == thinkingParagraphs-1
			prevHeading := index > 0 && styles[index-1] == simStyleHeading
			switch {
			case isLastThinking || prevHeading:
				styles[index] = simThinkingNonHeadingStyles[c.random.Intn(len(simThinkingNonHeadingStyles))]
			case index == 0 && c.random.Intn(2) == 0:
				styles[index] = simStyleHeading
			default:
				styles[index] = simThinkingStyles[c.random.Intn(len(simThinkingStyles))]
			}
			continue
		}
		styles[index] = answerStyles[index-thinkingParagraphs]
	}
	return styles, thinkingParagraphs
}

// planAnswerStylesLocked plans an optional opening heading, opening prose,
// optional ruler (optionally followed by a heading), optional code block or
// table, then a closing list. Caller holds c.mu.
func (c *SimAgentClient) planAnswerStylesLocked() []simParagraphStyle {
	styles := make([]simParagraphStyle, 0, 5)
	if c.random.Intn(5) < 3 {
		styles = append(styles, simStyleHeading)
	}
	styles = append(styles, simAnswerProseStyles[c.random.Intn(len(simAnswerProseStyles))])
	horizontalRule := c.random.Intn(4) == 0
	if horizontalRule {
		styles = append(styles, simStyleHorizontalRule)
		if c.random.Intn(2) == 0 {
			styles = append(styles, simStyleHeading)
		}
	}
	switch c.random.Intn(3) {
	case 0:
		styles = append(styles, simStyleTable)
	case 1:
		styles = append(styles, simStyleCodeBlock)
	}
	if c.random.Intn(2) == 0 {
		styles = append(styles, simStyleOrderedList)
	} else {
		styles = append(styles, simStyleUnorderedList)
	}
	return styles
}

func (c *SimAgentClient) cancelSubscriptionAndWait() {
	c.mu.Lock()
	if c.subscriptionClosed {
		done := c.subscriptionDone
		c.mu.Unlock()
		if done != nil {
			<-done
		}
		return
	}
	c.subscriptionClosed = true
	cancelSubscription := c.cancelSubscription
	cancelGeneration := c.cancelGeneration
	c.mu.Unlock()
	if cancelGeneration != nil {
		cancelGeneration()
	}
	if cancelSubscription != nil {
		cancelSubscription()
	}
	c.workers.Wait()
	c.mu.Lock()
	if c.events != nil {
		close(c.events)
	}
	close(c.subscriptionDone)
	c.mu.Unlock()
}
