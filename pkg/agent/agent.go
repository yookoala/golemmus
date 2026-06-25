package agent

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"os"

	"github.com/tmc/langchaingo/llms"
	"github.com/tmc/langchaingo/llms/openai"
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
}

// NewAgent creates a new Agent instance with the provided context, configuration,
// and logger.
func NewAgent(ctx context.Context, config *Config, logger *slog.Logger) *Agent {
	return &Agent{
		ctx:       ctx,
		config:    config,
		logger:    logger,
		sysPrompt: "You are a helpful assistant.",
	}
}

// Run starts the agent's main loop, allowing it to interact with the user and
// generate responses using the OpenAI API.
func (a *Agent) Run() error {
	ctx, c, l := a.ctx, a.config, a.logger
	llm, err := openai.New(
		openai.WithToken(c.OpenaiApiKey),
		openai.WithBaseURL(c.OpenaiApiUrl),
	)
	if err != nil {
		l.Error(err.Error())
		os.Exit(1)
	}

	messages := []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, a.sysPrompt),
	}

	fmt.Println("Enter your message (type 'exit' or 'quit' to quit):")
	scanner := bufio.NewScanner(os.Stdin)
	for {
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

		messages = append(messages, llms.TextParts(llms.ChatMessageTypeHuman, text))

		completion, err := llm.GenerateContent(ctx, messages)
		if err != nil {
			l.Error(err.Error())
			continue
		}

		response := completion.Choices[0].Content
		fmt.Println(response)

		messages = append(messages, llms.TextParts(llms.ChatMessageTypeAI, response))
	}

	return nil
}
