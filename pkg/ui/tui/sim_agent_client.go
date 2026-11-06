package tui

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
)

const (
	DefaultSimSeed           int64 = 20261008
	DefaultSimInterval             = 25 * time.Millisecond
	DefaultSimMinParagraphs        = 10
	DefaultSimMaxParagraphs        = 20
	minimumSimParagraphWords       = 24
	maximumSimParagraphWords       = 40
)

var defaultSimWords = []string{
	"amber", "birch", "cobalt", "delta", "ember", "fjord", "garden",
	"harbor", "island", "juniper", "kinetic", "lantern", "meadow", "north",
	"orbit", "prairie", "quartz", "river", "signal", "timber", "upland",
	"violet", "willow", "xenon", "yellow", "zephyr",
	"01234567890123456789012345678901234567890123456789012345678901234567890123456789",
	"\x1b[31mcontrol\x1b[0m",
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

	// ticks is a test seam. A nil channel uses a real ticker.
	ticks <-chan time.Time
}

// SimAgentClient produces ordinary agent events for a simulation without an AI provider.
type SimAgentClient struct {
	mu sync.Mutex

	config SimAgentConfig
	random *rand.Rand

	events              chan *agent.Event
	subscriptionContext context.Context
	cancelSubscription  context.CancelFunc
	subscriptionClosed  bool
	subscriptionDone    chan struct{}

	activeGenerationID string
	cancelGeneration   context.CancelFunc
	nextGeneration     uint64

	traditionalChineseParagraph bool
	paragraphWordsRemaining     int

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
	return &SimAgentClient{
		config:                      config,
		random:                      random,
		traditionalChineseParagraph: random.Intn(2) == 1,
	}
}

func (c *SimAgentClient) Subscribe() (<-chan *agent.Event, func()) {
	c.mu.Lock()
	if c.events != nil {
		events := c.events
		c.mu.Unlock()
		return events, c.cancelSubscriptionAndWait
	}
	c.subscriptionContext, c.cancelSubscription = context.WithCancel(context.Background())
	c.events = make(chan *agent.Event)
	c.subscriptionDone = make(chan struct{})
	events := c.events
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
	textParagraphs := 2 + c.random.Intn(2)
	if textParagraphs > paragraphCount-1 {
		textParagraphs = paragraphCount - 1
	}
	if textParagraphs < 1 {
		textParagraphs = 1
	}
	c.nextGeneration++
	generationID := fmt.Sprintf("sim-generation-%d", c.nextGeneration)
	generationContext, cancelGeneration := context.WithCancel(c.subscriptionContext)
	c.activeGenerationID = generationID
	c.cancelGeneration = cancelGeneration
	c.workers.Add(1)
	go c.stream(generationContext, turnID, generationID, paragraphCount, textParagraphs)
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

func (c *SimAgentClient) stream(ctx context.Context, turnID, generationID string, paragraphCount, textParagraphs int) {
	defer c.workers.Done()
	defer func() {
		c.mu.Lock()
		if c.activeGenerationID == generationID {
			c.activeGenerationID = ""
			c.cancelGeneration = nil
		}
		c.mu.Unlock()
	}()

	reasoningParagraphs := paragraphCount - textParagraphs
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

			chunk := c.nextChunk()
			chunkType, chunkPhase := simStreamingSection(reasoningParagraphs)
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
				if paragraphsRemaining > 0 && c.shouldEmitSimTool() {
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

func (c *SimAgentClient) nextChunk() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.paragraphWordsRemaining == 0 {
		c.paragraphWordsRemaining = minimumSimParagraphWords + c.random.Intn(maximumSimParagraphWords-minimumSimParagraphWords+1)
	}

	var chunk string
	if c.traditionalChineseParagraph {
		chunk = defaultSimTraditionalChineseWords[c.random.Intn(len(defaultSimTraditionalChineseWords))]
	} else {
		chunk = c.config.Words[c.random.Intn(len(c.config.Words))]
	}
	c.paragraphWordsRemaining--
	if c.paragraphWordsRemaining == 0 {
		if c.traditionalChineseParagraph {
			chunk += "。"
		} else {
			chunk = strings.TrimRight(chunk, " ") + "."
		}
		c.traditionalChineseParagraph = !c.traditionalChineseParagraph
		return chunk + "\n\n"
	}
	if c.traditionalChineseParagraph {
		if c.random.Intn(10) == 0 {
			return chunk + "，"
		}
		return chunk
	}
	if c.random.Intn(10) == 0 {
		return chunk + ", "
	}
	return chunk + " "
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
