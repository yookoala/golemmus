package tool

import (
	"context"
	"os"
	"path/filepath"
)

type workDirContextKey struct{}

// WithWorkDir returns a context that carries the working directory for
// workspace tools without changing the process-wide working directory.
func WithWorkDir(ctx context.Context, workDir string) context.Context {
	return context.WithValue(ctx, workDirContextKey{}, workDir)
}

// WorkDirFrom returns the working directory explicitly carried by ctx.
func WorkDirFrom(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	workDir, _ := ctx.Value(workDirContextKey{}).(string)
	return workDir
}

func effectiveWorkDir(ctx context.Context) string {
	if workDir := WorkDirFrom(ctx); workDir != "" {
		return workDir
	}
	if security := SecurityContextFrom(ctx); security != nil && security.WorkDir != "" {
		return security.WorkDir
	}
	workDir, err := os.Getwd()
	if err != nil {
		return "."
	}
	return workDir
}

func resolveToolPath(ctx context.Context, target string) string {
	if filepath.IsAbs(target) {
		return target
	}
	return filepath.Join(effectiveWorkDir(ctx), target)
}
