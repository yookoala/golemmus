package agent

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/yookoala/golemmus/pkg/tool"
)

// SkillInspectionEntry describes one skill loaded into a session agent.
type SkillInspectionEntry struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Path        string `json:"path,omitempty"`
	Scope       string `json:"scope,omitempty"` // "global", "config", or "project"
}

// SkillsSnapshot is a point-in-time view of a session's loaded skills.
type SkillsSnapshot struct {
	Directory    string                 `json:"directory,omitempty"`
	Home         string                 `json:"home,omitempty"`
	SearchedDirs []string               `json:"searched_dirs,omitempty"`
	Skills       []SkillInspectionEntry `json:"skills"`
}

// ToolInspectionEntry describes one tool available to the active session agent.
type ToolInspectionEntry struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// ToolsSnapshot is a point-in-time view of a session's registered tools.
type ToolsSnapshot struct {
	AgentProfile string                `json:"agent_profile,omitempty"`
	Executor     string                `json:"executor,omitempty"`
	Tools        []ToolInspectionEntry `json:"tools"`
}

// LoadedSkills returns a point-in-time snapshot of the skills loaded into the
// agent and the skill directories searched for workDir. Callers that own the
// session directory (such as the hub) pass it explicitly; when workDir is empty
// it falls back to the agent's local working directory.
func (a *Agent) LoadedSkills(workDir string) SkillsSnapshot {
	home, _ := os.UserHomeDir()
	if a == nil {
		return SkillsSnapshot{
			Directory:    workDir,
			Home:         home,
			SearchedDirs: tool.SkillDirsForWorkdir(workDir),
			Skills:       []SkillInspectionEntry{},
		}
	}
	if workDir == "" {
		workDir = a.spec.LocalWorkDir()
	}
	searched := tool.SkillDirsForWorkdir(workDir)
	skillsMap := a.spec.Skills()
	entries := make([]SkillInspectionEntry, 0, len(skillsMap))
	for name, info := range skillsMap {
		entryName := info.Name
		if entryName == "" {
			entryName = name
		}
		entries = append(entries, SkillInspectionEntry{
			Name:        entryName,
			Description: strings.TrimSpace(info.Description),
			Path:        info.Path,
			Scope:       classifySkillScope(info.Path, workDir, home),
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name < entries[j].Name
	})
	return SkillsSnapshot{
		Directory:    workDir,
		Home:         home,
		SearchedDirs: searched,
		Skills:       entries,
	}
}

// LoadedTools returns a point-in-time snapshot of the tools exposed to the
// model under the active agent profile's security/permission context.
func (a *Agent) LoadedTools() ToolsSnapshot {
	if a == nil {
		return ToolsSnapshot{Tools: []ToolInspectionEntry{}}
	}
	profileName := "default"
	if name := strings.TrimSpace(a.spec.AgentState().Name); name != "" {
		profileName = name
	}
	execLabel := a.ActiveExecutorState().Label
	entries := []ToolInspectionEntry{}
	if a.tools != nil {
		toolCtx := tool.WithSecurityContext(context.Background(), a.spec.SecurityContext())
		infos := a.tools.InfoForContext(toolCtx)
		entries = make([]ToolInspectionEntry, 0, len(infos))
		for _, info := range infos {
			if info.Function == nil || info.Function.Name == "" {
				continue
			}
			entries = append(entries, ToolInspectionEntry{
				Name:        info.Function.Name,
				Description: firstLineTrimmed(info.Function.Description),
			})
		}
		sort.Slice(entries, func(i, j int) bool {
			return entries[i].Name < entries[j].Name
		})
	}
	return ToolsSnapshot{
		AgentProfile: profileName,
		Executor:     execLabel,
		Tools:        entries,
	}
}

func classifySkillScope(skillPath, workDir, home string) string {
	if skillPath == "" {
		return ""
	}
	if workDir != "" {
		for _, root := range []string{
			filepath.Join(workDir, ".golemmus", "skills"),
			filepath.Join(workDir, ".claude", "skills"),
			filepath.Join(workDir, ".agents", "skills"),
		} {
			if pathWithinRoot(skillPath, root) {
				return "project"
			}
		}
	}
	if home != "" {
		if pathWithinRoot(skillPath, filepath.Join(home, ".config", "golemmus", "skills")) {
			return "config"
		}
		for _, root := range []string{
			filepath.Join(home, ".claude", "skills"),
			filepath.Join(home, ".agents", "skills"),
		} {
			if pathWithinRoot(skillPath, root) {
				return "global"
			}
		}
	}
	return ""
}

func pathWithinRoot(path, root string) bool {
	if path == "" || root == "" {
		return false
	}
	cleanPath := filepath.Clean(path)
	cleanRoot := filepath.Clean(root)
	if cleanPath == cleanRoot {
		return true
	}
	if !strings.HasSuffix(cleanRoot, string(os.PathSeparator)) {
		cleanRoot += string(os.PathSeparator)
	}
	return strings.HasPrefix(cleanPath, cleanRoot)
}

func firstLineTrimmed(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
