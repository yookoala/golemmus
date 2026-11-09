package session

import (
	"log/slog"
	"testing"

	"github.com/tmc/langchaingo/llms"
)

func TestSetSystemPromptUpdatesHistoryAndNotifiesSubscribers(t *testing.T) {
	s := NewSession(slog.Default(), "")
	s.Initialize("old prompt")
	s.AppendUserPrompt("hello")
	var mutations []HistoryMutation
	s.Subscribe(func(mutation HistoryMutation) { mutations = append(mutations, mutation) })
	_, _, version := s.Snapshot()

	s.SetSystemPrompt("new prompt")
	messages, _, gotVersion := s.Snapshot()
	if gotVersion != version+1 {
		t.Fatalf("history version = %d, want %d", gotVersion, version+1)
	}
	if messages[0].Role != llms.ChatMessageTypeSystem || messages[0].Parts[0].(llms.TextContent).Text != "new prompt" {
		t.Fatalf("system message = %#v", messages[0])
	}
	if len(messages) != 2 || len(mutations) != 2 || mutations[1].Version != gotVersion {
		t.Fatalf("messages=%d, mutations=%#v", len(messages), mutations)
	}
}

func TestSetSystemPromptInitializesEmptyHistory(t *testing.T) {
	s := NewSession(slog.Default(), "")
	s.SetSystemPrompt("initial prompt")
	messages := s.Messages()
	if len(messages) != 1 || messages[0].Role != llms.ChatMessageTypeSystem || messages[0].Parts[0].(llms.TextContent).Text != "initial prompt" {
		t.Fatalf("messages = %#v", messages)
	}
}

func TestSessionHasUserTurns(t *testing.T) {
	s := NewSession(slog.Default(), "")
	s.Initialize("system prompt")
	if s.HasUserTurns() {
		t.Fatal("new session with only a system prompt has user turns")
	}
	s.AppendUserPrompt("hello")
	if !s.HasUserTurns() {
		t.Fatal("session with a user prompt has no user turns")
	}
	encoded, err := s.Encode()
	if err != nil {
		t.Fatalf("Encode(): %v", err)
	}
	restored := NewSession(slog.Default(), "")
	if err := restored.Restore(encoded); err != nil {
		t.Fatalf("Restore(): %v", err)
	}
	if !restored.HasUserTurns() {
		t.Fatal("restored session lost user-turn state")
	}
}
