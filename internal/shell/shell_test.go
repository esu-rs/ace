package shell

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestTruncateHeadTailUTF8AndNewlines(t *testing.T) {
	var b bytes.Buffer
	for i := 1; i <= 2000; i++ {
		fmt.Fprintf(&b, "line-%04d: café — payload text here\n", i)
	}
	raw := b.Bytes()
	head, tail, omitted, truncated := TruncateHeadTail(raw, HeadBytes, TailBytes)
	if !truncated {
		t.Fatal("expected truncation")
	}
	if len(head) > HeadBytes || len(tail) > TailBytes {
		t.Fatalf("exceeded budgets: head=%d tail=%d", len(head), len(tail))
	}
	if omitted <= 0 || len(head)+len(tail)+omitted != len(raw) {
		t.Fatalf("byte accounting mismatch: head=%d tail=%d omitted=%d raw=%d", len(head), len(tail), omitted, len(raw))
	}
	if !strings.HasPrefix(head, "line-0001:") || !strings.HasSuffix(tail, "line-2000: café — payload text here\n") {
		t.Fatalf("head/tail boundary broken")
	}

	// Sparse newlines / huge single-line JSON must not collapse 16k/32k budgets to a few bytes.
	sparse := []byte("OK\n" + strings.Repeat("x", 60_000) + "\ndone\n")
	sh, st, som, strunc := TruncateHeadTail(sparse, HeadBytes, TailBytes)
	if !strunc || len(sh) < 15_000 || len(st) < 31_000 || len(sh)+len(st)+som != len(sparse) {
		t.Fatalf("sparse newline budget collapsed: head=%d tail=%d omitted=%d total=%d", len(sh), len(st), som, len(sparse))
	}

	// Negative budget safety (must never panic).
	_, _, _, _ = TruncateHeadTail([]byte("hello world"), 20, -15)
}

func TestLooksBinary(t *testing.T) {
	if looksBinary([]byte("hello world\n日本語\n")) {
		t.Fatal("valid UTF-8 flagged as binary")
	}
	if !looksBinary([]byte{'a', 'b', 0x00, 'c'}) {
		t.Fatal("NUL byte not flagged as binary")
	}
	// NUL byte after 8192 bytes of ASCII text must still be caught.
	lateNull := append(bytes.Repeat([]byte("a"), 9000), 0x00, 'z')
	if !looksBinary(lateNull) {
		t.Fatal("NUL byte after 8192 bytes not flagged as binary")
	}
	// Multi-byte UTF-8 rune straddling byte 8192 must not falsely trip binary check.
	cjk := bytes.Repeat([]byte("あ"), 4000) // 12,000 bytes of valid 3-byte UTF-8
	if looksBinary(cjk) {
		t.Fatal("valid multi-byte UTF-8 straddling 8192 falsely flagged as binary")
	}
}

func TestRunnerExecutesStreamingSpillsAndKillsTimeout(t *testing.T) {
	dir := t.TempDir()
	spillDir := t.TempDir()
	var spilledBytes []byte
	runner := NewRunner(dir, func(callID string, raw []byte) (string, error) {
		spilledBytes = append([]byte(nil), raw...)
		p := filepath.Join(spillDir, callID+".log")
		return p, os.WriteFile(p, raw, 0o600)
	})

	var streamed strings.Builder
	echoCmd := `Write-Output "hello-ace"`
	if runtime.GOOS != "windows" {
		echoCmd = `echo "hello-ace"`
	}
	res := runner.Run(context.Background(), Request{
		CallID:  "c-echo",
		Command: echoCmd,
		OnOutput: func(chunk string) {
			streamed.WriteString(chunk)
		},
	})
	if res.ExitCode != 0 || !strings.Contains(res.FormattedText, "hello-ace") || !strings.Contains(streamed.String(), "hello-ace") {
		t.Fatalf("unexpected echo result: %+v streamed=%q", res, streamed.String())
	}

	// Verify truncation + spill on output > 48k bytes.
	bigCmd := `1..3000 | ForEach-Object { "row-$_-01234567890123456789" }`
	if runtime.GOOS != "windows" {
		bigCmd = `i=1; while [ $i -le 3000 ]; do echo "row-$i-01234567890123456789"; i=$((i+1)); done`
	}
	bigRes := runner.Run(context.Background(), Request{
		CallID:  "c-big",
		Command: bigCmd,
	})
	if bigRes.ExitCode != 0 || !bigRes.Truncated || bigRes.SpillPath == "" {
		t.Fatalf("expected truncated spill result, got: %+v", bigRes)
	}
	if len(spilledBytes) <= MaxOutputBytes {
		t.Fatalf("expected spilled bytes > %d, got %d", MaxOutputBytes, len(spilledBytes))
	}
	if !strings.Contains(bigRes.FormattedText, `session_history(view="spill", call_id="c-big")`) {
		t.Fatalf("missing spill guidance in formatted output: %s", bigRes.FormattedText)
	}

	// Verify timeout kills running command promptly.
	sleepCmd := `Start-Sleep -Seconds 30`
	if runtime.GOOS != "windows" {
		sleepCmd = `sleep 30`
	}
	t0 := time.Now()
	tRes := runner.Run(context.Background(), Request{
		CallID:  "c-timeout",
		Command: sleepCmd,
		Timeout: 1200 * time.Millisecond,
	})
	elapsed := time.Since(t0)
	if !tRes.TimedOut || elapsed > 8*time.Second {
		t.Fatalf("expected clean timeout within 8s, got timedOut=%v elapsed=%v", tRes.TimedOut, elapsed)
	}
}

func TestFormatShellResultSurfacesSpillFailureHonesty(t *testing.T) {
	big := bytes.Repeat([]byte("0123456789\n"), 6000)
	txt, trunc := formatShellResult("c-fail", Result{TotalBytes: len(big), TotalLines: 6000}, big, errors.New("disk full"))
	if !trunc {
		t.Fatal("expected truncation")
	}
	if strings.Contains(txt, "saved permanently") {
		t.Fatalf("must not claim saved permanently when spill failed:\n%s", txt)
	}
	if !strings.Contains(txt, "disk full") {
		t.Fatalf("expected spill failure warning:\n%s", txt)
	}
}

func TestRunnerPreCanceledContextGrandchildNoHangAndNoCLIXML(t *testing.T) {
	dir := t.TempDir()
	runner := NewRunner(dir, nil)

	// 1. Pre-canceled context must never spawn the command.
	marker := filepath.Join(dir, "should_not_exist.txt")
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	createCmd := fmt.Sprintf(`Set-Content -Path %q -Value "ran"`, marker)
	if runtime.GOOS != "windows" {
		createCmd = fmt.Sprintf(`echo ran > %q`, marker)
	}
	cRes := runner.Run(cancelCtx, Request{CallID: "c-pre", Command: createCmd})
	if !cRes.Canceled || cRes.TimedOut || cRes.ExitCode != -1 {
		t.Fatalf("expected pre-canceled result, got %+v", cRes)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("pre-canceled command still executed and created marker file")
	}

	// 2. Parent context deadline expiration must report TimedOut (not Canceled).
	dlCtx, dlCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer dlCancel()
	sleepCmd := `Start-Sleep -Seconds 10`
	if runtime.GOOS != "windows" {
		sleepCmd = `sleep 10`
	}
	dlRes := runner.Run(dlCtx, Request{CallID: "c-dl", Command: sleepCmd})
	if !dlRes.TimedOut || dlRes.Canceled {
		t.Fatalf("expected parent deadline to set TimedOut=true Canceled=false, got %+v", dlRes)
	}

	// 3. Command spawning background grandchild inheriting stdout/stderr must not hang on normal exit,
	// and stderr output must never emit PowerShell `#< CLIXML`.
	var bgCmd string
	if runtime.GOOS == "windows" {
		bgCmd = `Start-Process -NoNewWindow -FilePath "powershell.exe" -ArgumentList "-NoProfile","-NonInteractive","-Command","Start-Sleep -Seconds 30" | Out-Null; Write-Output "parent-done"; Write-Error "clean-stderr"; exit 0`
	} else {
		bgCmd = `sleep 30 & cat >/dev/null; echo "parent-done"; echo "clean-stderr" >&2; exit 0`
	}
	t0 := time.Now()
	bgRes := runner.Run(context.Background(), Request{
		CallID:  "c-bg",
		Command: bgCmd,
		Timeout: 20 * time.Second,
	})
	if elapsed := time.Since(t0); elapsed > 8*time.Second {
		t.Fatalf("background grandchild held pipe open and hung parent exit (%v): %+v", elapsed, bgRes)
	}
	if bgRes.ExitCode != 0 || bgRes.TimedOut || !strings.Contains(bgRes.FormattedText, "parent-done") {
		t.Fatalf("unexpected background-child test result: %+v", bgRes)
	}
	if strings.Contains(bgRes.FormattedText, "CLIXML") {
		t.Fatalf("PowerShell leaked raw CLIXML on stderr:\n%s", bgRes.FormattedText)
	}

	// 4. Verify exit-code propagation for explicit exit codes, native command failures, and recovered failures.
	explicitRes := runner.Run(context.Background(), Request{CallID: "c-exit7", Command: "exit 7"})
	if explicitRes.ExitCode != 7 {
		t.Fatalf("expected explicit exit code 7, got %d (%s)", explicitRes.ExitCode, explicitRes.FormattedText)
	}
	var nativeFailLast, nativeFailRecovered string
	if runtime.GOOS == "windows" {
		nativeFailLast = `cmd.exe /c "exit 5"`
		nativeFailRecovered = `cmd.exe /c "exit 5"; Write-Output "recovered"`
	} else {
		nativeFailLast = `sh -c "exit 5"`
		nativeFailRecovered = `sh -c "exit 5" || true; echo "recovered"`
	}
	failLastRes := runner.Run(context.Background(), Request{CallID: "c-nat5", Command: nativeFailLast})
	if failLastRes.ExitCode != 5 {
		t.Fatalf("expected trailing native command exit code 5, got %d (%s)", failLastRes.ExitCode, failLastRes.FormattedText)
	}
	recRes := runner.Run(context.Background(), Request{CallID: "c-rec", Command: nativeFailRecovered})
	if recRes.ExitCode != 0 || !strings.Contains(recRes.FormattedText, "recovered") {
		t.Fatalf("expected recovered script to exit 0, got %d (%s)", recRes.ExitCode, recRes.FormattedText)
	}
}
