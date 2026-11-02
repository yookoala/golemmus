package tool

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type PermissionEffect string

const (
	EffectAllow PermissionEffect = "allow"
	EffectDeny  PermissionEffect = "deny"
)

type PermissionRule struct {
	Action   string           `yaml:"action" json:"action"`
	Resource string           `yaml:"resource" json:"resource"`
	Effect   PermissionEffect `yaml:"effect" json:"effect"`
}

type SecurityContext struct {
	AgentName string
	WorkDir   string
	Rules     []PermissionRule
}

type securityContextKey struct{}

func WithSecurityContext(ctx context.Context, sc *SecurityContext) context.Context {
	return context.WithValue(ctx, securityContextKey{}, sc)
}

func SecurityContextFrom(ctx context.Context) *SecurityContext {
	sc, _ := ctx.Value(securityContextKey{}).(*SecurityContext)
	return sc
}

var actionGroups = map[string][]string{
	"read":  {"read", "glob_search", "grep", "find"},
	"edit":  {"write_file", "edit_file", "append_file", "delete_file"},
	"write": {"write_file", "edit_file", "append_file", "delete_file"},
	"shell": {"bash"},
}

func actionMatches(action, toolName string) bool {
	if action == "*" || action == toolName {
		return true
	}
	if group, ok := actionGroups[action]; ok {
		for _, name := range group {
			if name == toolName {
				return true
			}
		}
	}
	matched, _ := filepath.Match(action, toolName)
	return matched
}

// CanUseTool reports whether a tool has any potentially permitted operation.
func CanUseTool(ctx context.Context, toolName string) bool {
	sc := SecurityContextFrom(ctx)
	if sc == nil || len(sc.Rules) == 0 {
		return true
	}
	denied := false
	for _, rule := range sc.Rules {
		if !actionMatches(rule.Action, toolName) {
			continue
		}
		if rule.Resource == "*" || rule.Resource == "**" {
			denied = rule.Effect == EffectDeny
		} else if rule.Effect == EffectAllow {
			denied = false
		}
	}
	return !denied
}

// CheckPathPermission checks a filesystem target against the active rules.
func CheckPathPermission(ctx context.Context, toolName, targetPath string) error {
	sc := SecurityContextFrom(ctx)
	if sc == nil || len(sc.Rules) == 0 {
		return nil
	}
	workDir := sc.WorkDir
	if workDir == "" {
		var err error
		workDir, err = os.Getwd()
		if err != nil {
			return err
		}
	}
	workDir, err := canonicalPath(workDir)
	if err != nil {
		return fmt.Errorf("resolve work directory: %w", err)
	}
	if !filepath.IsAbs(targetPath) {
		targetPath = filepath.Join(workDir, targetPath)
	}
	targetPath, err = canonicalPath(targetPath)
	if err != nil {
		return fmt.Errorf("resolve target path: %w", err)
	}
	relative, relErr := filepath.Rel(workDir, targetPath)
	inside := relErr == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
	relative = filepath.ToSlash(relative)

	decision := PermissionEffect("")
	for _, rule := range sc.Rules {
		if !actionMatches(rule.Action, toolName) {
			continue
		}
		resource := expandHome(rule.Resource)
		matched := false
		switch {
		case resource == "*":
			matched = true
		case filepath.IsAbs(resource):
			matched = pathPatternMatches(filepath.ToSlash(resource), filepath.ToSlash(targetPath))
		case inside:
			matched = pathPatternMatches(filepath.ToSlash(resource), relative)
		}
		if matched {
			decision = rule.Effect
		}
	}
	if decision == EffectAllow {
		return nil
	}
	return fmt.Errorf("agent %q is not permitted to use %s on path %q", sc.AgentName, toolName, targetPath)
}

// CheckCommandPermission checks a normalized command or skill name against rules.
func CheckCommandPermission(ctx context.Context, toolName, resource string) error {
	sc := SecurityContextFrom(ctx)
	if sc == nil || len(sc.Rules) == 0 {
		return nil
	}
	resource = strings.Join(strings.Fields(resource), " ")
	decision := PermissionEffect("")
	for _, rule := range sc.Rules {
		if actionMatches(rule.Action, toolName) && commandPatternMatches(strings.Join(strings.Fields(rule.Resource), " "), resource) {
			decision = rule.Effect
		}
	}
	if decision == EffectAllow {
		return nil
	}
	return fmt.Errorf("agent %q is not permitted to use %s command %q", sc.AgentName, toolName, resource)
}

func canonicalPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	current := abs
	var suffix []string
	for {
		resolved, resolveErr := filepath.EvalSymlinks(current)
		if resolveErr == nil {
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			return filepath.Clean(resolved), nil
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", resolveErr
		}
		suffix = append(suffix, filepath.Base(current))
		current = parent
	}
}

func expandHome(resource string) string {
	home, _ := os.UserHomeDir()
	if resource == "~" {
		return home
	}
	if strings.HasPrefix(resource, "~/") {
		return filepath.Join(home, resource[2:])
	}
	return strings.ReplaceAll(resource, "$HOME", home)
}

func pathPatternMatches(pattern, value string) bool {
	patternParts := strings.Split(strings.Trim(pattern, "/"), "/")
	valueParts := strings.Split(strings.Trim(value, "/"), "/")
	var match func(int, int) bool
	match = func(i, j int) bool {
		if i == len(patternParts) {
			return j == len(valueParts)
		}
		if patternParts[i] == "**" {
			if match(i+1, j) {
				return true
			}
			return j < len(valueParts) && match(i, j+1)
		}
		if j == len(valueParts) {
			return false
		}
		ok, err := filepath.Match(patternParts[i], valueParts[j])
		return err == nil && ok && match(i+1, j+1)
	}
	return match(0, 0)
}

func commandPatternMatches(pattern, value string) bool {
	p, v, star, retry := 0, 0, -1, 0
	for v < len(value) {
		if p < len(pattern) && (pattern[p] == value[v] || pattern[p] == '?') {
			p++
			v++
		} else if p < len(pattern) && pattern[p] == '*' {
			star, retry = p, v
			p++
		} else if star >= 0 {
			p = star + 1
			retry++
			v = retry
		} else {
			return false
		}
	}
	for p < len(pattern) && pattern[p] == '*' {
		p++
	}
	return p == len(pattern)
}
