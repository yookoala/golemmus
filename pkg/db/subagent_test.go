package db

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestSubagentSessionCRUDReplaceAndCascadeDelete(t *testing.T) {
	dir := t.TempDir()
	database, err := InitDB(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("InitDB: %v", err)
	}

	sessA, err := database.CreateConversationSession(dir, SessionSnapshot{
		History:    []byte("[]"),
		Transcript: []byte(`{"version":1}`),
		Preview:    "session A",
	})
	if err != nil {
		t.Fatalf("CreateConversationSession A: %v", err)
	}
	sessB, err := database.CreateConversationSession(dir, SessionSnapshot{
		History:    []byte("[]"),
		Transcript: []byte(`{"version":1}`),
		Preview:    "session B",
	})
	if err != nil {
		t.Fatalf("CreateConversationSession B: %v", err)
	}

	t1 := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(5 * time.Second)

	// Upsert insert.
	if err := database.UpsertSubagentSession(SubagentSession{
		SessionID:      sessA.ID,
		SubagentID:     "sub-2",
		Name:           "researcher",
		ProviderName:   "openai",
		ModelID:        "gpt-5",
		Status:         "running",
		ExecutorID:     "local",
		Background:     true,
		ElapsedSeconds: 1.5,
		Setup:          []byte(`{"profile_name":"researcher"}`),
		Transcript:     []byte(`{"version":1,"turns":[]}`),
		CreatedAt:      t2,
		UpdatedAt:      t2,
	}); err != nil {
		t.Fatalf("UpsertSubagentSession sub-2: %v", err)
	}
	if err := database.UpsertSubagentSession(SubagentSession{
		SessionID:  sessA.ID,
		SubagentID: "sub-1",
		Name:       "planner",
		Status:     "succeeded",
		Transcript: []byte(`{"version":1,"turns":[]}`),
		CreatedAt:  t1,
		UpdatedAt:  t1,
	}); err != nil {
		t.Fatalf("UpsertSubagentSession sub-1: %v", err)
	}
	if err := database.UpsertSubagentSession(SubagentSession{
		SessionID:  sessB.ID,
		SubagentID: "sub-b",
		Name:       "other",
		Status:     "succeeded",
		Transcript: []byte(`{"version":1,"turns":[]}`),
		CreatedAt:  t1,
		UpdatedAt:  t1,
	}); err != nil {
		t.Fatalf("UpsertSubagentSession sub-b: %v", err)
	}

	// Upsert conflict update on (sessA.ID, "sub-2").
	t3 := t2.Add(10 * time.Second)
	if err := database.UpsertSubagentSession(SubagentSession{
		SessionID:      sessA.ID,
		SubagentID:     "sub-2",
		Name:           "researcher",
		ProviderName:   "openai",
		ModelID:        "gpt-5",
		Status:         "succeeded",
		ElapsedSeconds: 11.5,
		Setup:          []byte(`{"profile_name":"researcher","prompt":"done"}`),
		Transcript:     []byte(`{"version":1,"turns":[{"id":"t1"}]}`),
		UpdatedAt:      t3,
	}); err != nil {
		t.Fatalf("UpsertSubagentSession update: %v", err)
	}

	// ListSubagentSessions ordered by created_at asc, subagent_id asc.
	listed, err := database.ListSubagentSessions(sessA.ID)
	if err != nil {
		t.Fatalf("ListSubagentSessions: %v", err)
	}
	if len(listed) != 2 || listed[0].SubagentID != "sub-1" || listed[1].SubagentID != "sub-2" {
		t.Fatalf("unexpected list order: %+v", listed)
	}
	if listed[1].Status != "succeeded" || listed[1].ElapsedSeconds != 11.5 || string(listed[1].Transcript) != `{"version":1,"turns":[{"id":"t1"}]}` {
		t.Fatalf("upsert did not update sub-2 fields: %+v", listed[1])
	}

	// GetSubagentSession hit & miss.
	got, err := database.GetSubagentSession(sessA.ID, "sub-2")
	if err != nil {
		t.Fatalf("GetSubagentSession hit: %v", err)
	}
	if got.Name != "researcher" || got.Status != "succeeded" {
		t.Fatalf("unexpected GetSubagentSession row: %+v", got)
	}
	if _, err := database.GetSubagentSession(sessA.ID, "missing"); !errors.Is(err, ErrSubagentSessionNotFound) {
		t.Fatalf("expected ErrSubagentSessionNotFound, got %v", err)
	}

	// ReplaceSubagentSessions replaces sessA rows atomically and re-keys SessionID.
	if err := database.ReplaceSubagentSessions(sessA.ID, []SubagentSession{
		{SessionID: "ignored-old-id", SubagentID: "sub-replaced", Name: "new", Status: "succeeded", Transcript: []byte(`{"version":1}`)},
	}); err != nil {
		t.Fatalf("ReplaceSubagentSessions: %v", err)
	}
	replaced, err := database.ListSubagentSessions(sessA.ID)
	if err != nil {
		t.Fatalf("ListSubagentSessions after replace: %v", err)
	}
	if len(replaced) != 1 || replaced[0].SubagentID != "sub-replaced" || replaced[0].SessionID != sessA.ID {
		t.Fatalf("unexpected replaced rows: %+v", replaced)
	}

	// Cascade delete on DeleteConversationSession(sessA.ID) removes sessA subagents, keeps sessB subagents.
	if err := database.DeleteConversationSession(sessA.ID, dir); err != nil {
		t.Fatalf("DeleteConversationSession: %v", err)
	}
	afterA, err := database.ListSubagentSessions(sessA.ID)
	if err != nil {
		t.Fatalf("ListSubagentSessions A after delete: %v", err)
	}
	if len(afterA) != 0 {
		t.Fatalf("expected 0 orphan subagent rows for deleted session A, got %d", len(afterA))
	}
	afterB, err := database.ListSubagentSessions(sessB.ID)
	if err != nil {
		t.Fatalf("ListSubagentSessions B after delete: %v", err)
	}
	if len(afterB) != 1 || afterB[0].SubagentID != "sub-b" {
		t.Fatalf("deleting session A affected session B subagents: %+v", afterB)
	}
}
