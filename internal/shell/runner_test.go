package shell

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// A timed-out, canceled, or normally exiting command must not leave its native
// child or background grandchild running (verified by PID, not by pipe EOF).
func TestRunnerKillsDescendantsAfterExitCancelAndTimeout(t *testing.T) {
	runner := NewRunner(t.TempDir(), nil)
	for _, mode := range []string{"exit", "cancel", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var (
				mu      sync.Mutex
				out     strings.Builder
				watches = map[string]*procWatch{}
			)
			defer func() {
				mu.Lock()
				defer mu.Unlock()
				for _, w := range watches {
					w.kill() // never leak a probe process, even on failure
					w.close()
				}
			}()
			addWatches := func(found map[string]int) int {
				mu.Lock()
				defer mu.Unlock()
				for kind, pid := range found {
					if pid <= 0 || watches[kind] != nil {
						continue
					}
					w, err := watchProcess(pid)
					if err != nil {
						t.Errorf("open %s descendant %d: %v", kind, pid, err)
						continue
					}
					watches[kind] = w
				}
				return len(watches)
			}
			snapshot := func() string {
				mu.Lock()
				defer mu.Unlock()
				return out.String()
			}

			ready := make(chan struct{})
			stop := make(chan struct{})
			var pollWG sync.WaitGroup
			pollWG.Add(1)
			go func() {
				defer pollWG.Done()
				signaled := false
				tick := time.NewTicker(25 * time.Millisecond)
				defer tick.Stop()
				for {
					if n := addWatches(resolveDescendants(snapshot())); n == 2 && !signaled {
						close(ready)
						signaled = true
					}
					select {
					case <-stop:
						return
					case <-tick.C:
					}
				}
			}()

			req := Request{
				CallID:  "c-tree-" + mode,
				Command: descendantScript(mode),
				Timeout: 60 * time.Second,
				OnOutput: func(chunk string) {
					mu.Lock()
					out.WriteString(chunk)
					mu.Unlock()
				},
			}
			switch mode {
			case "timeout":
				req.Timeout = 5 * time.Second
			case "cancel":
				go func() {
					select {
					case <-ready:
					case <-time.After(20 * time.Second):
					}
					cancel()
				}()
			}

			t0 := time.Now()
			res := runner.Run(ctx, req)
			elapsed := time.Since(t0)
			close(stop)
			pollWG.Wait()
			// Late pass: PIDs printed just before a normal exit.
			if n := addWatches(resolveDescendants(snapshot())); n != 2 {
				t.Fatalf("did not observe both descendants (got %d): %s", n, res.FormattedText)
			}

			switch mode {
			case "exit":
				if res.ExitCode != 0 || res.TimedOut || res.Canceled {
					t.Fatalf("expected clean exit, got %+v", res)
				}
			case "cancel":
				if !res.Canceled || res.TimedOut || res.ExitCode != -1 {
					t.Fatalf("expected canceled with exit code -1, got %+v", res)
				}
			case "timeout":
				if !res.TimedOut || res.Canceled || res.ExitCode != -1 {
					t.Fatalf("expected timed out with exit code -1, got %+v", res)
				}
			}
			if elapsed > 20*time.Second {
				t.Fatalf("command took too long to finish/kill: %v", elapsed)
			}

			mu.Lock()
			defer mu.Unlock()
			for kind, w := range watches {
				if !w.gone(3 * time.Second) {
					t.Errorf("%s: %s descendant (pid %d) still running after Run returned", mode, kind, w.pid)
				}
			}
		})
	}
}

func TestRunnerKilledCommandsReportExitCodeMinusOne(t *testing.T) {
	runner := NewRunner(t.TempDir(), nil)
	sleepCmd := `Start-Sleep -Seconds 30`
	if runtime.GOOS != "windows" {
		sleepCmd = `sleep 30`
	}

	reqTimeout := runner.Run(context.Background(), Request{CallID: "c-to", Command: sleepCmd, Timeout: 1500 * time.Millisecond})
	if !reqTimeout.TimedOut || reqTimeout.ExitCode != -1 || !strings.HasPrefix(reqTimeout.FormattedText, "exit_code: -1 ") {
		t.Fatalf("request timeout: want TimedOut and exit code -1, got %+v", reqTimeout)
	}

	dlCtx, dlCancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer dlCancel()
	parentDeadline := runner.Run(dlCtx, Request{CallID: "c-dl", Command: sleepCmd})
	if !parentDeadline.TimedOut || parentDeadline.ExitCode != -1 {
		t.Fatalf("parent deadline: want TimedOut and exit code -1, got %+v", parentDeadline)
	}

	cCtx, cCancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(1500*time.Millisecond, cCancel)
	defer timer.Stop()
	canceled := runner.Run(cCtx, Request{CallID: "c-cancel", Command: sleepCmd})
	if !canceled.Canceled || canceled.ExitCode != -1 {
		t.Fatalf("cancel: want Canceled and exit code -1, got %+v", canceled)
	}
}

func TestBuildNonInteractiveEnvForcesNonInteractiveTools(t *testing.T) {
	base := []string{"EDITOR=vim", "VISUAL=code --wait", "GIT_EDITOR=nano", "GCM_INTERACTIVE=always", "SSH_ASKPASS=/usr/bin/ksshaskpass", "GIT_ASKPASS=/h/askpass", "HOME=/h", "PATH=/bin"}
	if runtime.GOOS == "windows" {
		base = append(base, "Git_Sequence_Editor=notepad")
	}
	env := buildNonInteractiveEnv(base)
	got := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		key := k
		if runtime.GOOS == "windows" {
			key = strings.ToUpper(k)
		}
		if _, dup := got[key]; dup {
			t.Fatalf("duplicate env key %q in %v", k, env)
		}
		got[key] = v
	}
	want := map[string]string{
		"GIT_TERMINAL_PROMPT": "0",
		"PAGER":               "cat",
		"GIT_PAGER":           "cat",
		"NO_COLOR":            "1",
		"TERM":                "dumb",
		"GIT_EDITOR":          "false",
		"GIT_SEQUENCE_EDITOR": "false",
		"EDITOR":              "false",
		"VISUAL":              "false",
		"GCM_INTERACTIVE":     "never",
		"SSH_ASKPASS_REQUIRE": "never",
		"SSH_ASKPASS":         "",
		"GIT_ASKPASS":         "/h/askpass",
		"HOME":                "/h",
		"PATH":                "/bin",
	}
	for k, v := range want {
		if g, ok := got[k]; !ok || g != v {
			t.Errorf("%s = %q (set: %v), want %q", k, g, ok, v)
		}
	}
	if _, ok := got["CI"]; ok {
		t.Error("CI must not be forced")
	}
}

// With GIT_EDITOR / GIT_SEQUENCE_EDITOR forced to `false`, git commands that
// would open an editor fail immediately instead of hanging until the timeout.
func TestGitEditorCommandsFailFast(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	repo := t.TempDir()
	hooks := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command(gitPath, append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_EDITOR=true", "GIT_TERMINAL_PROMPT=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	git("config", "user.name", "ace-test")
	git("config", "user.email", "ace-test@invalid")
	git("config", "commit.gpgsign", "false")
	git("config", "core.hooksPath", hooks)
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "a.txt")
	git("commit", "-q", "-m", "first")
	git("commit", "-q", "--allow-empty", "-m", "second")

	// A user environment whose editors would block for 30 s: the forced
	// overrides must win, or the commands below exceed the 20 s bound.
	for _, k := range []string{"GIT_EDITOR", "GIT_SEQUENCE_EDITOR", "EDITOR", "VISUAL"} {
		t.Setenv(k, "sleep 30 #") // "#" makes git ignore the appended file argument
	}

	runner := NewRunner(repo, nil)
	for _, command := range []string{"git commit --allow-empty", "git rebase -i HEAD~1"} {
		t0 := time.Now()
		res := runner.Run(context.Background(), Request{CallID: "c-git", Command: command, Timeout: 60 * time.Second})
		elapsed := time.Since(t0)
		if res.ExitCode == 0 || res.TimedOut || elapsed > 20*time.Second {
			t.Fatalf("%q should fail fast without an editor, got exit=%d timedOut=%v after %v:\n%s",
				command, res.ExitCode, res.TimedOut, elapsed, res.FormattedText)
		}
		if !strings.Contains(strings.ToLower(res.FormattedText), "editor") {
			t.Fatalf("%q failed for an unexpected reason:\n%s", command, res.FormattedText)
		}
	}
}

func TestBuildOverflowSpillMarksGap(t *testing.T) {
	head := []byte("first line\n" + strings.Repeat("h", 100) + "é")
	head = head[:len(head)-1] // cut the 2-byte rune in half
	tail := append([]byte{0xA9}, []byte("tail-of-output\nlast line\n")...)
	total := 10_000

	payload, sp := buildOverflowSpill(head, tail, total, false)
	if sp.head != len(head)-1 || sp.tail != len(tail)-1 || sp.head+sp.tail+sp.omitted != total {
		t.Fatalf("bad accounting: %+v (head=%d tail=%d total=%d)", sp, len(head), len(tail), total)
	}
	s := string(payload)
	if !strings.HasPrefix(s, "first line\n") || !strings.HasSuffix(s, "tail-of-output\nlast line\n") {
		t.Fatalf("payload must keep head and tail: %q", s)
	}
	marker := spillGapMarker(sp.head, sp.omitted, sp.tail, total)
	if !strings.Contains(s, marker) || !strings.Contains(marker, "OUTPUT GAP") {
		t.Fatalf("payload lacks gap marker: %q", s)
	}
	if strings.Index(s, "OUTPUT GAP") < sp.head || len(payload) != sp.head+1+len(marker)+sp.tail {
		t.Fatalf("unexpected payload layout (len %d): %q", len(payload), s)
	}

	// Head + tail covering everything means nothing was lost: no marker.
	full, sp2 := buildOverflowSpill([]byte("abc"), []byte("def"), 6, false)
	if string(full) != "abcdef" || sp2 != (spillPartial{}) {
		t.Fatalf("complete overflow spill must be verbatim, got %q %+v", full, sp2)
	}
}

func TestFormatShellResultPartialSpillBannerIsHonest(t *testing.T) {
	display := bytes.Repeat([]byte("0123456789\n"), 6000)
	res := Result{
		OverflowCapped:    true,
		TotalBytes:        70_000_000,
		TotalLines:        1_000_000,
		SpillPath:         "/x/outputs/c.log",
		SpillHeadBytes:    63_999_999,
		SpillTailBytes:    36_000,
		SpillOmittedBytes: 70_000_000 - 63_999_999 - 36_000,
	}
	txt, trunc := formatShellResult("c-over", res, display, nil)
	if !trunc {
		t.Fatal("expected truncation")
	}
	if strings.Contains(txt, "full output saved") {
		t.Fatalf("must not claim the full output was saved:\n%s", txt[:2000])
	}
	for _, want := range []string{"PARTIAL", "first 63999999 bytes", "last 36000 bytes", "5964001 bytes between them were never captured", `session_history(view="spill", call_id="c-over")`} {
		if !strings.Contains(txt, want) {
			t.Fatalf("banner missing %q", want)
		}
	}

	res.IsBinary = true
	bin, _ := formatShellResult("c-over", res, nil, nil)
	if !strings.Contains(bin, "PARTIAL") || strings.Contains(bin, "full output saved") {
		t.Fatalf("binary banner must disclose the partial spill: %s", bin)
	}

	// A complete spill still says so.
	res = Result{TotalBytes: len(display), TotalLines: 6000, SpillPath: "/x/outputs/c.log"}
	txt, _ = formatShellResult("c-ok", res, display, nil)
	if !strings.Contains(txt, "full output saved permanently") || strings.Contains(txt, "PARTIAL") {
		t.Fatalf("complete spill banner wrong:\n%s", txt)
	}
}

func TestRunnerOverflowSpillsHeadGapAndTail(t *testing.T) {
	if testing.Short() {
		t.Skip("generates ~69 MB of output")
	}
	var spilled []byte
	runner := NewRunner(t.TempDir(), func(callID string, raw []byte) (string, error) {
		spilled = raw
		return "/spill/" + callID + ".log", nil
	})
	const blocks = 66 // 66 MiB of 1 KiB lines
	cmd := "[Console]::Out.Write(\"ACE_FIRST_LINE`n\"); $line = ('x' * 1023) + \"`n\"; $blk = $line * 1024; " +
		"for ($i = 0; $i -lt 66; $i++) { [Console]::Out.Write($blk) }; [Console]::Out.Write(\"ACE_FINAL_LINE`n\")"
	if runtime.GOOS != "windows" {
		cmd = "echo ACE_FIRST_LINE; yes \"$(printf 'x%.0s' $(seq 1 1023))\" | head -n $((66*1024)); echo ACE_FINAL_LINE"
	}
	res := runner.Run(context.Background(), Request{CallID: "c-huge", Command: cmd, Timeout: 120 * time.Second})
	wantTotal := len("ACE_FIRST_LINE\n") + blocks*1024*1024 + len("ACE_FINAL_LINE\n")
	if res.ExitCode != 0 || !res.OverflowCapped || res.SpillPath == "" || res.TotalBytes != wantTotal {
		t.Fatalf("unexpected result (total %d, want %d): exit=%d overflow=%v spill=%q", res.TotalBytes, wantTotal, res.ExitCode, res.OverflowCapped, res.SpillPath)
	}
	if res.SpillHeadBytes != MaxRawCaptureBytes || res.SpillTailBytes <= 0 || res.SpillTailBytes > overflowTailKeep ||
		res.SpillHeadBytes+res.SpillTailBytes+res.SpillOmittedBytes != res.TotalBytes {
		t.Fatalf("bad spill accounting: head=%d tail=%d omitted=%d total=%d", res.SpillHeadBytes, res.SpillTailBytes, res.SpillOmittedBytes, res.TotalBytes)
	}
	if !bytes.HasPrefix(spilled, []byte("ACE_FIRST_LINE\n")) || !bytes.HasSuffix(spilled, []byte("ACE_FINAL_LINE\n")) ||
		!bytes.Contains(spilled, []byte("ace: OUTPUT GAP")) {
		t.Fatalf("spill must hold head, gap marker, and tail (len %d)", len(spilled))
	}
	if len(spilled) > MaxRawCaptureBytes+overflowTailKeep+1024 {
		t.Fatalf("spill payload unexpectedly large: %d", len(spilled))
	}
	if !strings.Contains(res.FormattedText, "PARTIAL") || strings.Contains(res.FormattedText, "full output saved") ||
		!strings.Contains(res.FormattedText, "ACE_FINAL_LINE") {
		t.Fatalf("formatted output must disclose the partial spill and keep the final line:\n%s", res.FormattedText[:min(len(res.FormattedText), 400)])
	}
}

func TestSpillGuidanceUsesSeqWhenAvailable(t *testing.T) {
	big := bytes.Repeat([]byte("0123456789\n"), 6000)
	res := Result{TotalBytes: len(big), TotalLines: 6000, SpillPath: "/x/outputs/call_0.log"}

	bySeq, _ := formatShellResultRef(spillRef{callID: "call_0", seq: 42}, res, big, nil, nil)
	if !strings.Contains(bySeq, `session_history(view="spill", seq=42)`) || strings.Contains(bySeq, "call_id=") {
		t.Fatalf("seq form expected when CallSeq > 0:\n%s", bySeq[:2000])
	}
	byID, _ := formatShellResultRef(spillRef{callID: "call_0"}, res, big, nil, nil)
	if !strings.Contains(byID, `session_history(view="spill", call_id="call_0")`) || strings.Contains(byID, "seq=") {
		t.Fatalf("call_id form expected when CallSeq == 0:\n%s", byID[:2000])
	}
	res.IsBinary = true
	binSeq, _ := formatShellResultRef(spillRef{callID: "call_0", seq: 42}, res, nil, nil, nil)
	if !strings.Contains(binSeq, `seq=42`) {
		t.Fatalf("binary banner should use seq form: %s", binSeq)
	}

	runner := NewRunner(t.TempDir(), func(callID string, raw []byte) (string, error) {
		return "/spill/" + callID + ".log", nil
	})
	bigCmd := `1..3000 | ForEach-Object { "row-$_-01234567890123456789" }`
	if runtime.GOOS != "windows" {
		bigCmd = `i=1; while [ $i -le 3000 ]; do echo "row-$i-01234567890123456789"; i=$((i+1)); done`
	}
	runRes := runner.Run(context.Background(), Request{CallID: "call_0", CallSeq: 7, Command: bigCmd})
	if !runRes.Truncated || !strings.Contains(runRes.FormattedText, `session_history(view="spill", seq=7)`) || strings.Contains(runRes.FormattedText, "call_id=") {
		t.Fatalf("Run must point at the spill by seq when CallSeq is set: %+v", runRes)
	}
}

func TestBuildLaunchLargeUnixScriptUsesScratchFile(t *testing.T) {
	r := &Runner{env: EnvInfo{OS: "linux", ShellName: "bash", ShellPath: "/bin/bash"}}
	small := "echo hi"
	big := "echo hi\n" + strings.Repeat("#", maxInlineScriptBytes)

	l, cleanup := r.buildLaunch(small)
	cleanup()
	if strings.Join(l.Args, " ") != "--noprofile --norc -c echo hi" || l.Stdin != nil {
		t.Fatalf("small script must use -c with stdin=/dev/null: %+v", l.Args)
	}

	// No scratch dir: legacy stdin mode, and nothing written anywhere.
	l, cleanup = r.buildLaunch(big)
	cleanup()
	if l.Args[len(l.Args)-1] != "-s" || string(l.Stdin) != big+"\n" {
		t.Fatalf("without scratch dir expected -s with script on stdin, got %v", l.Args)
	}

	scratch := filepath.Join(t.TempDir(), "scratch")
	r.SetScratchDir(scratch)
	l, cleanup = r.buildLaunch(big)
	path := l.Args[len(l.Args)-1]
	if l.Stdin != nil || len(l.Args) != 3 || l.Args[0] != "--noprofile" || l.Args[1] != "--norc" || filepath.Dir(path) != scratch {
		cleanup()
		t.Fatalf("expected `bash --noprofile --norc <scratch file>` with stdin=/dev/null, got %v (stdin %d bytes)", l.Args, len(l.Stdin))
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != big+"\n" {
		cleanup()
		t.Fatalf("scratch script content mismatch (err %v)", err)
	}
	if runtime.GOOS != "windows" {
		if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
			cleanup()
			t.Fatalf("scratch script must be 0600: %v %v", st.Mode(), err)
		}
	}
	cleanup()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("scratch script not removed after cleanup: %v", err)
	}
}

func TestLegacyPowerShellFallbackWarningExplainsDifferences(t *testing.T) {
	w := legacyPowerShellFallbackWarning(`C:\x\pwsh.exe (probe did not finish within 8s)`)
	for _, want := range []string{"Windows PowerShell 5.1", "powershell.exe", "&&", "UTF-16LE", "quot", `C:\x\pwsh.exe`} {
		if !strings.Contains(w, want) {
			t.Fatalf("fallback warning missing %q: %s", want, w)
		}
	}
	wm := legacyPowerShellMissingWarning()
	for _, want := range []string{"not found on PATH", "Windows PowerShell 5.1", "powershell.exe", "&&", "UTF-16LE", "quot"} {
		if !strings.Contains(wm, want) {
			t.Fatalf("missing-pwsh warning missing %q: %s", want, wm)
		}
	}
}

func TestBuildOverflowDisplayHandlesSmallPostCapTailAndSplitUTF8(t *testing.T) {
	// Build a synthetic captured buffer large enough to hold head + middle + tail.
	prefix := "HEAD_BEGIN\n" + strings.Repeat("H", HeadBytes) + "\nEARLY_MIDDLE_MARKER\n"
	mid := strings.Repeat("M", 60_000)
	nearEnd := "\nNEAR_64MB_BOUNDARY\n" + strings.Repeat("T", TailBytes)
	// End capturedBytes with the first byte of a 4-byte UTF-8 rune (😀 = F0 9F 98 80).
	captured := append([]byte(prefix+mid+nearEnd), 0xF0)

	for _, extraTail := range [][]byte{
		// 3 continuation bytes + short ASCII (len 10): previously falsely flagged binary AND spliced head into tail.
		append([]byte{0x9F, 0x98, 0x80}, []byte("END_10\n")...),
		// 28,000 bytes (previously in the 27,905..31,999 splice corruption window).
		append([]byte{0x9F, 0x98, 0x80}, bytes.Repeat([]byte("Z"), 27_990)...),
	} {
		disp, tailBin := buildOverflowDisplay(captured, extraTail, true)
		if tailBin {
			t.Fatalf("split valid UTF-8 across 64 MB cap falsely flagged binary (tail len=%d)", len(extraTail))
		}
		res := Result{
			OverflowCapped: true,
			TotalBytes:     len(captured) + len(extraTail),
			TotalLines:     100,
			SpillPath:      "/spill/c.log",
		}
		txt, trunc := formatShellResult("c-edge", res, disp, nil)
		if !trunc {
			t.Fatalf("expected truncation for overflow display (tail len=%d)", len(extraTail))
		}
		if !strings.HasPrefix(txt, "exit_code: 0 | duration_ms: 0 | raw_capture_capped_at_64MB: true\nHEAD_BEGIN\n") {
			t.Fatalf("missing head prefix:\n%s", txt[:min(len(txt), 300)])
		}
		if strings.Contains(txt, "EARLY_MIDDLE_MARKER") {
			t.Fatalf("early prefix bytes leaked into formatted output (tail len=%d)", len(extraTail))
		}
		bannerIdx := strings.Index(txt, "--- [OUTPUT TRUNCATED:")
		if bannerIdx < 0 {
			t.Fatalf("missing truncation banner")
		}
		afterBanner := txt[bannerIdx:]
		if len(extraTail) < 100 && !strings.Contains(afterBanner, "END_10\n") {
			t.Fatalf("tail after banner missing final post-cap bytes:\n%s", afterBanner)
		}
		if len(extraTail) < 100 && !strings.Contains(afterBanner, "😀END_10\n") {
			t.Fatalf("expected split 4-byte UTF-8 rune across cap boundary to survive intact in tail")
		}
	}

	// A NUL byte in tailAfterCap must still flag binary.
	_, tailBin := buildOverflowDisplay(captured, []byte{0x9F, 0x98, 0x80, 0x00, 'a'}, true)
	if !tailBin {
		t.Fatal("NUL byte in overflow tail must still be flagged as binary")
	}
}

// Only the stdio handles may be inherited by the shell. On Windows os.Pipe
// returns inheritable handles, so without PROC_THREAD_ATTRIBUTE_HANDLE_LIST an
// unrelated pipe writer would leak into the shell and keep the pipe open.
func TestShellInheritsOnlyStdioHandles(t *testing.T) {
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	defer pw.Close()

	runner := NewRunner(t.TempDir(), nil)
	cmd := "Write-Output started; Start-Sleep -Seconds 4"
	if runtime.GOOS != "windows" {
		cmd = "echo started; sleep 4"
	}
	started := make(chan struct{})
	var once sync.Once
	resCh := make(chan Result, 1)
	go func() {
		resCh <- runner.Run(context.Background(), Request{CallID: "c-inherit", Command: cmd, Timeout: 30 * time.Second,
			OnOutput: func(chunk string) {
				if strings.Contains(chunk, "started") {
					once.Do(func() { close(started) })
				}
			}})
	}()
	select {
	case <-started:
	case <-time.After(15 * time.Second):
		t.Fatal("shell did not start")
	}
	_ = pw.Close()
	eof := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, pr)
		close(eof)
	}()
	select {
	case <-eof:
	case <-time.After(1500 * time.Millisecond):
		t.Errorf("an unrelated inheritable pipe handle leaked into the shell (no EOF while it was running)")
	}
	if res := <-resCh; res.ExitCode != 0 {
		t.Fatalf("command failed: %+v", res)
	}
}

func TestFormatShellResultReportsWaitErrors(t *testing.T) {
	txt, _ := formatShellResultRef(spillRef{callID: "c1"}, Result{ExitCode: 0}, []byte("ok\n"), nil, exec.ErrWaitDelay)
	if !strings.Contains(txt, "exit_code: 0") || !strings.Contains(txt, "io_wait_exceeded: true") {
		t.Fatalf("expected exit_code 0 and io_wait_exceeded note, got:\n%s", txt)
	}
	txt2, _ := formatShellResultRef(spillRef{callID: "c2"}, Result{ExitCode: -1}, nil, nil, errors.New("wait handle failed"))
	if !strings.Contains(txt2, "exit_code: -1") || !strings.Contains(txt2, "wait_error: wait handle failed") {
		t.Fatalf("expected wait_error note, got:\n%s", txt2)
	}
	// Timed-out or canceled commands should not add redundant wait_error noise.
	txt3, _ := formatShellResultRef(spillRef{callID: "c3"}, Result{ExitCode: -1, TimedOut: true}, nil, nil, exec.ErrWaitDelay)
	if strings.Contains(txt3, "io_wait_exceeded") || strings.Contains(txt3, "wait_error") {
		t.Fatalf("timed-out result should not append wait error tags, got:\n%s", txt3)
	}
}
