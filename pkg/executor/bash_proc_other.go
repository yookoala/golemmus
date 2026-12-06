//go:build windows

package executor

import (
	"os/exec"
	"time"
)

func setBashProcessGroup(cmd *exec.Cmd) {
	_ = cmd
}

func terminateBashProcessGroup(cmd *exec.Cmd, done <-chan struct{}, grace time.Duration) {
	_ = done
	_ = grace
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}
