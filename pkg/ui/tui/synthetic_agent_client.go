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
	DefaultSyntheticSeed           int64 = 20261008
	DefaultSyntheticInterval             = 25 * time.Millisecond
	DefaultSyntheticMinParagraphs        = 10
	DefaultSyntheticMaxParagraphs        = 20
	minimumSyntheticParagraphWords       = 24
	maximumSyntheticParagraphWords       = 40
)

var defaultSyntheticWords = []string{
	"amber", "birch", "cobalt", "delta", "ember", "fjord", "garden",
	"harbor", "island", "juniper", "kinetic", "lantern", "meadow", "north",
	"orbit", "prairie", "quartz", "river", "signal", "timber", "upland",
	"violet", "willow", "xenon", "yellow", "zephyr",
	"01234567890123456789012345678901234567890123456789012345678901234567890123456789",
	"\x1b[31mcontrol\x1b[0m",
}

var defaultSyntheticTraditionalChineseWords = []string{
	"終端畫面", "持續更新", "隨機段落", "穩定輸出", "測試介面", "保持捲動",
	"完整文字", "畫面寬度", "快速回應", "清楚閱讀", "保留位置", "重新排版",
	"繁體中文", "隨機種子", "文字串流", "狀態列", "段落切換", "方便驗證",
	"流暢顯示", "長篇內容", "寬字元", "視窗大小", "複製文字", "持續追蹤",
	"鍵盤操作", "輸出內容", "畫面更新", "段落結尾", "使用者體驗", "執行測試",
}

var syntheticToolExamples = []agent.ToolCallEvent{
	{
		Name:      "search",
		Arguments: `{"query":"terminal layout"}`,
		Intent:    "Search synthetic notes for terminal layout",
		Result:    "Found three synthetic notes about terminal layout.",
	},
	{
		Name:      "read_file",
		Arguments: `{"path":"sample.txt"}`,
		Intent:    "Read the synthetic sample file",
		Result:    "Synthetic sample content for output rendering.",
	},
	{
		Name:      "list_directory",
		Arguments: `{"path":"./examples"}`,
		Intent:    "List the synthetic examples directory",
		Result:    "sample.txt\nnotes.md\n",
	},
}

// SyntheticAgentConfig controls a reproducible stream used to exercise the TUI.
type SyntheticAgentConfig struct {
	Seed          int64
	Interval      time.Duration
	MinParagraphs int
	MaxParagraphs int
	Words         []string

	// ticks is a test seam. A nil channel uses a real ticker.
	ticks <-chan time.Time
}

// SyntheticAgentClient produces ordinary agent events without an AI provider.
type SyntheticAgentClient struct {
	mu sync.Mutex

	config SyntheticAgentConfig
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

func NewSyntheticAgentClient(config SyntheticAgentConfig) *SyntheticAgentClient {
	if config.Seed == 0 {
		config.Seed = DefaultSyntheticSeed
	}
	if config.Interval <= 0 {
		config.Interval = DefaultSyntheticInterval
	}
	if config.MinParagraphs <= 0 {
		config.MinParagraphs = DefaultSyntheticMinParagraphs
	}
	if config.MaxParagraphs <= 0 {
		config.MaxParagraphs = DefaultSyntheticMaxParagraphs
	}
	if config.MaxParagraphs < config.MinParagraphs {
		config.MaxParagraphs = config.MinParagraphs
	}
	if len(config.Words) == 0 {
		config.Words = append([]string(nil), defaultSyntheticWords...)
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
		words = append(words, defaultSyntheticWords...)
	}
	config.Words = words
	random := rand.New(rand.NewSource(config.Seed))
	return &SyntheticAgentClient{
		config:                      config,
		random:                      random,
		traditionalChineseParagraph: random.Intn(2) == 1,
	}
}

func (c *SyntheticAgentClient) Subscribe() (<-chan *agent.Event, func()) {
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

func (c *SyntheticAgentClient) Send(request *agent.Request) error {
	if request == nil {
		return errors.New("synthetic agent requires a request")
	}
	if request.Kind == agent.RequestKindCommand {
		return errors.New("commands are unavailable in synthetic stream mode")
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.events == nil || c.subscriptionClosed {
		return errors.New("synthetic agent is not subscribed")
	}
	if c.cancelGeneration != nil {
		return errors.New("synthetic agent is already streaming")
	}
	turnID := request.TurnID
	if turnID == "" {
		return errors.New("synthetic agent request has no turn ID")
	}
	paragraphCount := c.config.MinParagraphs + c.random.Intn(c.config.MaxParagraphs-c.config.MinParagraphs+1)
	c.nextGeneration++
	generationID := fmt.Sprintf("synthetic-generation-%d", c.nextGeneration)
	generationContext, cancelGeneration := context.WithCancel(c.subscriptionContext)
	c.activeGenerationID = generationID
	c.cancelGeneration = cancelGeneration
	c.workers.Add(1)
	go c.stream(generationContext, turnID, generationID, paragraphCount)
	return nil
}

func (c *SyntheticAgentClient) Terminate() {
	c.mu.Lock()
	cancel := c.cancelGeneration
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (c *SyntheticAgentClient) stream(ctx context.Context, turnID, generationID string, paragraphCount int) {
	defer c.workers.Done()
	defer func() {
		c.mu.Lock()
		if c.activeGenerationID == generationID {
			c.activeGenerationID = ""
			c.cancelGeneration = nil
		}
		c.mu.Unlock()
	}()

	if !c.publish(c.subscriptionContext, &agent.Event{
		Kind:            agent.EventKindTurn,
		TurnID:          turnID,
		GenerationID:    generationID,
		GenerationState: agent.GenerationStateStarted,
		Phase:           agent.TurnPhaseStreamingText,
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
						Phase:           agent.TurnPhaseStreamingText,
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
			if !c.publish(ctx, &agent.Event{
				Kind:         agent.EventKindTurn,
				TurnID:       turnID,
				GenerationID: generationID,
				Type:         agent.EventTypeText,
				Content:      chunk,
				Phase:        agent.TurnPhaseStreamingText,
			}) {
				if ctx.Err() != nil {
					c.publishTerminal(turnID, generationID, generationOpen)
				}
				return
			}
			if strings.HasSuffix(chunk, "\n\n") {
				paragraphsRemaining--
				if paragraphsRemaining > 0 && c.shouldEmitSyntheticTool() {
					toolCallNumber++
					toolCall = c.nextSyntheticToolCall(toolCallNumber)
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

func (c *SyntheticAgentClient) finishActiveGeneration(generationID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.activeGenerationID == generationID {
		c.activeGenerationID = ""
		c.cancelGeneration = nil
	}
}

func (c *SyntheticAgentClient) nextStreamGenerationID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextGeneration++
	generationID := fmt.Sprintf("synthetic-generation-%d", c.nextGeneration)
	c.activeGenerationID = generationID
	return generationID
}

func (c *SyntheticAgentClient) shouldEmitSyntheticTool() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.random.Intn(3) == 0
}

func (c *SyntheticAgentClient) nextSyntheticToolCall(number int) *agent.ToolCallEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	call := syntheticToolExamples[c.random.Intn(len(syntheticToolExamples))]
	call.CallID = fmt.Sprintf("synthetic-tool-%d", number)
	call.State = agent.ToolCallStateStarted
	return &call
}

func (c *SyntheticAgentClient) publish(ctx context.Context, event *agent.Event) bool {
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

func (c *SyntheticAgentClient) publishTerminal(turnID, generationID string, generationOpen bool) {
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

func (c *SyntheticAgentClient) nextChunk() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.paragraphWordsRemaining == 0 {
		c.paragraphWordsRemaining = minimumSyntheticParagraphWords + c.random.Intn(maximumSyntheticParagraphWords-minimumSyntheticParagraphWords+1)
	}

	var chunk string
	if c.traditionalChineseParagraph {
		chunk = defaultSyntheticTraditionalChineseWords[c.random.Intn(len(defaultSyntheticTraditionalChineseWords))]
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

func (c *SyntheticAgentClient) cancelSubscriptionAndWait() {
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
