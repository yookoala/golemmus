package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/tmc/langchaingo/llms"
)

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
			Name:        "append_file",
			Description: "Appends text to a file, creating it if needed.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"filename": map[string]any{"type": "string", "description": "The path to the file to append"},
					"text":     map[string]any{"type": "string", "description": "The text to append"},
				},
				"required": []string{"filename", "text"},
			},
		},
	},
	{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        "read_file_segment",
			Description: "Reads a one-based line segment of a file.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"filename":        map[string]any{"type": "string", "description": "The path to the file to read"},
					"starting_line":   map[string]any{"type": "integer", "description": "The one-based first line to read"},
					"number_of_lines": map[string]any{"type": "integer", "description": "The number of lines to read; omit to read through EOF"},
				},
				"required": []string{"filename", "starting_line"},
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
	{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        "list_skills",
			Description: "Lists all available skills.",
			Parameters: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
				"required":   []string{},
			},
		},
	},
	{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        "skill",
			Description: "Executes a specific skill.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{
						"type":        "string",
						"description": "The name of the skill to execute",
					},
				},
				"required": []string{"name"},
			},
		},
	},
}

// executeTool handles executing the requested tool
func executeTool(ctx context.Context, call llms.ToolCall) (res string, err error) {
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

	case "append_file":
		filename, ok := args["filename"].(string)
		if !ok || filename == "" {
			err = fmt.Errorf("Error: missing or invalid 'filename' argument")
			return
		}
		text, ok := args["text"].(string)
		if !ok {
			err = fmt.Errorf("Error: missing 'text' argument")
			return
		}

		if err = os.MkdirAll(path.Dir(filename), 0755); err != nil {
			err = fmt.Errorf("Error creating directory: %s", err.Error())
			return
		}
		file, openErr := os.OpenFile(filename, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
		if openErr != nil {
			err = fmt.Errorf("Error opening file: %s", openErr.Error())
			return
		}
		defer file.Close()
		if _, err = file.WriteString(text); err != nil {
			err = fmt.Errorf("Error appending file: %s", err.Error())
		}
		return

	case "read_file_segment":
		filename, ok := args["filename"].(string)
		if !ok || filename == "" {
			err = fmt.Errorf("Error: missing or invalid 'filename' argument")
			return
		}
		startingLine, ok := args["starting_line"].(float64)
		if !ok || startingLine < 1 || startingLine != float64(int(startingLine)) {
			err = fmt.Errorf("Error: 'starting_line' must be a positive integer")
			return
		}
		numberOfLines := 0
		if value, exists := args["number_of_lines"]; exists {
			lines, ok := value.(float64)
			if !ok || lines < 1 || lines != float64(int(lines)) {
				err = fmt.Errorf("Error: 'number_of_lines' must be a positive integer")
				return
			}
			numberOfLines = int(lines)
		}

		file, openErr := os.Open(filename)
		if openErr != nil {
			err = fmt.Errorf("Error reading file: %s", openErr.Error())
			return
		}
		defer file.Close()

		var lines []string
		scanner := bufio.NewScanner(file)
		lineNumber := 0
		for scanner.Scan() {
			lineNumber++
			if lineNumber < int(startingLine) {
				continue
			}
			if numberOfLines > 0 && len(lines) == numberOfLines {
				break
			}
			lines = append(lines, scanner.Text())
		}
		if err = scanner.Err(); err != nil {
			err = fmt.Errorf("Error reading file: %s", err.Error())
			return
		}
		if len(lines) == 0 {
			err = fmt.Errorf("Error: starting line is beyond end of file")
			return
		}
		res = strings.Join(lines, "\n")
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

	case "list_skills":
		// TODO: get from agent context
		var skills SkillInfos
		skills, err = ListSkills(
			os.ExpandEnv("$HOME/.config/golemmus/skills"),
			"skills",
		)
		if err != nil {
			err = fmt.Errorf("Error listing skills: %s", err.Error())
			return
		}
		if len(skills) == 0 {
			res = "No skills found."
			return
		}
		res = "Available skills:\n"
		for name, skill := range skills {
			res += fmt.Sprintf("- %s: %s\n", name, skill.Description)
		}
		return

	case "skill":
		name, ok := args["name"].(string)
		if !ok || name == "" {
			err = fmt.Errorf("Error: missing or invalid 'name' argument")
			return
		}

		// Open the markdown file, strip the metadata, and return the content.
		var skills SkillInfos
		skills, err = ListSkills(
			os.ExpandEnv("$HOME/.config/golemmus/skills"),
			"skills",
		)
		if err != nil {
			err = fmt.Errorf("Error listing skills: %s", err.Error())
			return
		}
		skill, exists := skills[name]
		if !exists {
			err = fmt.Errorf("Skill not found: %s", name)
			return
		}

		content, readErr := os.ReadFile(skill.Path)
		if readErr != nil {
			err = fmt.Errorf("Error reading skill file: %s", readErr.Error())
			return
		}

		res = string(content)
		return
	}

	err = fmt.Errorf("Unknown tool: %s", call.FunctionCall.Name)
	return
}
