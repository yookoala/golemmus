package component

import (
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/yookoala/golemmus/pkg/agent"
)

type Readline interface {
	Readline() (string, error)
	Close() error
}

type ReadlineFactory func(prompt string) (Readline, error)

func SelectModelUI(selection *agent.SelectionRequest, out io.Writer, newReadline ReadlineFactory) (*agent.Request, error) {
	if selection == nil {
		return nil, fmt.Errorf("model selection request is required")
	}
	if len(selection.Options) == 0 {
		return nil, fmt.Errorf("no models are available")
	}
	fmt.Fprintf(out, "\n%s:\n", selection.Title)
	for index, option := range selection.Options {
		suffix := ""
		if option.Selected {
			suffix = " <- selected now"
		}
		fmt.Fprintf(out, "%d. %s (%s)%s\n", index+1, option.Label, option.Description, suffix)
	}

	for {
		readline, err := newReadline("Enter number: ")
		if err != nil {
			return nil, err
		}
		value, readErr := readline.Readline()
		readline.Close()
		if readErr != nil {
			if readErr == io.EOF || readErr.Error() == "Interrupt" {
				if !selection.Cancellable {
					return nil, readErr
				}
				return &agent.Request{
					Kind: agent.RequestKindCommand,
					ID:   selection.CommandID,
					Command: &agent.UserCommand{
						Name:         selection.Name,
						Continuation: append([]byte(nil), selection.Continuation...),
						Result:       &agent.CommandUIResult{Cancelled: true},
					},
				}, nil
			}
			continue
		}
		choice, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || choice < 1 || choice > len(selection.Options) || selection.Options[choice-1].Disabled {
			fmt.Fprintln(out, "Invalid selection. Please enter an available number.")
			continue
		}
		return &agent.Request{
			Kind: agent.RequestKindCommand,
			ID:   selection.CommandID,
			Command: &agent.UserCommand{
				Name:         selection.Name,
				Continuation: append([]byte(nil), selection.Continuation...),
				Result:       &agent.CommandUIResult{OptionID: selection.Options[choice-1].ID},
			},
		}, nil
	}
}
