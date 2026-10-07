package tool

import (
	"encoding/json"
	"fmt"
	"strings"
)

// parseArgs parses a JSON string into a map[string]interface{}.
// Empty or whitespace-only input returns an empty map without error.
func parseArgs(input string) (map[string]interface{}, error) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return map[string]interface{}{}, nil
	}
	var args map[string]interface{}
	if err := json.Unmarshal([]byte(trimmed), &args); err != nil {
		return nil, ErrorResponse{Message: fmt.Sprintf("error parsing tool arguments: %s", err)}
	}
	if args == nil {
		args = map[string]interface{}{}
	}
	return args, nil
}

// describeArgs extracts usable arguments without returning an input error.
func describeArgs(input string) map[string]interface{} {
	args, err := parseArgs(input)
	if err != nil {
		return map[string]interface{}{}
	}
	return args
}

func describeString(args map[string]interface{}, name string) (string, bool) {
	value, ok := args[name].(string)
	return value, ok && value != ""
}

func describeStrings(args map[string]interface{}, name string) ([]string, bool) {
	values, ok := args[name].([]interface{})
	if !ok || len(values) == 0 {
		return nil, false
	}
	strings := make([]string, 0, len(values))
	for _, value := range values {
		stringValue, ok := value.(string)
		if !ok {
			continue
		}
		strings = append(strings, stringValue)
	}
	return strings, len(strings) > 0
}
