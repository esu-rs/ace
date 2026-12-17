//go:build !windows

package shell

import (
	"os"
	"os/exec"
	"syscall"
	"time"
)

type procTreeGuard struct {
	pgid int
}

func (g *procTreeGuard) Close() {
	if g != nil && g.pgid > 0 {
		_ = syscall.Kill(-g.pgid, syscall.SIGKILL)
		g.pgid = 0
	}
}

func configureProbeIsolation(cmd *exec.Cmd) {
	configureProcIsolation(cmd)
}

func configureProcIsolation(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
}

func attachProcessTreeGuard(proc *os.Process) (*procTreeGuard, error) {
	if proc == nil {
		return nil, nil
	}
	return &procTreeGuard{pgid: proc.Pid}, nil
}

func killProcessTree(proc *os.Process, guard *procTreeGuard) {
	if guard != nil && guard.pgid > 0 {
		_ = syscall.Kill(-guard.pgid, syscall.SIGTERM)
		time.Sleep(300 * time.Millisecond)
		_ = syscall.Kill(-guard.pgid, syscall.SIGKILL)
		return
	}
	if proc != nil {
		_ = proc.Kill()
	}
}
