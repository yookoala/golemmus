package tool_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yookoala/golemmus/pkg/tool"
)

func TestFileToolsRichResultAndLLMIsolation(t *testing.T) {
	dir := t.TempDir()
	ctx := tool.WithWorkDir(context.Background(), dir)
	reg := tool.NewRegistry(tool.AllTools()...)

	// 1. write_file (create)
	writeOut, writeDisp, err := reg.UseWithOutcome(ctx, "write_file", `{"filename":"sample.txt","content":"line1\nline2\nline3\nline4\nline5\nline6\nline7\n"}`)
	if err != nil {
		t.Fatalf("write_file create failed: %v", err)
	}
	if writeOut != `{"status":"success","message":"file created"}` {
		t.Fatalf("write_file LLM output changed: %s", writeOut)
	}
	if writeDisp == nil || writeDisp.Kind != tool.DisplayKindDiff || writeDisp.Diff == nil {
		t.Fatalf("expected diff display for write_file create, got %+v", writeDisp)
	}
	if writeDisp.Diff.Operation != "create" || writeDisp.Diff.LinesAdded != 7 || writeDisp.Diff.NewStartLine != 1 {
		t.Fatalf("unexpected write_file create diff: %+v", writeDisp.Diff)
	}

	// 2. edit_file (with before/after context and 1-based start line)
	editOut, editDisp, err := reg.UseWithOutcome(ctx, "edit_file", `{"filename":"sample.txt","old_text":"line4","new_text":"LINE_FOUR"}`)
	if err != nil {
		t.Fatalf("edit_file failed: %v", err)
	}
	if editOut != `{"status":"success","message":"file edited"}` {
		t.Fatalf("edit_file LLM output changed: %s", editOut)
	}
	if editDisp == nil || editDisp.Diff == nil {
		t.Fatalf("expected diff display for edit_file")
	}
	if editDisp.Diff.Operation != "edit" || editDisp.Diff.OldStartLine != 4 || editDisp.Diff.NewStartLine != 4 {
		t.Fatalf("unexpected edit_file start lines: %+v", editDisp.Diff)
	}
	if len(editDisp.Diff.BeforeContext) != 3 || editDisp.Diff.BeforeContext[0] != "line1" || editDisp.Diff.BeforeContext[2] != "line3" {
		t.Fatalf("unexpected BeforeContext: %+v", editDisp.Diff.BeforeContext)
	}
	if len(editDisp.Diff.AfterContext) != 3 || editDisp.Diff.AfterContext[0] != "line5" || editDisp.Diff.AfterContext[2] != "line7" {
		t.Fatalf("unexpected AfterContext: %+v", editDisp.Diff.AfterContext)
	}
	if editDisp.Diff.LinesAdded != 1 || editDisp.Diff.LinesRemoved != 1 {
		t.Fatalf("unexpected edit_file line counts: +%d -%d", editDisp.Diff.LinesAdded, editDisp.Diff.LinesRemoved)
	}

	// 3. write_file (overwrite)
	ovOut, ovDisp, err := reg.UseWithOutcome(ctx, "write_file", `{"filename":"sample.txt","content":"line1\nCHANGED\nline3\n"}`)
	if err != nil {
		t.Fatalf("write_file overwrite failed: %v", err)
	}
	if ovOut != `{"status":"success","message":"file created"}` {
		t.Fatalf("write_file overwrite LLM output changed: %s", ovOut)
	}
	if ovDisp == nil || ovDisp.Diff == nil || ovDisp.Diff.Operation != "overwrite" {
		t.Fatalf("expected overwrite diff display, got %+v", ovDisp)
	}
	if ovDisp.Diff.OldText == "" || ovDisp.Diff.NewText == "" || ovDisp.Diff.LinesAdded == 0 || ovDisp.Diff.LinesRemoved == 0 {
		t.Fatalf("expected populated overwrite diff: %+v", ovDisp.Diff)
	}

	// 4. append_file
	appOut, appDisp, err := reg.UseWithOutcome(ctx, "append_file", `{"filename":"sample.txt","text":"appended1\nappended2\n"}`)
	if err != nil {
		t.Fatalf("append_file failed: %v", err)
	}
	if appOut != `{"status":"success","message":"file appended"}` {
		t.Fatalf("append_file LLM output changed: %s", appOut)
	}
	if appDisp == nil || appDisp.Diff == nil || appDisp.Diff.Operation != "append" {
		t.Fatalf("expected append diff display, got %+v", appDisp)
	}
	if appDisp.Diff.NewStartLine != 4 || appDisp.Diff.LinesAdded != 2 || len(appDisp.Diff.BeforeContext) != 3 {
		t.Fatalf("unexpected append diff: %+v", appDisp.Diff)
	}

	// 5. read (range and full)
	readOut, readDisp, err := reg.UseWithOutcome(ctx, "read", `{"filename":"sample.txt","start_line":2,"end_line":4}`)
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	if readOut != "CHANGED\nline3\nappended1\n" {
		t.Fatalf("read LLM output changed: %q", readOut)
	}
	if readDisp == nil || readDisp.Kind != tool.DisplayKindFile || readDisp.File == nil {
		t.Fatalf("expected file display for read, got %+v", readDisp)
	}
	if readDisp.File.StartLine != 2 || readDisp.File.EndLine != 4 || readDisp.File.TotalLines != 5 || readDisp.File.SizeBytes == 0 {
		t.Fatalf("unexpected read FileDisplay: %+v", readDisp.File)
	}

	// 6. delete_file (regular file)
	delOut, delDisp, err := reg.UseWithOutcome(ctx, "delete_file", `{"path":"sample.txt"}`)
	if err != nil {
		t.Fatalf("delete_file failed: %v", err)
	}
	if delOut != "Successfully deleted: sample.txt" {
		t.Fatalf("delete_file LLM output changed: %q", delOut)
	}
	if delDisp == nil || delDisp.Kind != tool.DisplayKindDiff || delDisp.Diff == nil || delDisp.Diff.Operation != "delete" || delDisp.Diff.LinesRemoved != 5 {
		t.Fatalf("unexpected delete_file file display: %+v", delDisp)
	}
	if delDisp.File == nil || delDisp.File.SizeBytes == 0 {
		t.Fatalf("expected File metadata on deleted regular file: %+v", delDisp)
	}

	// 7. delete_file (directory)
	subDir := filepath.Join(dir, "todelete")
	if err := os.MkdirAll(subDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "a.txt"), []byte("a"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "b.txt"), []byte("b"), 0644); err != nil {
		t.Fatal(err)
	}
	dirDelOut, dirDelDisp, err := reg.UseWithOutcome(ctx, "delete_file", `{"path":"todelete"}`)
	if err != nil {
		t.Fatalf("delete_file dir failed: %v", err)
	}
	if dirDelOut != "Successfully deleted: todelete" {
		t.Fatalf("delete_file dir LLM output changed: %q", dirDelOut)
	}
	if dirDelDisp == nil || dirDelDisp.Kind != tool.DisplayKindFile || dirDelDisp.File == nil || !dirDelDisp.File.IsDir || dirDelDisp.File.EntryCount != 2 {
		t.Fatalf("unexpected delete_file dir display: %+v", dirDelDisp)
	}
}

func TestDisplayPayloadSizeCap(t *testing.T) {
	dir := t.TempDir()
	ctx := tool.WithWorkDir(context.Background(), dir)
	reg := tool.NewRegistry(tool.AllTools()...)

	// Create a >100KB file to trigger the 64KB display payload cap.
	huge := strings.Repeat("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcde\n", 2000) // ~128KB, 2000 lines
	args, _ := json.Marshal(map[string]string{"filename": "huge.txt", "content": huge})
	_, disp, err := reg.UseWithOutcome(ctx, "write_file", string(args))
	if err != nil {
		t.Fatalf("write_file huge failed: %v", err)
	}
	if disp == nil || disp.Diff == nil {
		t.Fatalf("expected diff display")
	}
	if !disp.Truncated {
		t.Fatalf("expected Truncated=true for >64KB payload")
	}
	if len(disp.Diff.NewText) > 64*1024 {
		t.Fatalf("NewText exceeded 64KB cap: %d", len(disp.Diff.NewText))
	}
	if disp.Diff.LinesAdded != 2000 {
		t.Fatalf("expected accurate LinesAdded=2000 despite truncation, got %d", disp.Diff.LinesAdded)
	}
}

func TestDeleteBinaryFileSkipsOldText(t *testing.T) {
	dir := t.TempDir()
	binPath := filepath.Join(dir, "bin.dat")
	if err := os.WriteFile(binPath, []byte{0x00, 0x01, 0x02, 0x03}, 0644); err != nil {
		t.Fatal(err)
	}
	ctx := tool.WithWorkDir(context.Background(), dir)
	reg := tool.NewRegistry(tool.AllTools()...)
	_, disp, err := reg.UseWithOutcome(ctx, "delete_file", fmt.Sprintf(`{"path":%q}`, "bin.dat"))
	if err != nil {
		t.Fatalf("delete binary failed: %v", err)
	}
	if disp == nil || disp.Diff == nil || disp.Diff.OldText != "" {
		t.Fatalf("expected empty OldText for binary file, got %+v", disp)
	}
	if disp.File == nil || disp.File.SizeBytes != 4 {
		t.Fatalf("expected SizeBytes=4, got %+v", disp.File)
	}
}
