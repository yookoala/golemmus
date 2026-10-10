package tui

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/prompt"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

// fakePromptStore exercises the prompt-history port without SQL and records
// the contexts it receives so session cancellation can be observed.
type fakePromptStore struct {
	entries   []prompt.Entry
	recordErr error
	listErr   error
	recordCtx context.Context
	listCtx   context.Context
}

func (store *fakePromptStore) Record(ctx context.Context, content string) (prompt.Entry, error) {
	store.recordCtx = ctx
	if err := ctx.Err(); err != nil {
		return prompt.Entry{}, err
	}
	if store.recordErr != nil {
		return prompt.Entry{}, store.recordErr
	}
	entry := prompt.Entry{ID: uint(len(store.entries) + 1), Content: content, CreatedAt: time.Now()}
	store.entries = append(store.entries, entry)
	return entry, nil
}

func (store *fakePromptStore) List(ctx context.Context) ([]prompt.Entry, error) {
	store.listCtx = ctx
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if store.listErr != nil {
		return nil, store.listErr
	}
	entries := append([]prompt.Entry(nil), store.entries...)
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].CreatedAt.Equal(entries[j].CreatedAt) {
			return entries[i].ID > entries[j].ID
		}
		return entries[i].CreatedAt.After(entries[j].CreatedAt)
	})
	return entries, nil
}

func TestPromptHistoryFakeStoreLoadsAndRecords(t *testing.T) {
	store := &fakePromptStore{entries: []prompt.Entry{
		{ID: 1, Content: "older", CreatedAt: time.Now().Add(-time.Hour)},
		{ID: 2, Content: "newer", CreatedAt: time.Now()},
	}}
	model := NewBasicStateModel()
	model.PromptStore = store

	commands := model.GlobalState.InitCommands()
	if len(commands) != 1 {
		t.Fatalf("initialization commands = %d, want one history load", len(commands))
	}
	load, ok := commands[0]().(promptHistoryLoadMsg)
	if !ok || load.err != nil || len(load.prompts) != 2 || load.prompts[0].Content != "newer" {
		t.Fatalf("fake store load = %#v", commands[0]())
	}
	updated, _ := model.Update(load)
	model = updated.(BasicStateModel)
	if len(model.PromptHistory) != 2 || model.PromptHistory[0].Content != "newer" {
		t.Fatalf("loaded history was not installed: %#v", model.PromptHistory)
	}

	client := &testAgentClient{}
	model.Agent = client
	updated, cmd := model.Update(component.InputSubmitMsg{Value: "recorded prompt"})
	model = updated.(BasicStateModel)
	batch, ok := cmd().(tea.BatchMsg)
	if !ok {
		t.Fatalf("submission command = %T, want send and record batch", cmd())
	}
	for _, command := range batch {
		updated, _ = model.Update(command())
		model = updated.(BasicStateModel)
	}
	if len(model.PromptHistory) != 3 || model.PromptHistory[0].Content != "recorded prompt" {
		t.Fatalf("recorded prompt was not merged newest-first: %#v", model.PromptHistory)
	}
	if len(store.entries) != 3 || store.entries[2].Content != "recorded prompt" {
		t.Fatalf("fake store did not persist the submission: %#v", store.entries)
	}
	if len(client.requests) != 1 {
		t.Fatalf("submission requests = %d, want one", len(client.requests))
	}
}

func TestPromptHistoryFakeStoreLateLoadCannotOverwriteRecord(t *testing.T) {
	store := &fakePromptStore{entries: []prompt.Entry{{ID: 1, Content: "existing", CreatedAt: time.Now().Add(-time.Hour)}}}
	model := NewBasicStateModel()
	model.PromptStore = store

	staleLoad := loadPromptHistory(model.promptContext(), store, model.PromptHistoryVersion)()
	recordResult := recordPrompt(model.promptContext(), store, "submitted")()
	updated, _ := model.Update(recordResult)
	model = updated.(BasicStateModel)
	updated, _ = model.Update(staleLoad)
	model = updated.(BasicStateModel)
	if len(model.PromptHistory) != 2 || model.PromptHistory[0].Content != "submitted" || model.PromptHistory[1].Content != "existing" {
		t.Fatalf("late fake-store load lost or duplicated a concurrent prompt: %#v", model.PromptHistory)
	}
}

func TestPromptHistoryFakeStoreFailuresAreNonFatal(t *testing.T) {
	store := &fakePromptStore{listErr: errors.New("history unavailable")}
	model := NewBasicStateModel()
	model.PromptStore = store

	loadResult := loadPromptHistory(model.promptContext(), store, 0)().(promptHistoryLoadMsg)
	updated, _ := model.Update(loadResult)
	model = updated.(BasicStateModel)
	if loadResult.err == nil || len(model.PromptHistory) != 0 || !strings.Contains(model.OutputBox.Content, loadResult.err.Error()) {
		t.Fatal("fake store load failure should be visible and leave history empty")
	}

	store.recordErr = errors.New("history write failed")
	client := &testAgentClient{}
	model.Agent = client
	updated, sendCmd := model.Update(component.InputSubmitMsg{Value: "still send this"})
	model = updated.(BasicStateModel)
	batch, ok := sendCmd().(tea.BatchMsg)
	if !ok {
		t.Fatalf("expected send and record command batch, got %T", sendCmd())
	}
	var writeErr error
	for _, command := range batch {
		result := command()
		if historyResult, ok := result.(promptHistoryRecordMsg); ok {
			writeErr = historyResult.err
		}
		updated, _ = model.Update(result)
		model = updated.(BasicStateModel)
	}
	if writeErr == nil || !strings.Contains(model.OutputBox.Content, writeErr.Error()) {
		t.Fatal("fake store write failure should be visible in the output")
	}
	if len(client.requests) != 1 || !model.Receiving || !strings.Contains(model.OutputBox.Content, "still send this") {
		t.Fatal("fake store write failure should not prevent or roll back the accepted request")
	}
}

func TestPromptHistoryFakeStoreCancellationReachesAdapter(t *testing.T) {
	store := &fakePromptStore{entries: []prompt.Entry{{ID: 1, Content: "existing", CreatedAt: time.Now()}}}
	model := NewBasicStateModel()
	model.PromptStore = store

	// The startup history load establishes the session context the store uses.
	if commands := model.GlobalState.InitCommands(); len(commands) != 1 {
		t.Fatalf("initialization commands = %d, want one history load", len(commands))
	}
	model.GlobalState.Close()

	loadResult := loadPromptHistory(model.promptContext(), store, 0)().(promptHistoryLoadMsg)
	if !errors.Is(loadResult.err, context.Canceled) || !errors.Is(store.listCtx.Err(), context.Canceled) {
		t.Fatalf("closed session load = %v with ctx %v, want context.Canceled at the adapter", loadResult.err, store.listCtx)
	}
	recordResult := recordPrompt(model.promptContext(), store, "after close")().(promptHistoryRecordMsg)
	if !errors.Is(recordResult.err, context.Canceled) || !errors.Is(store.recordCtx.Err(), context.Canceled) {
		t.Fatalf("closed session record = %v with ctx %v, want context.Canceled at the adapter", recordResult.err, store.recordCtx)
	}
	if len(store.entries) != 1 {
		t.Fatalf("canceled record still wrote to the store: %#v", store.entries)
	}
}
