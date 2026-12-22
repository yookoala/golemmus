package tool

import (
	"context"
	"sort"
	"strings"
)

type envContextKey struct{}

// WithEnv returns a context carrying extra environment variables for
// subprocess tools without mutating the current process environment.
func WithEnv(ctx context.Context, env map[string]string) context.Context {
	if len(env) == 0 {
		return ctx
	}
	cloned := make(map[string]string, len(env))
	for k, v := range env {
		cloned[k] = v
	}
	return context.WithValue(ctx, envContextKey{}, cloned)
}

// EnvFrom returns a defensive copy of the extra environment variables carried
// by ctx, or nil if none are set.
func EnvFrom(ctx context.Context) map[string]string {
	if ctx == nil {
		return nil
	}
	env, _ := ctx.Value(envContextKey{}).(map[string]string)
	if len(env) == 0 {
		return nil
	}
	cloned := make(map[string]string, len(env))
	for k, v := range env {
		cloned[k] = v
	}
	return cloned
}

// MergeEnv merges extra KEY->VALUE overrides onto base (typically os.Environ()).
// Existing keys matching extra are replaced in-place; remaining extra keys are
// appended in deterministic sorted order.
func MergeEnv(base []string, extra map[string]string) []string {
	if len(extra) == 0 {
		if base == nil {
			return nil
		}
		out := make([]string, len(base))
		copy(out, base)
		return out
	}

	merged := make([]string, 0, len(base)+len(extra))
	seen := make(map[string]struct{}, len(extra))
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if ok {
			if v, override := extra[k]; override {
				if _, already := seen[k]; !already {
					merged = append(merged, k+"="+v)
					seen[k] = struct{}{}
				}
				continue
			}
		}
		merged = append(merged, entry)
	}

	remaining := make([]string, 0, len(extra)-len(seen))
	for k := range extra {
		if _, already := seen[k]; !already {
			remaining = append(remaining, k)
		}
	}
	sort.Strings(remaining)
	for _, k := range remaining {
		merged = append(merged, k+"="+extra[k])
	}
	return merged
}
