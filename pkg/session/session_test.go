package session

import (
	"log/slog"
	"testing"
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
	if messages[0].Role != RoleSystem || messages[0].Parts[0].(TextPart).Text != "new prompt" {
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
	if len(messages) != 1 || messages[0].Role != RoleSystem || messages[0].Parts[0].(TextPart).Text != "initial prompt" {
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

func TestAppendUserPromptWithContext(t *testing.T) {
	s := NewSession(slog.Default(), "")
	s.Initialize("system prompt")
	s.AppendUserPromptWithContext("use @foo", "\n\n<skill_content name=\"foo\">body</skill_content>", "")

	msgs, lastUserIdx, _ := s.Snapshot()
	if len(msgs) != 2 {
		t.Fatalf("len(msgs) = %d, want 2", len(msgs))
	}
	if lastUserIdx != 1 {
		t.Fatalf("lastUserIndex = %d, want 1", lastUserIdx)
	}
	userMsg := msgs[1]
	if userMsg.Role != RoleUser {
		t.Fatalf("role = %q, want %q", userMsg.Role, RoleUser)
	}
	if len(userMsg.Parts) != 2 {
		t.Fatalf("len(Parts) = %d, want 2 (empty extra part skipped)", len(userMsg.Parts))
	}
	if got := userMsg.Parts[0].(TextPart).Text; got != "use @foo" {
		t.Fatalf("Parts[0] = %q, want %q", got, "use @foo")
	}
	if got := userMsg.Parts[1].(TextPart).Text; got != "\n\n<skill_content name=\"foo\">body</skill_content>" {
		t.Fatalf("Parts[1] = %q", got)
	}
}
