package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sync"

	"github.com/google/uuid"
	"github.com/tmc/langchaingo/llms"
)

type Config struct {
	OpenaiApiKey string
	OpenaiApiUrl string
}

// Mock tools listing for now.
var fileTools = []llms.Tool{
	{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        "read_file",
			Description: "Reads the contents of a file.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"filename": map[string]any{
						"type":        "string",
						"description": "The path to the file to read",
					},
				},
				"required": []string{"filename"},
			},
		},
	},
	{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        "write_file",
			Description: "Writes content to a file.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"filename": map[string]any{
						"type": "string",
					},
					"content": map[string]any{
						"type": "string",
					},
				},
				"required": []string{"filename", "content"},
			},
		},
	},
	{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        "delete_file",
			Description: "Deletes a file or directory.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{
						"type":        "string",
						"description": "The path to the file or directory to delete",
					},
				},
				"required": []string{"path"},
			},
		},
	},
	{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        "git_cmd",
			Description: "Executes a git command.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"args": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Arguments for the git command",
					},
				},
				"required": []string{"args"},
			},
		},
	},
	{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        "find_cmd",
			Description: "Executes a find command.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"args": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Arguments for the find command",
					},
				},
				"required": []string{"args"},
			},
		},
	},
	{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        "grep_cmd",
			Description: "Executes a grep command.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"args": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Arguments for the grep command",
					},
				},
				"required": []string{"args"},
			},
		},
	},
	{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        "glob_search",
			Description: "Searches for file paths using a glob pattern.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"pattern": map[string]any{
						"type":        "string",
						"description": "The glob pattern to search for",
					},
				},
				"required": []string{"pattern"},
			},
		},
	},
	{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        "bash_cmd",
			Description: "Executes a bash shell command.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command": map[string]any{
						"type":        "string",
						"description": "The bash command block to execute",
					},
				},
				"required": []string{"command"},
			},
		},
	},
}

// Agent is a struct for constructing an agent from context, config, logger
// and other initialization parameters. It manages the interaction between an agent
// and its caller (user or other agent).
type Agent struct {

	// Unique identifier for the agent, useful for logging and tracking.
	id uuid.UUID

	// basic fields for the agent

	ctx       context.Context
	config    *Config
	logger    *slog.Logger
	sysPrompt string
	firstMsg  string

	// channels for communication between the agent and its caller (user or other agent).

	chInput  chan *Comm
	chOutput chan *Comm
	chDone   chan int

	// ioLock is the RWMutex used to synchronize access to the
	// ioLock of LLM outputs.
	ioLock *sync.RWMutex
}

// AgentOption is an interface that defines a method for applying configuration changes to an agent.
type AgentOption func(*Agent) error

// WithConfig would apply global config to an agent
func WithConfig(config *Config) AgentOption {
	return func(a *Agent) error {
		slog.Debug("with config", "id", a.id, "config", config)
		a.config = config
		return nil
	}
}

// WithLogger would apply a logger to an agent
func WithLogger(logger *slog.Logger) AgentOption {
	return func(a *Agent) error {
		slog.Debug("with logger", "id", a.id, "logger", logger)
		a.logger = logger
		return nil
	}
}

// WithSystemPrompt would apply a system prompt to an agent
func WithSystemPrompt(prompt string) AgentOption {
	return func(a *Agent) error {
		slog.Debug("with system prompt", "id", a.id, "prompt", prompt)
		a.sysPrompt = prompt
		return nil
	}
}

// WithContext would apply a context to an agent
func WithContext(ctx context.Context) AgentOption {
	return func(a *Agent) error {
		slog.Debug("with context", "id", a.id, "context", ctx)
		a.ctx = ctx
		return nil
	}
}

// WithFirstMessage would apply a first message to an agent
func WithFirstMessage(message string) AgentOption {
	return func(a *Agent) error {
		slog.Debug("with first message", "id", a.id, "message", message)
		a.firstMsg = message
		return nil
	}
}

// CommType specifies the type of communication from an agent to its caller (user or other agent).
type CommType int

// String implements the Stringer interface for CommType to provide a string representation of the type.
//
// Reference: https://pkg.go.dev/fmt#Stringer
func (c CommType) String() string {
	return c.GoString()
}

// GoString implement GoStringer interface for CommType to provide a string representation of the type.
//
// Reference: https://pkg.go.dev/fmt#GoStringer
func (c CommType) GoString() string {
	switch c {
	case CommTypeText:
		return "CommType(Text)"
	case CommTypeToolCallRequest:
		return "CommType(ToolCallRequest)"
	case CommTypeToolCallResponse:
		return "CommType(ToolCallResponse)"
	case CommTypeReasoning:
		return "CommType(Reasoning)"
	default:
		return "CommType(Unknown)"
	}
}

const (
	CommTypeText CommType = iota
	CommTypeToolCallRequest
	CommTypeToolCallResponse
	CommTypeReasoning
)

type Comm struct {
	Content string
	Type    CommType
	End     bool
}

// NewAgent creates a new Agent instance with the provided context, configuration,
// and logger.
func NewAgent(opts ...AgentOption) (a *Agent) {
	a = &Agent{
		id:        uuid.New(),
		sysPrompt: "You are a helpful assistant.",
		chInput:   make(chan *Comm),
		chOutput:  make(chan *Comm),
		chDone:    make(chan int),
		ioLock:    new(sync.RWMutex),
	}

	// Apply the provided configurations to the agent.
	for _, config := range opts {
		if err := config(a); err != nil {
			a.logger.Error("Failed to apply agent config", "error", err)
		}
	}

	// Ensure some of the fields exists for agent to proper function.
	if a.ctx == nil {
		a.ctx = context.Background()
	}
	if a.config == nil {
		a.config = &Config{}
	}
	if a.logger == nil {
		a.logger = slog.New(slog.NewJSONHandler(os.Stdout, nil))
	}
	return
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

			for {
				var fullResponse string

				// Call GenerateContent with the streaming function option and tools
				completion, err := llm.GenerateContent(ctx, messages,
					llms.WithTools(fileTools),
					llms.WithStreamingFunc(
						func(ctx context.Context, chunk []byte) error {
							text := string(chunk)
							fullResponse += text

							contentType, _ := ctx.Value(StreamContextKey).(StreamContentType)
							commType := CommTypeText

							switch contentType {
							case StreamContentTypeToolCall:
								commType = CommTypeToolCallRequest
							case StreamContentTypeReasoning:
								commType = CommTypeReasoning
							}

							a.chOutput <- &Comm{
								Content: text,
								Type:    commType,
							}
							return nil
						},
					),
				)

				if err != nil {
					l.Error(err.Error())
					break // break inner loop, let user try again
				}

				choice := completion.Choices[0]

				// Append normal text response if generated
				if fullResponse != "" {
					messages = append(messages, llms.TextParts(llms.ChatMessageTypeAI, fullResponse))
				}

				// If no tools were called, we are done with this turn
				if len(choice.ToolCalls) == 0 {
					a.chOutput <- &Comm{End: true}
					break
				}

				// Add the tool call to history
				messages = append(messages, llms.MessageContent{
					Role: llms.ChatMessageTypeAI,
					Parts: []llms.ContentPart{
						llms.ToolCall{
							ID:           choice.ToolCalls[0].ID,
							Type:         choice.ToolCalls[0].Type,
							FunctionCall: choice.ToolCalls[0].FunctionCall,
						},
					},
				})

				// Let user know execution is happening
				a.chOutput <- &Comm{
					Type:    CommTypeToolCallResponse,
					Content: fmt.Sprintf("\n[Executing Tool: %s] %v\n", choice.ToolCalls[0].FunctionCall.Name, choice.ToolCalls[0].FunctionCall.Arguments),
				}

				// Execute tool
				toolResult, err := executeTool(ctx, choice.ToolCalls[0])
				if err != nil {
					toolResult = fmt.Sprintf("[Error executing tool: %v]", err)
				} else if toolResult == "" {
					toolResult = "[No output or error from tool. Success]"
				}

				// Provide result to LLM
				messages = append(messages, llms.MessageContent{
					Role: llms.ChatMessageTypeTool,
					Parts: []llms.ContentPart{
						llms.ToolCallResponse{
							ToolCallID: choice.ToolCalls[0].ID,
							Name:       choice.ToolCalls[0].FunctionCall.Name,
							Content:    toolResult,
						},
					},
				})
			}
		}
	}
}

// IOLoop handles user input and output, allowing the user to interact with the agent
// in the terminal interface.
func (a *Agent) IOLoop() {
	l := a.logger
	fmt.Println("Enter your message (type 'exit' or 'quit' to quit):")
	scanner := bufio.NewScanner(os.Stdin)
	prevType := CommTypeText

	if a.firstMsg != "" {
		a.ioLock.Lock() // Lock the ioLock to prevent user input until the first message is processed
		fmt.Printf("> %s\n", a.firstMsg)
		a.chInput <- &Comm{Content: a.firstMsg}
	}

	for {
		select {
		case <-a.chDone:
			return
		case o := <-a.chOutput:
			switch o.Type {
			case CommTypeReasoning:
				fmt.Printf("\033[90m%s\033[0m", o.Content)
			case CommTypeToolCallRequest:
				// Ignore tool request calls in the output, as they are handled internally.
				// TODO: log them if needed for debugging.
			case CommTypeToolCallResponse:
				fmt.Printf("\033[93m%s\033[0m", o.Content)
			default:
				fmt.Print(o.Content)
			}
			if prevType != o.Type {
				fmt.Println()
			}
			prevType = o.Type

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

// executeTool handles executing the requested tool
func executeTool(ctx context.Context, call llms.ToolCall) (res string, err error) {

	fmt.Printf("Executing tool: %s with arguments: %s\n", call.FunctionCall.Name, call.FunctionCall.Arguments)
	_ = ctx
	var args map[string]interface{}
	err = json.Unmarshal([]byte(call.FunctionCall.Arguments), &args)
	if err != nil {
		err = fmt.Errorf("Error parsing tool arguments: %s", err.Error())
		return
	}

	switch call.FunctionCall.Name {
	case "read_file":
		filename, ok := args["filename"].(string)
		if !ok || filename == "" {
			err = fmt.Errorf("Error: missing or invalid 'filename' argument")
			return
		}

		var data []byte
		data, err = os.ReadFile(filename)
		if err != nil {
			err = fmt.Errorf("Error reading file: %s", err.Error())
			return
		}
		res = string(data)
		return

	case "write_file":
		filename, ok := args["filename"].(string)
		if !ok || filename == "" {
			err = fmt.Errorf("Error: missing or invalid 'filename' argument")
			return
		}

		content, ok := args["content"].(string)
		if !ok {
			err = fmt.Errorf("Error: missing 'content' argument")
			return
		}

		var info os.FileInfo
		dir := path.Dir(filename)
		if _, err = os.Stat(dir); os.IsNotExist(err) {
			os.MkdirAll(dir, 0755)
		} else if err != nil {
			err = fmt.Errorf("Error checking directory: %s", err.Error())
			return
		} else if info, err = os.Stat(dir); err != nil {
			err = fmt.Errorf("Error checking directory: %s", err.Error())
			return
		} else if !info.IsDir() {
			err = fmt.Errorf("Error: %s is not a directory", dir)
			return
		}

		err = os.WriteFile(filename, []byte(content), 0644)
		if err != nil {
			err = fmt.Errorf("Error writing file: %s", err.Error())
			return
		}
		return

	case "delete_file":
		target, ok := args["path"].(string)
		if !ok || target == "" {
			err = fmt.Errorf("Error: missing or invalid 'path' argument")
			return
		}
		err = os.RemoveAll(target)
		if err != nil {
			err = fmt.Errorf("Error deleting file/directory: %s", err.Error())
			return
		}
		res = "Successfully deleted: " + target
		return

	case "git_cmd":
		argsInterface, ok := args["args"].([]interface{})
		if !ok {
			err = fmt.Errorf("Error: missing or invalid 'args'")
			return
		}
		var strArgs []string
		for _, arg := range argsInterface {
			if str, ok := arg.(string); ok {
				strArgs = append(strArgs, str)
			}
		}
		cmd := exec.Command("git", strArgs...)

		var out []byte
		out, err = cmd.CombinedOutput()
		if err != nil {
			err = fmt.Errorf("Error: %v\nOutput: %s", err, string(out))
			return
		}
		res = string(out)
		return

	case "find_cmd":
		argsInterface, ok := args["args"].([]interface{})
		if !ok {
			err = fmt.Errorf("Error: missing or invalid 'args'")
			return
		}
		var strArgs []string
		for _, arg := range argsInterface {
			if str, ok := arg.(string); ok {
				strArgs = append(strArgs, str)
			}
		}

		var out []byte
		cmd := exec.Command("find", strArgs...)
		out, err = cmd.CombinedOutput()
		if err != nil {
			err = fmt.Errorf("Error: %v\nOutput: %s", err, string(out))
			return
		}
		res = string(out)
		return

	case "grep_cmd":
		argsInterface, ok := args["args"].([]interface{})
		if !ok {
			err = fmt.Errorf("Error: missing or invalid 'args'")
			return
		}
		var strArgs []string
		for _, arg := range argsInterface {
			if str, ok := arg.(string); ok {
				strArgs = append(strArgs, str)
			}
		}
		cmd := exec.Command("grep", strArgs...)

		var out []byte
		out, err = cmd.CombinedOutput()
		if err != nil && cmd.ProcessState != nil && cmd.ProcessState.ExitCode() != 1 {
			err = fmt.Errorf("Error: %v\nOutput: %s", err, string(out))
			return
		}
		res = string(out)
		return

	case "glob_search":
		pattern, ok := args["pattern"].(string)
		if !ok || pattern == "" {
			err = fmt.Errorf("Error: missing or invalid 'pattern' argument")
			return
		}
		var matches []string
		matches, err = filepath.Glob(pattern)
		if err != nil {
			err = fmt.Errorf("Error searching files: %s", err.Error())
			return
		}
		if len(matches) == 0 {
			err = fmt.Errorf("No files matched the pattern: %s", pattern)
			return
		}

		res = ""
		for _, match := range matches {
			res += match + "\n"
		}
		return

	case "bash_cmd":
		command, ok := args["command"].(string)
		if !ok || command == "" {
			err = fmt.Errorf("Error: missing or invalid 'command' argument")
			return
		}
		cmd := exec.Command("bash", "-c", command)

		var out []byte
		out, err = cmd.CombinedOutput()
		if err != nil {
			err = fmt.Errorf("Error executing bash command: %v\nOutput: %s", err, string(out))
			return
		}
		res = string(out)
		return
	}

	err = fmt.Errorf("Unknown tool: %s", call.FunctionCall.Name)
	return
}
