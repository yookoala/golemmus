package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	"github.com/chzyer/readline"
	"github.com/joho/godotenv"
	"github.com/yookoala/golemmus/pkg/agent"
)

func main() {
	l := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(l)

	err := godotenv.Load()
	if err != nil {
		l.Error("Error loading .env file")
		os.Exit(1)
	}

	// Gather agent environment:
	// $HOME/.config/golemmus/skills
	// $PWD/skills
	skills, err := agent.ListSkills(
		os.ExpandEnv("$HOME/.agents/skills"),
		os.ExpandEnv("$HOME/.config/golemmus/skills"),
		"skills",
	)
	if err != nil {
		l.Error("Error listing skills", "error", err)
		os.Exit(1)
	}

	c := new(agent.Config)
	c.OpenaiApiKey = os.Getenv("OPENAI_API_KEY")
	c.OpenaiApiUrl = os.Getenv("OPENAI_API_URL")
	c.ModelString = os.Getenv("OPENAI_MODEL")
	if c.OpenaiApiUrl == "" {
		c.OpenaiApiUrl = "https://api.openai.com/v1"
	}
	if c.ModelString == "" {
		c.ModelString = "gpt-4o"
	}

	ctx := context.Background()

	opts := []agent.AgentOption{
		agent.WithContext(ctx),
		agent.WithConfig(c),
		agent.WithLogger(l),
		agent.WithSkills(skills),
	}

	// If an argument is provided, use it as the first message to the agent.
	firstMessage := ""
	if len(os.Args) > 1 {
		firstMessage = os.Args[1]
	}

	// Create a new agent with the provided configuration and logger
	a := agent.NewAgent(opts...)
	go a.Run()

	// Run terminal against the agent.
	runTerminal(a, l, firstMessage)
}

func runTerminal(a *agent.Agent, l *slog.Logger, firstMsg string) {
	defer a.Exit()
	fmt.Println("Enter your message (type 'exit' or 'quit' to quit):")

	rl, err := readline.New("> ")
	if err != nil {
		l.Error(err.Error())
		os.Exit(1)
	}
	defer rl.Close()

	prevType, prevHasOutput := agent.EventTypeNeutral, false

	// Main loop
	for {
		// Get request
		var text string
		var err error

		if firstMsg != "" {
			text = firstMsg
			fmt.Printf("> %s\n\n", firstMsg)
			firstMsg = "" // Clear firstMsg after sending it once
			a.Send(&agent.Request{Content: text})
		} else {
			text, err = rl.Readline()
			if err != nil {
				l.Error(err.Error())
				os.Exit(1)
			}

			if text == "exit" || text == "quit" {
				break
			}
			if text == "" {
				continue
			}
			a.Send(&agent.Request{Content: text})
		}

		for {
			// Wait and output the responses
			o, err := a.Receive()
			if err != nil {
				// log the error and show some output to the user, but continue the loop to allow for further input.
				l.Error(err.Error())
				fmt.Printf("\n\033[31m[Error receiving response: %s]\033[0m\n", err.Error())
				continue
			}

			// Add separation between different types of output, but only if there was previous output.
			if prevType != o.Type && prevHasOutput {
				fmt.Print("\n\n") // Add a newline to separate different types of output
				//fmt.Printf("Switching output type from %s to %s", prevType, o.Type)
				prevHasOutput = false
			}
			prevType = o.Type

			switch o.Type {
			case agent.EventTypeReasoning:
				// Do not print empty / filler reasoning output if there was no previous output
				// Note: for other output types, we may show animations of thinking if any character
				// is received at all.
				if prevHasOutput || (o.Content != "" && o.Content != "\n") {
					if !prevHasOutput {
						fmt.Printf("\033[37mThinking: ")
					}
					fmt.Printf("\033[38;5;245m%s\033[0m", o.Content)
					prevHasOutput = true
				}
			case agent.EventTypeToolCallRequest:
				// Ignore tool request calls in the output, as they are handled internally.
				// TODO: log them if needed for debugging.
			case agent.EventTypeToolCallResponse:
				fmt.Printf("\033[93m%s\033[0m", o.Content)
				if !prevHasOutput {
					prevHasOutput = true
				}
			default:
				fmt.Print(o.Content)
				if !prevHasOutput {
					prevHasOutput = true
				}
			}
			if o.End {
				// Only unlock after the full output has been printed
				// to avoid interleaving with user input.
				fmt.Print("\n\n")
				break
			}
		}
	}
}
