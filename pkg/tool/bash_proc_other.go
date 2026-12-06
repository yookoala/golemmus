//go:build windows

package tool

import "os/exec"

func configureBashProcessGroup(cmd *exec.Cmd) {
	_ = cmd
}
