package main

import (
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
	prompt := "What would be a good company name for a company that makes colorful socks?"
	completion, err := llms.GenerateFromSinglePrompt(ctx, llm, prompt)
	if err != nil {
		l.Error(err.Error())
		os.Exit(1)
	}
	fmt.Println(completion)
}
