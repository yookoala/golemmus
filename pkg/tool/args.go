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
