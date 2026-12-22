//go:build !windows

package shell

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// descendantScript starts a background grandchild (`sleep &`) and a native
// child. For "exit" the child is an orphaned great-grandchild left running when
// the script exits; for "timeout"/"cancel" it is a foreground process.
func descendantScript(mode string) string {
	s := "sleep 60 &\necho \"ACE_BG_PID=$!\"\n"
	if mode == "exit" {
		return s + "sh -c 'sleep 60 & echo \"ACE_FG_PID=$!\"'\nexit 0\n"
	}
	return s + "sh -c 'echo \"ACE_FG_PID=$$\"; exec sleep 60'\n"
}

var (
	reBGPID = regexp.MustCompile(`ACE_BG_PID=(\d+)`)
	reFGPID = regexp.MustCompile(`ACE_FG_PID=(\d+)`)
)

func resolveDescendants(output string) map[string]int {
	found := map[string]int{}
	if m := reBGPID.FindStringSubmatch(output); m != nil {
		found["bg"], _ = strconv.Atoi(m[1])
	}
	if m := reFGPID.FindStringSubmatch(output); m != nil {
		found["fg"], _ = strconv.Atoi(m[1])
	}
	return found
}

type procWatch struct {
	pid int
}

func watchProcess(pid int) (*procWatch, error) {
	return &procWatch{pid: pid}, nil
}

func (w *procWatch) alive() bool {
	if err := syscall.Kill(w.pid, 0); errors.Is(err, syscall.ESRCH) {
		return false
	}
	if runtime.GOOS == "linux" {
		// A zombie still answers kill(pid, 0) until it is reaped; it is dead.
		if b, err := os.ReadFile("/proc/" + strconv.Itoa(w.pid) + "/stat"); err == nil {
			if i := strings.LastIndexByte(string(b), ')'); i >= 0 && i+2 < len(b) && b[i+2] == 'Z' {
				return false
			}
		}
	}
	return true
}

func (w *procWatch) gone(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if !w.alive() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (w *procWatch) kill() {
	_ = syscall.Kill(w.pid, syscall.SIGKILL)
}

func (w *procWatch) close() {}

// With Setsid the shell is a session leader (PGID == SID == PID), its
// background children share that process group, and it has no controlling
// terminal, so /dev/tty cannot be opened.
func TestUnixShellIsSessionLeaderWithoutControllingTTY(t *testing.T) {
	runner := NewRunner(t.TempDir(), nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reShell := regexp.MustCompile(`ACE_SHELL_PID=(\d+)`)
	reTTY := regexp.MustCompile(`ACE_TTY=(\w+)`)
	var out strings.Builder
	type ids struct{ shell, bg int }
	got := make(chan ids, 1)
	sent := false
	script := "echo \"ACE_SHELL_PID=$$\"\n" +
		"if (exec 3</dev/tty) 2>/dev/null; then echo ACE_TTY=open; else echo ACE_TTY=none; fi\n" +
		"sleep 60 &\necho \"ACE_BG_PID=$!\"\nwait\n"
	res := make(chan Result, 1)
	go func() {
		res <- runner.Run(ctx, Request{CallID: "c-sid", Command: script, Timeout: 30 * time.Second, OnOutput: func(chunk string) {
			out.WriteString(chunk)
			s := out.String()
			ms, mb := reShell.FindStringSubmatch(s), reBGPID.FindStringSubmatch(s)
			if !sent && ms != nil && mb != nil {
				sp, _ := strconv.Atoi(ms[1])
				bp, _ := strconv.Atoi(mb[1])
				got <- ids{sp, bp}
				sent = true
			}
		}})
	}()
	var p ids
	select {
	case p = <-got:
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatalf("shell did not report its PIDs: %+v", <-res)
	}
	pgid, err := syscall.Getpgid(p.shell)
	if err != nil || pgid != p.shell {
		t.Errorf("shell pgid = %d (%v), want its own pid %d", pgid, err, p.shell)
	}
	if bgPgid, err := syscall.Getpgid(p.bg); err != nil || bgPgid != p.shell {
		t.Errorf("background child pgid = %d (%v), want shell pgid %d", bgPgid, err, p.shell)
	}
	cancel()
	r := <-res
	if m := reTTY.FindStringSubmatch(r.FormattedText); m == nil || m[1] != "none" {
		t.Errorf("command could open /dev/tty (want no controlling terminal): %s", r.FormattedText)
	}
	w := &procWatch{pid: p.bg}
	if !w.gone(3 * time.Second) {
		w.kill()
		t.Errorf("background child %d survived cancel", p.bg)
	}
}

// A command that dies from a signal of its own must not look like a timeout or a
// cancellation, which report -1.
func TestUnixSignalDeathReportsShellExitCode(t *testing.T) {
	runner := NewRunner(t.TempDir(), nil)
	for _, tc := range []struct {
		command string
		want    int
	}{
		{"kill -SEGV $$", 139},
		{"exec sh -c 'kill -KILL $$'", 137},
		{"sh -c 'kill -TERM $$'; exit $?", 143},
	} {
		res := runner.Run(context.Background(), Request{CallID: "c-sig", Command: tc.command, Timeout: 20 * time.Second})
		if res.ExitCode != tc.want || res.TimedOut || res.Canceled {
			t.Errorf("%q: exit code %d (timed out %v, canceled %v), want %d", tc.command, res.ExitCode, res.TimedOut, res.Canceled, tc.want)
		}
	}
}

// Git must not ask for credentials through the desktop's SSH_ASKPASS dialog.
func TestUnixGitDoesNotRunSSHAskpass(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="ace"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	dir := t.TempDir()
	marker := filepath.Join(dir, "asked")
	helper := filepath.Join(dir, "askpass.sh")
	if err := os.WriteFile(helper, []byte("#!/bin/sh\necho asked >>'"+marker+"'\necho someone\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSH_ASKPASS", helper)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_ASKPASS", "") // restored after the test
	_ = os.Unsetenv("GIT_ASKPASS")
	t.Setenv("no_proxy", "*")
	res := NewRunner(dir, nil).Run(context.Background(), Request{CallID: "c-ask", Command: "git ls-remote " + srv.URL + "/repo.git", Timeout: 20 * time.Second})
	if res.ExitCode != 128 || !strings.Contains(res.FormattedText, "terminal prompts disabled") {
		t.Errorf("git should fail without prompting: %+v", res)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("git ran the SSH_ASKPASS helper")
	}
}

// Scripts above the -c limit run from a scratch file with stdin=/dev/null, so a
// stdin reader in the middle cannot swallow the rest of the script.
func TestUnixLargeScriptStdinReaderDoesNotSwallowScript(t *testing.T) {
	scratch := filepath.Join(t.TempDir(), "scratch")
	runner := NewRunner(t.TempDir(), nil)
	runner.SetScratchDir(scratch)
	script := "# " + strings.Repeat("x", maxInlineScriptBytes+10) + "\n" +
		"cat\n" +
		"echo after-cat-ran\n"
	res := runner.Run(context.Background(), Request{CallID: "c-large", Command: script, Timeout: 20 * time.Second})
	if res.ExitCode != 0 || !strings.Contains(res.FormattedText, "after-cat-ran") {
		t.Fatalf("large script lost lines after a stdin reader: %+v", res)
	}
	entries, _ := os.ReadDir(scratch)
	if len(entries) != 0 {
		t.Fatalf("scratch script not deleted: %v", entries)
	}
}
