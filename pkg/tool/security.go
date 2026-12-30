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

type AllowedPath struct {
	Path     string `yaml:"path" json:"path"`
	ReadOnly bool   `yaml:"read_only,omitempty" json:"read_only,omitempty"`
}

type SecurityContext struct {
	AgentName    string
	WorkDir      string
	AllowedPaths []AllowedPath
	Rules        []PermissionRule
	Parent       *SecurityContext
}

// CloneSecurityContext returns a deep copy of a security context and its parent chain.
func CloneSecurityContext(sc *SecurityContext) *SecurityContext {
	if sc == nil {
		return nil
	}
	clone := *sc
	clone.AllowedPaths = append([]AllowedPath(nil), sc.AllowedPaths...)
	clone.Rules = append([]PermissionRule(nil), sc.Rules...)
	clone.Parent = CloneSecurityContext(sc.Parent)
	return &clone
}

// NarrowSecurityContext creates a child security context whose permissions are
// constrained by a deep copy of the parent's context.
func NarrowSecurityContext(parent *SecurityContext, agentName, workDir string, rules []PermissionRule) *SecurityContext {
	if parent == nil && len(rules) == 0 {
		return nil
	}
	var allowedPaths []AllowedPath
	if parent != nil {
		if workDir == "" {
			workDir = parent.WorkDir
		}
		allowedPaths = append([]AllowedPath(nil), parent.AllowedPaths...)
	}
	return &SecurityContext{
		AgentName:    agentName,
		WorkDir:      workDir,
		AllowedPaths: allowedPaths,
		Rules:        append([]PermissionRule(nil), rules...),
		Parent:       CloneSecurityContext(parent),
	}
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
	"read":     {"read", "glob_search", "grep", "find", "golemmus_models", "golemmus_agents", "golemmus_agents_md", ToolSearchName},
	"edit":     {"write_file", "edit_file", "append_file", "delete_file"},
	"write":    {"write_file", "edit_file", "append_file", "delete_file"},
	"shell":    {"bash", "bash_inspect", "bash_terminate"},
	"subagent": {"subagent_spawn", "subagent_send", "subagent_inspect", "subagent_terminate"},
}

func actionMatches(action, toolName string) bool {
	if action == "*" || action == toolName {
		return true
	}
	if action == "mcp" && strings.HasPrefix(toolName, "mcp__") {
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
	return canUseTool(SecurityContextFrom(ctx), toolName)
}

func canUseTool(sc *SecurityContext, toolName string) bool {
	if sc == nil {
		return true
	}
	if sc.Parent != nil && !canUseTool(sc.Parent, toolName) {
		return false
	}
	if len(sc.Rules) == 0 {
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
	return checkPathPermission(ctx, SecurityContextFrom(ctx), toolName, targetPath)
}

func checkPathPermission(ctx context.Context, sc *SecurityContext, toolName, targetPath string) error {
	if sc == nil {
		return nil
	}
	workDir := sc.WorkDir
	if workDir == "" {
		workDir = WorkDirFrom(ctx)
	}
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
	if sc.Parent != nil {
		if err := checkPathPermission(ctx, sc.Parent, toolName, targetPath); err != nil {
			return err
		}
	}
	best := matchAllowedMount(workDir, sc.AllowedPaths, targetPath)
	if best != nil && best.readOnly && actionMatches("write", toolName) {
		return fmt.Errorf("agent %q is not permitted to use %s on read-only path %q", sc.AgentName, toolName, targetPath)
	}
	if len(sc.Rules) == 0 {
		return nil
	}
	inside := best != nil
	relative := ""
	if best != nil {
		relative = best.relative
	}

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
	return checkCommandPermission(SecurityContextFrom(ctx), toolName, resource)
}

func checkCommandPermission(sc *SecurityContext, toolName, resource string) error {
	if sc == nil {
		return nil
	}
	if sc.Parent != nil {
		if err := checkCommandPermission(sc.Parent, toolName, resource); err != nil {
			return err
		}
	}
	if len(sc.Rules) == 0 {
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
	if !filepath.IsAbs(path) {
		workDir, err := os.Getwd()
		if err != nil {
			return "", err
		}
		path = workDir + string(filepath.Separator) + path
	}
	current, parts := splitAbsolutePath(path)
	missing := false
	for index, links := 0, 0; index < len(parts); index++ {
		part := parts[index]
		switch part {
		case "", ".":
			continue
		case "..":
			current = filepath.Dir(current)
			if missing {
				if _, err := os.Stat(current); err == nil {
					missing = false
				} else if !os.IsNotExist(err) {
					return "", err
				}
			}
			continue
		}
		candidate := filepath.Join(current, part)
		if missing {
			current = candidate
			continue
		}
		resolved, err := filepath.EvalSymlinks(candidate)
		if err == nil {
			current = resolved
			continue
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		info, lstatErr := os.Lstat(candidate)
		if lstatErr == nil && info.Mode()&os.ModeSymlink != 0 {
			links++
			if links > 40 {
				return "", fmt.Errorf("too many symlinks while resolving %q", path)
			}
			target, readErr := os.Readlink(candidate)
			if readErr != nil {
				return "", readErr
			}
			remaining := append([]string(nil), parts[index+1:]...)
			var targetParts []string
			if filepath.IsAbs(target) {
				current, targetParts = splitAbsolutePath(target)
			} else {
				targetParts = splitPathComponents(target)
			}
			parts = append(append(parts[:index], targetParts...), remaining...)
			index--
			continue
		}
		if lstatErr != nil && !os.IsNotExist(lstatErr) {
			return "", lstatErr
		}
		current = candidate
		missing = true
	}
	return filepath.Clean(current), nil
}

func splitAbsolutePath(path string) (string, []string) {
	volume := filepath.VolumeName(path)
	root := volume + string(filepath.Separator)
	remainder := strings.TrimPrefix(path, root)
	if volume != "" && remainder == path {
		remainder = strings.TrimPrefix(path, volume)
	}
	return root, splitPathComponents(remainder)
}

func splitPathComponents(path string) []string {
	return strings.FieldsFunc(path, func(char rune) bool {
		return char == filepath.Separator || (filepath.Separator == '\\' && char == '/')
	})
}

func expandHome(resource string) string {
	home, _ := os.UserHomeDir()
	if resource == "~" {
		return home
	}
	if strings.HasPrefix(resource, "~/") {
		return filepath.Join(home, resource[2:])
	}
	resource = strings.ReplaceAll(resource, "${HOME}", home)
	return strings.ReplaceAll(resource, "$HOME", home)
}

type resolvedMount struct {
	path     string
	relative string
	readOnly bool
	explicit bool
}

func matchAllowedMount(workDir string, allowedPaths []AllowedPath, targetPath string) *resolvedMount {
	var best *resolvedMount
	if rel, err := filepath.Rel(workDir, targetPath); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		best = &resolvedMount{
			path:     workDir,
			relative: filepath.ToSlash(rel),
			readOnly: false,
			explicit: false,
		}
	}
	for _, entry := range allowedPaths {
		raw := expandHome(strings.TrimSpace(entry.Path))
		if raw == "" {
			continue
		}
		if !filepath.IsAbs(raw) {
			raw = filepath.Join(workDir, raw)
		}
		mountPath, err := canonicalPath(raw)
		if err != nil {
			continue
		}
		info, statErr := os.Stat(mountPath)
		var entryRel string
		if statErr == nil && !info.IsDir() {
			if targetPath != mountPath {
				continue
			}
			entryRel = filepath.Base(targetPath)
		} else {
			rel, relErr := filepath.Rel(mountPath, targetPath)
			if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				continue
			}
			if targetPath == mountPath && (statErr != nil || !info.IsDir()) {
				entryRel = filepath.Base(targetPath)
			} else {
				entryRel = filepath.ToSlash(rel)
			}
		}
		if best == nil || len(mountPath) > len(best.path) || (mountPath == best.path && (!best.explicit || entry.ReadOnly)) {
			best = &resolvedMount{
				path:     mountPath,
				relative: entryRel,
				readOnly: entry.ReadOnly,
				explicit: true,
			}
		}
	}
	return best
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
