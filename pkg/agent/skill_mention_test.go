package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/tool"
)

type recordingEventPublisher struct {
	events []*Event
}

func (p *recordingEventPublisher) SetContext(string, string) {}
func (p *recordingEventPublisher) Emit(ev *Event) {
	if ev != nil {
		cp := *ev
		p.events = append(p.events, &cp)
	}
}
func (p *recordingEventPublisher) EmitStandalone(ev *Event)                        { p.Emit(ev) }
func (p *recordingEventPublisher) EmitCommand(*Request, CommandStatus, string, string) {}
func (p *recordingEventPublisher) Subscribe(ModelState) (<-chan *Event, func())    { return nil, nil }
func (p *recordingEventPublisher) Receive() (*Event, error)                        { return nil, nil }
func (p *recordingEventPublisher) Close()                                          {}

func TestComposedSystemPromptOmitsEmptySkills(t *testing.T) {
	spec := newAgentSpec()
	spec.SetSystemPrompt("base prompt")
	spec.SetSkills(nil)
	if got := spec.ComposedSystemPrompt(); got != "base prompt" {
		t.Fatalf("ComposedSystemPrompt() with nil skills = %q, want %q", got, "base prompt")
	}
	spec.SetSkills(tool.SkillInfos{})
	if got := spec.ComposedSystemPrompt(); got != "base prompt" {
		t.Fatalf("ComposedSystemPrompt() with empty skills = %q, want %q", got, "base prompt")
	}
}

func TestTurnRunner_ForceIncludeSkillMentions(t *testing.T) {
	dir := t.TempDir()
	skillDir := filepath.Join(dir, "audit-skill")
	if err := os.MkdirAll(filepath.Join(skillDir, "references"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: audit-skill\ndescription: Audit helper\n---\nFollow audit checklist.\n"), 0o644); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "references", "checklist.md"), []byte("item 1\n"), 0o644); err != nil {
		t.Fatalf("write checklist.md: %v", err)
	}

	skills, err := tool.DiscoverSkills(dir)
	if err != nil {
		t.Fatalf("DiscoverSkills: %v", err)
	}

	t.Run("user turn injects formatted skill once and emits operation notice", func(t *testing.T) {
		pub := &recordingEventPublisher{}
		ag := NewAgent(
			WithContext(context.Background()),
			WithSkills(skills),
			WithEventPublisher(pub),
		)
		ag.sess.Initialize(ag.spec.ComposedSystemPrompt())

		// No provider configured, so RunTurnWithOutcome will append the user message and fail cleanly at provider check.
		_ = ag.runner.RunTurnWithOutcome(&Request{
			Kind:    RequestKindUser,
			Content: "Please run @audit-skill and double check @audit-skill",
		})

		msgs := ag.sess.Messages()
		if len(msgs) != 2 {
			t.Fatalf("len(msgs) = %d, want 2", len(msgs))
		}
		userMsg := msgs[1]
		if userMsg.Role != session.RoleUser {
			t.Fatalf("role = %q, want user", userMsg.Role)
		}
		if len(userMsg.Parts) != 2 {
			t.Fatalf("len(userMsg.Parts) = %d, want 2 (prompt + 1 deduplicated skill)", len(userMsg.Parts))
		}
		if got := userMsg.Parts[0].(session.TextPart).Text; got != "Please run @audit-skill and double check @audit-skill" {
			t.Fatalf("Parts[0] = %q", got)
		}
		injected := userMsg.Parts[1].(session.TextPart).Text
		for _, want := range []string{
			`<skill_content name="audit-skill">`,
			"Follow audit checklist.",
			"<file>references/checklist.md</file>",
		} {
			if !strings.Contains(injected, want) {
				t.Errorf("injected skill part missing %q:\n%s", want, injected)
			}
		}

		foundNotice := false
		for _, ev := range pub.events {
			if ev.Type == EventTypeOperation && strings.Contains(ev.Content, "Included skill @audit-skill") {
				foundNotice = true
			}
		}
		if !foundNotice {
			t.Fatalf("expected operation notice 'Included skill @audit-skill', got %+v", pub.events)
		}
	})

	t.Run("security deny blocks force-include cleanly", func(t *testing.T) {
		pub := &recordingEventPublisher{}
		ag := NewAgent(
			WithContext(context.Background()),
			WithSkills(skills),
			WithEventPublisher(pub),
		)
		ag.spec.SetAgentProfile("restricted", "no skills", &tool.SecurityContext{
			AgentName: "restricted",
			Rules: []tool.PermissionRule{
				{Action: "skill", Resource: "audit-skill", Effect: tool.EffectDeny},
			},
		})
		ag.sess.Initialize(ag.spec.ComposedSystemPrompt())

		_ = ag.runner.RunTurnWithOutcome(&Request{
			Kind:    RequestKindUser,
			Content: "Use @audit-skill",
		})

		msgs := ag.sess.Messages()
		if len(msgs) != 2 || len(msgs[1].Parts) != 1 {
			t.Fatalf("denied skill should not be injected, got msgs=%+v", msgs)
		}
		foundSkip := false
		for _, ev := range pub.events {
			if ev.Type == EventTypeOperation && strings.Contains(ev.Content, "Skipped skill @audit-skill") {
				foundSkip = true
			}
		}
		if !foundSkip {
			t.Fatalf("expected operation notice 'Skipped skill @audit-skill', got %+v", pub.events)
		}
	})

	t.Run("non-user turns do not resolve @mentions", func(t *testing.T) {
		pub := &recordingEventPublisher{}
		ag := NewAgent(
			WithContext(context.Background()),
			WithSkills(skills),
			WithEventPublisher(pub),
		)
		ag.sess.Initialize(ag.spec.ComposedSystemPrompt())

		_ = ag.runner.RunTurnWithOutcome(&Request{
			Kind:    RequestKindSubagentEvent,
			Content: "[Subagent completed] mentioned @audit-skill",
		})

		msgs := ag.sess.Messages()
		if len(msgs) != 2 || len(msgs[1].Parts) != 1 {
			t.Fatalf("non-user turn should not inject skills, got parts=%d", len(msgs[1].Parts))
		}
	})
}
