//go:build !windows

package tools

import (
	"os/exec"
	"syscall"
	"time"
)

// shellCommand builds the shell invocation for POSIX hosts.
func shellCommand(command string) *exec.Cmd {
	if helper := resolveHelper(); helper != "" {
		return exec.Command(helper, "-c", command)
	}
	return exec.Command("bash", "-c", command)
}

// shellFallbackPossible reports whether the command was built from the
// optional helper rather than the host shell.
func shellFallbackPossible(cmd *exec.Cmd) bool {
	return cmd.Args[0] != "bash"
}

// fallbackShellCommand is the host shell used when a helper cannot start.
func fallbackShellCommand(command string) *exec.Cmd {
	return exec.Command("bash", "-c", command)
}

// procGroup is one child process group. Killing the group reaches every
// descendant, including grandchildren the shell did not wait for.
type procGroup struct {
	pid int
}

func startProcessGroup(cmd *exec.Cmd) (*procGroup, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &procGroup{pid: cmd.Process.Pid}, nil
}

func (p *procGroup) kill() {
	// An empty group has nothing to kill, and once the leader is reaped its
	// id may belong to an unrelated group by now.
	if p != nil && p.pid > 0 && !p.gone() {
		_ = syscall.Kill(-p.pid, syscall.SIGKILL)
	}
}

func (p *procGroup) gone() bool {
	if p == nil || p.pid <= 0 {
		return true
	}
	return syscall.Kill(-p.pid, 0) != nil
}

func (p *procGroup) waitGone(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if p.gone() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (p *procGroup) close() {}
