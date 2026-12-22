//go:build !windows

package shell

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// shellProcess is a running shell and its process group. The shell is started
// with Setsid, so it leads a new session and a new process group whose PGID
// equals its PID; background children (`cmd &`) of a non-interactive shell stay
// in that group, so signalling -PGID reaches the whole tree.
type shellProcess struct {
	cmd  *exec.Cmd
	pgid int

	mu       sync.Mutex
	released bool
}

func startShellProcess(l shellLaunch) (*shellProcess, error) {
	cmd := exec.Command(l.Path, l.Args...)
	cmd.Dir = l.Dir
	cmd.Env = l.Env
	if l.Stdin != nil {
		cmd.Stdin = bytes.NewReader(l.Stdin)
	}
	cmd.Stdout = l.Out
	cmd.Stderr = l.Out
	cmd.WaitDelay = 1 * time.Second
	// Setsid (rather than Setpgid) also detaches the command from ace's
	// controlling terminal: anything that opens /dev/tty to prompt (ssh, sudo,
	// gpg pinentry, ...) fails immediately with ENXIO instead of stopping the
	// job with SIGTTIN/SIGTTOU or stealing keystrokes from ace's terminal.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	// A session leader's PGID is its own PID.
	return &shellProcess{cmd: cmd, pgid: cmd.Process.Pid}, nil
}

// Pid returns the shell's process ID.
func (p *shellProcess) Pid() int {
	return p.cmd.Process.Pid
}

// Wait blocks until the shell exits. A non-nil error means the wait itself
// failed (or I/O did not finish within WaitDelay), not that the shell exited
// non-zero. When WaitDelay expires after the shell itself has already exited,
// its real exit code is preserved alongside exec.ErrWaitDelay; otherwise the
// returned code is -1.
func (p *shellProcess) Wait() (int, error) {
	err := p.cmd.Wait()
	if err == nil {
		return 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitCode(exitErr.ProcessState), nil
	}
	if errors.Is(err, exec.ErrWaitDelay) && p.cmd.ProcessState != nil {
		return exitCode(p.cmd.ProcessState), err
	}
	return -1, err
}

// exitCode returns the exit code of ps as shells report it: 128 plus the signal
// number if a signal ended the process. ProcessState.ExitCode is -1 then, which
// Run reports only for a timeout or a cancellation. The shell often replaces
// itself with a script's only command, so a program that crashes ends up here.
func exitCode(ps *os.ProcessState) int {
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return ps.ExitCode()
}

// KillTree terminates the whole process group (SIGTERM, then SIGKILL).
func (p *shellProcess) KillTree() {
	p.mu.Lock()
	released := p.released
	p.mu.Unlock()
	if released {
		return
	}
	if p.pgid > 0 {
		_ = syscall.Kill(-p.pgid, syscall.SIGTERM)
		time.Sleep(300 * time.Millisecond)
		_ = syscall.Kill(-p.pgid, syscall.SIGKILL)
		return
	}
	_ = p.cmd.Process.Kill()
}

// Release kills any processes still left in the group (e.g. background
// grandchildren holding the output pipe open). It is idempotent.
func (p *shellProcess) Release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.released {
		return
	}
	p.released = true
	if p.pgid > 0 {
		_ = syscall.Kill(-p.pgid, syscall.SIGKILL)
	}
}

// containmentSelfTest is Windows-only; Unix process groups need no self-test.
func containmentSelfTest(EnvInfo) string {
	return ""
}
