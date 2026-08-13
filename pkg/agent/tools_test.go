package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/tmc/langchaingo/llms"
)

func TestAppendFile(t *testing.T) {
	filename := t.TempDir() + "/nested/file.txt"

	for _, text := range []string{"first\n", "second\n"} {
		_, err := executeTool(context.Background(), toolCall("append_file", fmt.Sprintf(`{"filename":%q,"text":%q}`, filename, text)))
		if err != nil {
			t.Fatalf("append file: %v", err)
		}
	}

	result, err := executeTool(context.Background(), toolCall("read_file", fmt.Sprintf(`{"filename":%q}`, filename)))
	if err != nil {
		t.Fatalf("read appended file: %v", err)
	}
	if result != "first\nsecond\n" {
		t.Errorf("appended content = %q, want %q", result, "first\nsecond\n")
	}
}

func TestReadFileSegment(t *testing.T) {
	filename := t.TempDir() + "/file.txt"
	_, err := executeTool(context.Background(), toolCall("write_file", fmt.Sprintf(`{"filename":%q,"content":"one\ntwo\nthree\nfour\n"}`, filename)))
	if err != nil {
		t.Fatalf("write test file: %v", err)
	}

	tests := []struct {
		name string
		args string
		want string
	}{
		{"bounded", fmt.Sprintf(`{"filename":%q,"starting_line":2,"number_of_lines":2}`, filename), "two\nthree"},
		{"to EOF", fmt.Sprintf(`{"filename":%q,"starting_line":3}`, filename), "three\nfour"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result, err := executeTool(context.Background(), toolCall("read_file_segment", test.args))
			if err != nil {
				t.Fatalf("read file segment: %v", err)
			}
			if result != test.want {
				t.Errorf("segment = %q, want %q", result, test.want)
			}
		})
	}
}

func TestReadFileSegmentRejectsInvalidRanges(t *testing.T) {
	filename := t.TempDir() + "/file.txt"
	_, err := executeTool(context.Background(), toolCall("write_file", fmt.Sprintf(`{"filename":%q,"content":"one"}`, filename)))
	if err != nil {
		t.Fatalf("write test file: %v", err)
	}

	for _, args := range []string{
		fmt.Sprintf(`{"filename":%q,"starting_line":0}`, filename),
		fmt.Sprintf(`{"filename":%q,"starting_line":1,"number_of_lines":0}`, filename),
		fmt.Sprintf(`{"filename":%q,"starting_line":2}`, filename),
	} {
		_, err := executeTool(context.Background(), toolCall("read_file_segment", args))
		if err == nil {
			t.Errorf("expected invalid range error for %s", args)
		}
	}
}

func toolCall(name, arguments string) llms.ToolCall {
	return llms.ToolCall{
		FunctionCall: &llms.FunctionCall{
			Name:      name,
			Arguments: arguments,
		},
	}
}

func TestReadFileSegmentSchemaMakesLengthOptional(t *testing.T) {
	for _, tool := range fileTools {
		if tool.Function.Name != "read_file_segment" {
			continue
		}

		parameters := tool.Function.Parameters.(map[string]any)
		required := strings.Join(parameters["required"].([]string), ",")
		if required != "filename,starting_line" {
			t.Errorf("required arguments = %q", required)
		}
		return
	}
	t.Fatal("read_file_segment tool is not registered")
}
