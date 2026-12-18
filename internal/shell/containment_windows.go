//go:build windows

package shell

import (
	"bufio"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

const (
	containmentPIDMarker = "ACE_CONTAINMENT_PID="
	// The grandchild is a short-lived local native process (no network/ICMP
	// dependency) that sleeps longer than containmentKillBudget and exits on
	// its own even if ace dies mid-test; the shell itself is always inside the
	// kill-on-close job.
	containmentProbeScript = `$__p = Start-Process -FilePath (Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe') -ArgumentList '-NoProfile','-NonInteractive','-Command','Start-Sleep -Seconds 10' -NoNewWindow -PassThru; ` +
		`[Console]::Out.WriteLine('` + containmentPIDMarker + `' + $__p.Id); [Console]::Out.Flush(); Start-Sleep -Seconds 10`
	containmentStartBudget = 8 * time.Second
	containmentKillBudget  = 2 * time.Second
)

type containmentReport struct {
	// contained: the grandchild was inside the job and died with it.
	contained bool
	// verified: the self-test ran far enough to observe the grandchild.
	verified bool
	detail   string
}

// containmentSelfTest launches the shell through the real launch path with a
// script that starts a native grandchild, and checks that the grandchild is in
// the shell's Job Object and is killed with it. It returns a warning for
// EnvInfo.Warning, or "" when containment works.
func containmentSelfTest(info EnvInfo) string {
	if !info.IsPS || info.ShellPath == "" {
		return ""
	}
	rep := runContainmentSelfTest(info.ShellPath)
	switch {
	case rep.contained:
		return ""
	case rep.verified:
		return "Process-tree containment self-test FAILED (" + rep.detail + "): child processes started by shell commands may escape ace's Windows Job Object, " +
			"so cancel/timeout may leave child processes running (still holding files, ports, or the working directory) after a command ends. " +
			"Prefer commands that exit on their own and avoid starting background or long-running processes."
	default:
		return "Process-tree containment could not be verified at startup (" + rep.detail + "): cancel/timeout may leave child processes running after a command ends."
	}
}

func runContainmentSelfTest(shellPath string) containmentReport {
	pr, pw, err := os.Pipe()
	if err != nil {
		return containmentReport{detail: "create pipe: " + err.Error()}
	}
	defer pr.Close()

	args, stdin := powerShellArgs(containmentProbeScript)
	proc, err := startShellProcess(shellLaunch{
		Path:  shellPath,
		Args:  args,
		Stdin: stdin,
		Env:   buildNonInteractiveEnv(os.Environ()),
		Out:   pw,
	})
	_ = pw.Close()
	if err != nil {
		return containmentReport{detail: "could not start the shell: " + err.Error()}
	}
	// Terminates the job (shell + contained descendants) on every return path.
	defer proc.Release()

	pidCh := make(chan uint32, 1)
	go func() {
		sc := bufio.NewScanner(pr)
		sent := false
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if !sent && strings.HasPrefix(line, containmentPIDMarker) {
				if v, err := strconv.ParseUint(strings.TrimPrefix(line, containmentPIDMarker), 10, 32); err == nil {
					pidCh <- uint32(v)
					sent = true
				}
			}
		}
		_, _ = io.Copy(io.Discard, pr)
	}()

	timer := time.NewTimer(containmentStartBudget)
	defer timer.Stop()
	var pid uint32
	select {
	case pid = <-pidCh:
	case <-timer.C:
		return containmentReport{detail: "the self-test shell did not report its child process within " + containmentStartBudget.String()}
	}

	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		return containmentReport{detail: "could not open the self-test child process: " + err.Error()}
	}
	defer windows.CloseHandle(h)
	// Never leave the grandchild behind, whatever the outcome.
	defer func() {
		if ev, _ := windows.WaitForSingleObject(h, 0); ev != windows.WAIT_OBJECT_0 {
			_ = windows.TerminateProcess(h, 1)
		}
	}()

	inJob, err := proc.jobContains(h)
	if err != nil {
		return containmentReport{verified: true, detail: err.Error()}
	}
	if !inJob {
		detail := "a native child process of the shell was not inside ace's Job Object"
		if desktopAppPolicyUnsupported.Load() {
			detail += "; this Windows version does not support the desktop-app breakaway policy needed for Microsoft Store PowerShell"
		}
		return containmentReport{verified: true, detail: detail}
	}

	proc.KillTree()
	if ev, _ := windows.WaitForSingleObject(h, uint32(containmentKillBudget.Milliseconds())); ev != windows.WAIT_OBJECT_0 {
		return containmentReport{verified: true, detail: "a native child process survived Job Object termination"}
	}
	return containmentReport{verified: true, contained: true}
}
