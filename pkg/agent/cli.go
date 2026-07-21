package agent

import (
	"fmt"
	"io"
	"strings"
)

// Readline is an interface for reading lines from terminal
type Readline interface {
	Readline() (string, error)
	Close() error
}

// ReadlineFactory creates a Readline instance
type ReadlineFactory func(prompt string) (Readline, error)

// SelectModelUI handles the interactive selection of a model.
// It takes a ReadlineFactory to allow for dependency injection during testing.
func (a *Agent) SelectModelUI(out io.Writer, newReadline ReadlineFactory) error {
	models := a.ListAllModels()
	if len(models) == 0 {
		fmt.Fprintln(out, "No models configured.")
		return nil
	}

	fmt.Fprintln(out, "\nAvailable models:")
	for i, m := range models {
		suffix := ""
		if m.IsActive {
			suffix = " <- selected now"
		}
		fmt.Fprintf(out, "%d. %s (%s)%s\n", i+1, m.ID, m.ProviderName, suffix)
	}

	// Interactive selection loop
	for {
		sel, err := newReadline("Enter Number: ")
		if err != nil {
			if err.Error() != "Interrupt" && err.Error() != "EOF" {
				a.logger.Error(err.Error())
			}
			break
		}

		choiceStr, err := sel.Readline()
		sel.Close()

		if err != nil {
			if err.Error() == "Interrupt" || err.Error() == "EOF" {
				// Graceful exit from the selection
				break
			}
			continue
		}

		choiceStr = strings.TrimSpace(choiceStr)

		var choice int
		if _, err := fmt.Sscanf(choiceStr, "%d", &choice); err == nil {
			if choice > 0 && choice <= len(models) {
				selModel := models[choice-1]
				if err := a.SwitchActiveModel(selModel.ProviderKey, selModel.ID); err != nil {
					fmt.Fprintf(out, "Error switching: %v\n", err)
				} else {
					fmt.Fprintf(out, "Switched to model: %s (%s)\n", selModel.ID, selModel.ProviderName)
				}
				break // Exit the selection loop
			} else {
				fmt.Fprintln(out, "Invalid selection. Please try again.")
			}
		} else {
			fmt.Fprintln(out, "Invalid input. Please enter a valid number.")
		}
	}
	return nil
}
