package main

import (
	"context"
	"log/slog"
	"os"

	"github.com/joho/godotenv"
	"github.com/yookoala/golemmings/pkg/agent"
)

func main() {
	l := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(l)

	err := godotenv.Load()
	if err != nil {
		l.Error("Error loading .env file")
		os.Exit(1)
	}

	c := new(agent.Config)
	c.OpenaiApiKey = os.Getenv("OPENAI_API_KEY")
	c.OpenaiApiUrl = os.Getenv("OPENAI_API_URL")
	if c.OpenaiApiUrl == "" {
		c.OpenaiApiUrl = "https://api.openai.com/v1"
	}

	ctx := context.Background()

	// Create a new agent with the provided configuration and logger
	a := agent.NewAgent(
		agent.WithContext(ctx),
		agent.WithConfig(c),
		agent.WithLogger(l),
	)
	err = a.Run()
	if err != nil {
		l.Error(err.Error())
		os.Exit(1)
	}
}
