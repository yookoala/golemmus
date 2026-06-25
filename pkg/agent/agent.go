package agent

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"os"
	"sync"

	"github.com/tmc/langchaingo/llms"
)

type Config struct {
	OpenaiApiKey string
	OpenaiApiUrl string
}

type Agent struct {
	ctx       context.Context
	config    *Config
	logger    *slog.Logger
	sysPrompt string
	chInput   chan *Comm
	chOutput  chan *Comm
	chDone    chan int

	// ioLock is the RWMutex used to synchronize access to the
	// ioLock of LLM outputs.
	ioLock *sync.RWMutex
}

type CommType int

const (
	CommTypeText CommType = iota
	CommTypeToolCall
)

type Comm struct {
	Content string
	Type    CommType
	End     bool
}

// NewAgent creates a new Agent instance with the provided context, configuration,
// and logger.
func NewAgent(ctx context.Context, config *Config, logger *slog.Logger) *Agent {
	return &Agent{
		ctx:       ctx,
		config:    config,
		logger:    logger,
		sysPrompt: "You are a helpful assistant.",
		chInput:   make(chan *Comm),
		chOutput:  make(chan *Comm),
		chDone:    make(chan int),
		ioLock:    new(sync.RWMutex),
	}
}

// SetSystemPrompt sets the system prompt for the agent, which is used to
// guide the behavior of the LLM for the agent.
func (a *Agent) SetSystemPrompt(prompt string) {
	a.sysPrompt = prompt
}

// ProxyLoop is the main loop for the agent to pass user input to the LLM and
// pass responses from the LLM back to the user.
func (a *Agent) ProxyLoop() {
	ctx, c, l := a.ctx, a.config, a.logger
	llm := NewCustomOpenAILLM(c.OpenaiApiKey, c.OpenaiApiUrl, "gpt-4o")

	// Send the system prompt as the first message to the LLM.
	messages := []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, a.sysPrompt),
	}

	// The main loop for passing user input to the LLM and
	// pass responses from the LLM to the user.
	for {
		select {
		case <-a.chDone:
			return
		case i := <-a.chInput:
			messages = append(messages, llms.TextParts(llms.ChatMessageTypeHuman, i.Content))

			// Create a variable to capture the full response over time
			var fullResponse string

			// Call GenerateContent with the streaming function option
			_, err := llm.GenerateContent(ctx, messages, llms.WithStreamingFunc(
				func(ctx context.Context, chunk []byte) error {
					text := string(chunk)
					fullResponse += text

					// Determine the content type from the context
					contentType, _ := ctx.Value(StreamContextKey).(StreamContentType)

					var commType CommType
					if contentType == StreamContentTypeToolCall {
						commType = CommTypeToolCall
					} else {
						commType = CommTypeText
					}

					// Send chunk to the output channel with the proper type
					a.chOutput <- &Comm{
						Content: text,
						Type:    commType,
					}
					return nil
				},
			))

			if err != nil {
				l.Error(err.Error())
				continue
			}

			// Continue storing the complete response in messages as normal
			messages = append(messages, llms.TextParts(llms.ChatMessageTypeAI, fullResponse))

			// Tell the input/output loop that we are done with this response
			a.chOutput <- &Comm{End: true}
		}
	}
}

// IOLoop handles user input and output, allowing the user to interact with the agent
// in the terminal interface.
func (a *Agent) IOLoop() {
	l := a.logger
	fmt.Println("Enter your message (type 'exit' or 'quit' to quit):")
	scanner := bufio.NewScanner(os.Stdin)
	for {
		select {
		case <-a.chDone:
			return
		case o := <-a.chOutput:
			fmt.Print(o.Content)
			if o.End {
				// Only unlock after the full output has been printed
				// to avoid interleaving with user input.
				fmt.Println()
				a.ioLock.Unlock()
			}
		default:
			if a.ioLock.TryLock() {
				fmt.Print("> ")
				if !scanner.Scan() {
					break
				}
				err := scanner.Err()
				if err != nil {
					l.Error(err.Error())
					break
				}

				text := scanner.Text()
				if text == "exit" || text == "quit" {
					break
				}
				if text == "" {
					continue
				}
				a.chInput <- &Comm{Content: text}
			}
		}
	}
}

// Run starts the agent's main loop, allowing it to interact with the user and
// generate responses using the OpenAI API.
func (a *Agent) Run() error {
	// LLM interaction loop
	go a.ProxyLoop()

	// User input/output loop
	go a.IOLoop()

	// Block until the agent is done, allowing the user to exit gracefully.
	<-a.chDone
	return nil
}

func (a *Agent) Exit() error {
	close(a.chDone)
	return nil
}
