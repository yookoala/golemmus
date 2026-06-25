package main

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"os"

	"github.com/joho/godotenv"
	"github.com/tmc/langchaingo/llms"
	"github.com/tmc/langchaingo/llms/openai"
)

type Config struct {
	OpenaiApiKey string
	OpenaiApiUrl string
}

func main() {
	l := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(l)

	err := godotenv.Load()
	if err != nil {
		l.Error("Error loading .env file")
		os.Exit(1)
	}

	c := new(Config)
	c.OpenaiApiKey = os.Getenv("OPENAI_API_KEY")
	c.OpenaiApiUrl = os.Getenv("OPENAI_API_URL")
	if c.OpenaiApiUrl == "" {
		c.OpenaiApiUrl = "https://api.openai.com/v1"
	}

	ctx := context.Background()
	llm, err := openai.New(
		openai.WithToken(c.OpenaiApiKey),
		openai.WithBaseURL(c.OpenaiApiUrl),
	)
	if err != nil {
		l.Error(err.Error())
		os.Exit(1)
	}

	messages := []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, "You are a helpful assistant."),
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
}
