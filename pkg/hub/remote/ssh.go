// Package remote implements the SSH-based remote golemmus-hub probe, binary
// install/update, remote config check, provider testing, and config writing
// engine used by `golemmus hub setup`.
package remote

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Target identifies a remote SSH host.
type Target struct {
	Host    string
	User    string
	Port    int
	KeyFile string
}

// ValidateTarget checks that all SSH target fields are safe to pass to ssh(1)
// without option injection or control characters.
func ValidateTarget(t Target) error {
	host := strings.TrimSpace(t.Host)
	if host == "" {
		return errors.New("SSH host must not be empty")
	}
	if strings.HasPrefix(host, "-") {
		return fmt.Errorf("SSH host %q must not start with '-'", host)
	}
	if strings.ContainsAny(host, " \t\r\n\x00") {
		return fmt.Errorf("SSH host %q must not contain whitespace or control characters", host)
	}
	if user := strings.TrimSpace(t.User); user != "" {
		if strings.HasPrefix(user, "-") {
			return fmt.Errorf("SSH user %q must not start with '-'", user)
		}
		if strings.ContainsAny(user, " \t\r\n\x00") {
			return fmt.Errorf("SSH user %q must not contain whitespace or control characters", user)
		}
	}
	if keyFile := strings.TrimSpace(t.KeyFile); keyFile != "" {
		if strings.HasPrefix(keyFile, "-") {
			return fmt.Errorf("SSH key_file %q must not start with '-'", keyFile)
		}
		if strings.ContainsAny(keyFile, "\r\n\x00") {
			return fmt.Errorf("SSH key_file %q contains invalid control characters", keyFile)
		}
	}
	if t.Port < 0 || t.Port > 65535 {
		return fmt.Errorf("SSH port %d out of valid range (1-65535)", t.Port)
	}
	return nil
}

// ShellSingleQuote safely quotes s for POSIX sh(1).
func ShellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// SSHResult holds the captured output of one RunSSH invocation.
type SSHResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// SSHRunner abstracts system ssh execution so all setup flows can be unit-tested
// without a real sshd.
type SSHRunner interface {
	RunSSH(ctx context.Context, target Target, remoteScript string, stdin io.Reader) (SSHResult, error)
	StartSSHStream(ctx context.Context, target Target, remoteScript string) (io.ReadWriteCloser, error)
}

// ExecSSHRunner executes commands over the local system ssh(1) binary.
type ExecSSHRunner struct {
	SSHBinary string
}

func (r ExecSSHRunner) binary() string {
	if strings.TrimSpace(r.SSHBinary) != "" {
		return r.SSHBinary
	}
	return "ssh"
}

func buildSSHArgs(target Target, remoteScript string) []string {
	args := []string{
		"-T",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-o", "ExitOnForwardFailure=yes",
	}
	if user := strings.TrimSpace(target.User); user != "" {
		args = append(args, "-l", user)
	}
	if target.Port > 0 {
		args = append(args, "-p", strconv.Itoa(target.Port))
	}
	if keyFile := strings.TrimSpace(target.KeyFile); keyFile != "" {
		args = append(args, "-i", keyFile)
	}
	args = append(args, "--", strings.TrimSpace(target.Host), "sh -lc "+ShellSingleQuote(remoteScript))
	return args
}

func (r ExecSSHRunner) RunSSH(ctx context.Context, target Target, remoteScript string, stdin io.Reader) (SSHResult, error) {
	if err := ValidateTarget(target); err != nil {
		return SSHResult{}, err
	}
	cmd := exec.CommandContext(ctx, r.binary(), buildSSHArgs(target, remoteScript)...)
	cmd.Stdin = stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	res := SSHResult{
		Stdout: stdout.String(),
		Stderr: stderr.String(),
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
		} else {
			res.ExitCode = -1
		}
		return res, err
	}
	return res, nil
}

func (r ExecSSHRunner) StartSSHStream(ctx context.Context, target Target, remoteScript string) (io.ReadWriteCloser, error) {
	if err := ValidateTarget(target); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, r.binary(), buildSSHArgs(target, remoteScript)...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, err
	}
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()
	return &sshStreamConn{
		stdin:  stdin,
		stdout: stdout,
		onClose: func() error {
			select {
			case <-waitDone:
				return nil
			case <-time.After(2 * time.Second):
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
				<-waitDone
				return nil
			}
		},
	}, nil
}

type sshStreamConn struct {
	stdin     io.WriteCloser
	stdout    io.ReadCloser
	closeOnce sync.Once
	onClose   func() error
}

func (c *sshStreamConn) Read(p []byte) (int, error)  { return c.stdout.Read(p) }
func (c *sshStreamConn) Write(p []byte) (int, error) { return c.stdin.Write(p) }
func (c *sshStreamConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		err = errors.Join(c.stdin.Close(), c.stdout.Close())
		if c.onClose != nil {
			err = errors.Join(err, c.onClose())
		}
	})
	return err
}

// ParseSSHConfigHosts reads Host aliases from an ssh_config file (such as
// ~/.ssh/config), ignoring wildcard patterns (*, ?), negated patterns (!),
// and duplicates while preserving order.
func ParseSSHConfigHosts(path string) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	var hosts []string
	seen := make(map[string]bool)
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if idx := strings.IndexByte(line, '#'); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || !strings.EqualFold(fields[0], "Host") {
			continue
		}
		for _, alias := range fields[1:] {
			if strings.ContainsAny(alias, "*?!") || strings.HasPrefix(alias, "-") {
				continue
			}
			if !seen[alias] {
				seen[alias] = true
				hosts = append(hosts, alias)
			}
		}
	}
	return hosts
}
