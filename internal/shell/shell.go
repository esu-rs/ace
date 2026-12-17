package shell

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// Hardcoded decimal ingestion cap: 48,000 bytes (16,000 head + 32,000 tail).
	MaxOutputBytes = 48_000
	HeadBytes      = 16_000
	TailBytes      = 32_000

	// Hard ceiling on raw buffered output in RAM per command to prevent OOM
	// while still preserving generous spilled logs.
	MaxRawCaptureBytes = 64 * 1000 * 1000 // 64 MB

	DefaultTimeout = 120 * time.Second
	MaxTimeout     = 600 * time.Second
)

// EnvInfo describes the detected native OS shell environment.
type EnvInfo struct {
	OS        string
	Arch      string
	ShellName string
	ShellPath string
	IsPS      bool
	Warning   string
}

// DetectNativeShell resolves the canonical native shell for the current OS:
//   - Windows: pwsh (PowerShell 7) preferred, falling back to powershell.exe
//   - Linux:   /bin/bash preferred, falling back to /bin/sh
//   - macOS:   /bin/zsh preferred, falling back to /bin/bash with a warning
func DetectNativeShell() EnvInfo {
	info := EnvInfo{
		OS:   runtime.GOOS,
		Arch: runtime.GOARCH,
	}

	switch runtime.GOOS {
	case "windows":
		info.IsPS = true
		if p, err := exec.LookPath("pwsh"); err == nil && canProbeExecutable(p) {
			info.ShellName = "pwsh"
			info.ShellPath = p
			return info
		}
		if p, err := exec.LookPath("powershell.exe"); err == nil {
			info.ShellName = "powershell"
			info.ShellPath = p
			return info
		}
		info.ShellName = "powershell"
		info.ShellPath = "powershell.exe"
		info.Warning = "Neither pwsh nor powershell.exe was found on PATH; commands may fail."
		return info

	case "darwin":
		if _, err := os.Stat("/bin/zsh"); err == nil {
			info.ShellName = "zsh"
			info.ShellPath = "/bin/zsh"
			return info
		}
		if p, err := exec.LookPath("zsh"); err == nil {
			info.ShellName = "zsh"
			info.ShellPath = p
			return info
		}
		if _, err := os.Stat("/bin/bash"); err == nil {
			info.ShellName = "bash"
			info.ShellPath = "/bin/bash"
			info.Warning = "macOS default /bin/zsh was not found; fell back to /bin/bash (stock macOS bash is legacy 3.2 without bash 4+ features)."
			return info
		}
		info.ShellName = "sh"
		info.ShellPath = "/bin/sh"
		info.Warning = "Neither /bin/zsh nor /bin/bash was found on macOS; fell back to /bin/sh."
		return info

	default:
		if _, err := os.Stat("/bin/bash"); err == nil {
			info.ShellName = "bash"
			info.ShellPath = "/bin/bash"
			return info
		}
		if p, err := exec.LookPath("bash"); err == nil {
			info.ShellName = "bash"
			info.ShellPath = p
			return info
		}
		info.ShellName = "sh"
		info.ShellPath = "/bin/sh"
		info.Warning = "bash was not found; fell back to /bin/sh."
		return info
	}
}

// canProbeExecutable checks whether a LookPath result is actually launchable
// (guards against inaccessible WindowsApps execution aliases in restricted environments).
func canProbeExecutable(path string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "-NoProfile", "-NonInteractive", "-Command", "exit 0")
	configureProbeIsolation(cmd)
	return cmd.Run() == nil
}

// SpillWriter persists full untruncated tool output permanently inside
// ~/.ace_harness/sessions/<id>/outputs/.
type SpillWriter func(callID string, raw []byte) (string, error)

// Request configures one shell command invocation.
type Request struct {
	CallID   string
	Command  string
	CWD      string
	Timeout  time.Duration
	OnOutput func(chunk string)
}

// Result captures the outcome and context-safe formatted output of one command.
type Result struct {
	ExitCode       int
	TimedOut       bool
	Canceled       bool
	Duration       time.Duration
	IsBinary       bool
	Truncated      bool
	OverflowCapped bool
	TotalBytes     int
	TotalLines     int
	SpillPath      string
	FormattedText  string
}

// Runner executes native OS shell commands with process-tree cleanup, live
// output streaming, binary detection, and hardcoded 48k-byte truncation.
type Runner struct {
	env         EnvInfo
	defaultCWD  string
	spillWriter SpillWriter
}

// NewRunner creates a Runner bound to defaultCWD and optional spill persistence.
func NewRunner(defaultCWD string, spill SpillWriter) *Runner {
	return &Runner{
		env:         DetectNativeShell(),
		defaultCWD:  defaultCWD,
		spillWriter: spill,
	}
}

// Env returns the detected native shell metadata.
func (r *Runner) Env() EnvInfo {
	return r.env
}

// Run executes req cleanly, terminating the entire process tree on timeout or
// context cancellation.
func (r *Runner) Run(ctx context.Context, req Request) Result {
	start := time.Now()

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	if timeout > MaxTimeout {
		timeout = MaxTimeout
	}

	cwd := strings.TrimSpace(req.CWD)
	if cwd == "" {
		cwd = r.defaultCWD
	}
	if !filepath.IsAbs(cwd) && r.defaultCWD != "" {
		cwd = filepath.Join(r.defaultCWD, cwd)
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := runCtx.Err(); err != nil {
		timedOut := errors.Is(err, context.DeadlineExceeded)
		canceled := !timedOut
		res := Result{
			ExitCode: -1,
			TimedOut: timedOut,
			Canceled: canceled,
			Duration: time.Since(start),
		}
		res.FormattedText, _ = formatShellResult(req.CallID, res, nil, nil)
		return res
	}

	cmd := r.buildCommand(req.Command)
	cmd.Dir = cwd
	cmd.Env = buildNonInteractiveEnv(os.Environ())
	cmd.WaitDelay = 1 * time.Second
	configureProcIsolation(cmd)

	pr, pw, pipeErr := os.Pipe()
	if pipeErr != nil {
		dur := time.Since(start)
		return Result{
			ExitCode:      -1,
			Duration:      dur,
			FormattedText: fmt.Sprintf("exit_code: -1\nerror: failed to create shell output pipe: %v", pipeErr),
		}
	}
	cmd.Stdout = pw
	cmd.Stderr = pw

	const overflowTailKeep = TailBytes + 4096
	var (
		rawBuf        bytes.Buffer
		overflowTail  []byte
		totalBytes    int
		totalNewlines int
		lastByte      byte
		hasAnyByte    bool
		overflow      bool
		bufMu         sync.Mutex
		readDone      = make(chan struct{})
	)

	go func() {
		defer close(readDone)
		tmp := make([]byte, 8192)
		for {
			n, err := pr.Read(tmp)
			if n > 0 {
				chunk := tmp[:n]
				bufMu.Lock()
				totalBytes += len(chunk)
				totalNewlines += bytes.Count(chunk, []byte{'\n'})
				lastByte = chunk[len(chunk)-1]
				hasAnyByte = true
				if rawBuf.Len() < MaxRawCaptureBytes {
					rem := MaxRawCaptureBytes - rawBuf.Len()
					if len(chunk) > rem {
						rawBuf.Write(chunk[:rem])
						overflow = true
						overflowTail = appendRollingTail(overflowTail, chunk[rem:], overflowTailKeep)
					} else {
						rawBuf.Write(chunk)
					}
				} else {
					overflow = true
					overflowTail = appendRollingTail(overflowTail, chunk, overflowTailKeep)
				}
				bufMu.Unlock()

				if req.OnOutput != nil {
					req.OnOutput(string(chunk))
				}
			}
			if err != nil {
				return
			}
		}
	}()

	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		<-readDone
		_ = pr.Close()
		dur := time.Since(start)
		return Result{
			ExitCode:      -1,
			Duration:      dur,
			FormattedText: fmt.Sprintf("exit_code: -1\nerror: failed to start shell (%s): %v", r.env.ShellPath, err),
		}
	}
	// Parent closes its write handle immediately so only the child tree holds pw.
	_ = pw.Close()

	guard, guardErr := attachProcessTreeGuard(cmd.Process)
	_ = guardErr // best-effort on restricted hosts; still kill process directly as fallback

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	var (
		waitErr  error
		timedOut bool
		canceled bool
	)

	select {
	case waitErr = <-waitCh:
		if err := runCtx.Err(); err != nil && waitErr != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				timedOut = true
			} else {
				canceled = true
			}
		}
	case <-runCtx.Done():
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			timedOut = true
		} else {
			canceled = true
		}
		killProcessTree(cmd.Process, guard)
		// Wait briefly for the process to exit after termination.
		select {
		case waitErr = <-waitCh:
		case <-time.After(3 * time.Second):
		}
	}

	// Closing the guard terminates any lingering background grandchildren in the
	// Windows Job Object or Unix PGID so their inherited pipe writers close promptly.
	if guard != nil {
		guard.Close()
	}
	select {
	case <-readDone:
	case <-time.After(500 * time.Millisecond):
		_ = pr.Close()
		select {
		case <-readDone:
		case <-time.After(200 * time.Millisecond):
		}
	}
	_ = pr.Close()

	dur := time.Since(start)
	exitCode := 0
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}
	if timedOut || canceled {
		if exitCode == 0 {
			exitCode = -1
		}
	}

	bufMu.Lock()
	capturedBytes := append([]byte(nil), rawBuf.Bytes()...)
	tailAfterCap := append([]byte(nil), overflowTail...)
	wasOverflow := overflow
	obsTotalBytes := totalBytes
	obsLines := 0
	if hasAnyByte {
		obsLines = totalNewlines + 1
		if lastByte == '\n' {
			obsLines--
		}
	}
	bufMu.Unlock()

	// Display slice used for head/tail formatting: if >64 MB overflowed, combine
	// the captured prefix with the true rolling tail so the final lines are preserved.
	displayBytes := capturedBytes
	if wasOverflow && len(tailAfterCap) > 0 && len(capturedBytes) >= HeadBytes+4096 {
		displayBytes = make([]byte, 0, HeadBytes+4096+len(tailAfterCap))
		displayBytes = append(displayBytes, capturedBytes[:HeadBytes+4096]...)
		displayBytes = append(displayBytes, tailAfterCap...)
	}

	res := Result{
		ExitCode:       exitCode,
		TimedOut:       timedOut,
		Canceled:       canceled,
		Duration:       dur,
		OverflowCapped: wasOverflow,
		TotalBytes:     obsTotalBytes,
		TotalLines:     obsLines,
	}

	res.IsBinary = looksBinary(capturedBytes) || (len(tailAfterCap) > 0 && looksBinary(tailAfterCap))
	needsSpill := res.IsBinary || obsTotalBytes > MaxOutputBytes || wasOverflow
	var spillErr error
	if needsSpill && r.spillWriter != nil {
		if sp, err := r.spillWriter(req.CallID, capturedBytes); err == nil {
			res.SpillPath = sp
		} else {
			spillErr = err
		}
	}

	res.FormattedText, res.Truncated = formatShellResult(req.CallID, res, displayBytes, spillErr)
	return res
}

func appendRollingTail(cur, chunk []byte, limit int) []byte {
	if limit <= 0 || len(chunk) == 0 {
		return cur
	}
	if len(chunk) >= limit {
		return append(cur[:0], chunk[len(chunk)-limit:]...)
	}
	if len(cur)+len(chunk) <= limit {
		return append(cur, chunk...)
	}
	drop := len(cur) + len(chunk) - limit
	copy(cur, cur[drop:])
	cur = cur[:len(cur)-drop]
	return append(cur, chunk...)
}

func (r *Runner) buildCommand(script string) *exec.Cmd {
	if r.env.IsPS {
		// Base64 UTF-8 scriptblock via -Command avoids both Windows quoting/newline
		// mangling AND -EncodedCommand's hardcoded `#< CLIXML` stderr/progress XML,
		// while keeping stdin closed (nil) for normal-sized scripts.
		b64 := base64.StdEncoding.EncodeToString([]byte(script))
		if len(b64) <= 24_000 {
			boot := "$ProgressPreference='SilentlyContinue'; " +
				"[Console]::OutputEncoding=[System.Text.Encoding]::UTF8; " +
				"$global:LASTEXITCODE=0; " +
				"$__s=[System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('" + b64 + "')); " +
				"$__t=\"`r`nif (-not `$?) { if (`$LASTEXITCODE) { exit `$LASTEXITCODE } exit 1 }\"; " +
				"$__sb=try { [scriptblock]::Create($__s + $__t) } catch { [scriptblock]::Create($__s) }; " +
				"& $__sb; " +
				"if (-not $?) { if ($LASTEXITCODE) { exit $LASTEXITCODE } exit 1 }"
			cmd := exec.Command(r.env.ShellPath, "-NoProfile", "-NonInteractive", "-Command", boot)
			cmd.Stdin = nil
			return cmd
		}
		// Very large scripts stream base64 over stdin and drain it to EOF before
		// invoking the scriptblock so subcommands inside the script still see EOF.
		boot := "$ProgressPreference='SilentlyContinue'; " +
			"[Console]::OutputEncoding=[System.Text.Encoding]::UTF8; " +
			"$__b64=[Console]::In.ReadToEnd(); " +
			"$global:LASTEXITCODE=0; " +
			"$__s=[System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String($__b64)); " +
			"$__t=\"`r`nif (-not `$?) { if (`$LASTEXITCODE) { exit `$LASTEXITCODE } exit 1 }\"; " +
			"$__sb=try { [scriptblock]::Create($__s + $__t) } catch { [scriptblock]::Create($__s) }; " +
			"& $__sb; " +
			"if (-not $?) { if ($LASTEXITCODE) { exit $LASTEXITCODE } exit 1 }"
		cmd := exec.Command(r.env.ShellPath, "-NoProfile", "-NonInteractive", "-Command", boot)
		cmd.Stdin = strings.NewReader(b64)
		return cmd
	}

	// On Unix, prefer -c with stdin=/dev/null so stdin-reading commands inside a
	// multi-line script cannot swallow subsequent script lines; fall back to -s
	// only if script exceeds Linux MAX_ARG_STRLEN headroom (100,000 bytes).
	if len(script) <= 100_000 {
		var args []string
		switch r.env.ShellName {
		case "bash":
			args = []string{"--noprofile", "--norc", "-c", script}
		case "zsh":
			args = []string{"--no-rcs", "-c", script}
		default:
			args = []string{"-c", script}
		}
		cmd := exec.Command(r.env.ShellPath, args...)
		cmd.Stdin = nil
		return cmd
	}

	var args []string
	switch r.env.ShellName {
	case "bash":
		args = []string{"--noprofile", "--norc", "-s"}
	case "zsh":
		args = []string{"--no-rcs", "-s"}
	default:
		args = []string{"-s"}
	}
	cmd := exec.Command(r.env.ShellPath, args...)
	cmd.Stdin = strings.NewReader(script + "\n")
	return cmd
}

func buildNonInteractiveEnv(base []string) []string {
	overrides := map[string]string{
		"GIT_TERMINAL_PROMPT": "0",
		"PAGER":               "cat",
		"GIT_PAGER":           "cat",
		"NO_COLOR":            "1",
		"TERM":                "dumb",
	}
	out := make([]string, 0, len(base)+len(overrides))
	seen := make(map[string]bool, len(overrides))
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		lookup := k
		if runtime.GOOS == "windows" {
			lookup = strings.ToUpper(k)
		}
		if v, exists := overrides[lookup]; exists {
			out = append(out, k+"="+v)
			seen[lookup] = true
		} else {
			out = append(out, kv)
		}
	}
	for k, v := range overrides {
		if !seen[k] {
			out = append(out, k+"="+v)
		}
	}
	return out
}

func looksBinary(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	if bytes.IndexByte(b, 0) >= 0 {
		return true
	}
	headSample := b
	if len(headSample) > 8192 {
		headSample = trimIncompleteTrailingRune(headSample[:8192])
	}
	if exceedsInvalidUTF8Ratio(headSample) {
		return true
	}
	if len(b) > 8192 {
		tailSample := trimLeadingContinuationBytes(b[len(b)-8192:])
		if exceedsInvalidUTF8Ratio(tailSample) {
			return true
		}
	}
	return false
}

func trimIncompleteTrailingRune(b []byte) []byte {
	// Walk back at most 3 bytes if the slice cut a multi-byte UTF-8 sequence mid-rune.
	for i := 1; i <= 3 && len(b) >= i; i++ {
		idx := len(b) - i
		if utf8.RuneStart(b[idx]) {
			if !utf8.FullRune(b[idx:]) {
				return b[:idx]
			}
			break
		}
	}
	return b
}

func trimLeadingContinuationBytes(b []byte) []byte {
	for i := 0; i < 3 && len(b) > 0 && !utf8.RuneStart(b[0]); i++ {
		b = b[1:]
	}
	return b
}

func exceedsInvalidUTF8Ratio(sample []byte) bool {
	if len(sample) == 0 {
		return false
	}
	sampleLen := len(sample)
	invalid := 0
	for len(sample) > 0 {
		r, size := utf8.DecodeRune(sample)
		if r == utf8.RuneError && size == 1 {
			invalid++
		}
		sample = sample[size:]
	}
	// If > 15% of sampled bytes are invalid UTF-8, treat as binary.
	return invalid*100 > sampleLen*15
}

// TruncateHeadTail caps raw UTF-8 text to headBudget + tailBudget bytes,
// snapping cleanly to UTF-8 rune and nearby newline boundaries.
func TruncateHeadTail(raw []byte, headBudget, tailBudget int) (head, tail string, omittedBytes int, truncated bool) {
	if headBudget < 0 {
		headBudget = 0
	}
	if tailBudget < 0 {
		tailBudget = 0
	}
	if len(raw) <= headBudget+tailBudget {
		return string(raw), "", 0, false
	}

	// Head slice: walk back to valid UTF-8 boundary, then snap to last newline
	// only within a bounded window so single huge lines cannot collapse head to ~0 bytes.
	hEnd := headBudget
	if hEnd > len(raw) {
		hEnd = len(raw)
	}
	for hEnd > 0 && hEnd < len(raw) && !utf8.RuneStart(raw[hEnd]) {
		hEnd--
	}
	hEnd = len(trimIncompleteTrailingRune(raw[:hEnd]))
	headSnapWindow := 1024
	if headBudget/2 < headSnapWindow {
		headSnapWindow = headBudget / 2
	}
	if nl := bytes.LastIndexByte(raw[:hEnd], '\n'); nl > 0 && hEnd-(nl+1) <= headSnapWindow {
		hEnd = nl + 1
	}

	// Tail slice: walk forward to valid UTF-8 boundary, then snap to first newline
	// only within a bounded window so single huge lines cannot collapse tail to ~0 bytes.
	tStart := len(raw) - tailBudget
	if tStart < hEnd {
		tStart = hEnd
	}
	for tStart < len(raw) && !utf8.RuneStart(raw[tStart]) {
		tStart++
	}
	tailSnapWindow := 1024
	if tailBudget/2 < tailSnapWindow {
		tailSnapWindow = tailBudget / 2
	}
	if nl := bytes.IndexByte(raw[tStart:], '\n'); nl >= 0 && nl+1 <= tailSnapWindow && tStart+nl+1 < len(raw) {
		tStart = tStart + nl + 1
	}

	if tStart <= hEnd {
		return string(raw), "", 0, false
	}
	omitted := resTotalOmitted(len(raw), hEnd, len(raw)-tStart)
	return string(raw[:hEnd]), string(raw[tStart:]), omitted, true
}

func resTotalOmitted(rawLen, headLen, tailLen int) int {
	if rawLen <= headLen+tailLen {
		return 0
	}
	return rawLen - headLen - tailLen
}

func formatShellResult(callID string, res Result, raw []byte, spillErr error) (string, bool) {
	var b strings.Builder
	fmt.Fprintf(&b, "exit_code: %d | duration_ms: %d", res.ExitCode, res.Duration.Milliseconds())
	if res.TimedOut {
		b.WriteString(" | timed_out: true")
	}
	if res.Canceled {
		b.WriteString(" | canceled: true")
	}
	if res.OverflowCapped {
		b.WriteString(" | raw_capture_capped_at_64MB: true")
	}
	b.WriteByte('\n')

	if res.IsBinary {
		fmt.Fprintf(&b, "[binary output: %d bytes", res.TotalBytes)
		if res.SpillPath != "" {
			fmt.Fprintf(&b, "; saved permanently to session spill log for call_id=%q", callID)
		} else if spillErr != nil {
			fmt.Fprintf(&b, "; spill save failed: %v", spillErr)
		}
		b.WriteString("]")
		return b.String(), true
	}

	head, tail, omittedFromDisplay, truncated := TruncateHeadTail(raw, HeadBytes, TailBytes)
	if !truncated && !res.OverflowCapped {
		b.WriteString(head)
		return b.String(), false
	}
	omitted := omittedFromDisplay
	if res.TotalBytes > len(head)+len(tail) {
		omitted = res.TotalBytes - len(head) - len(tail)
	}

	b.WriteString(head)
	if !strings.HasSuffix(head, "\n") {
		b.WriteByte('\n')
	}
	if res.SpillPath != "" {
		fmt.Fprintf(
			&b,
			"\n--- [OUTPUT TRUNCATED: omitted %d of %d total bytes (%d lines); full output saved permanently — inspect via session_history(view=\"spill\", call_id=%q)] ---\n\n",
			omitted,
			res.TotalBytes,
			res.TotalLines,
			callID,
		)
	} else if spillErr != nil {
		fmt.Fprintf(
			&b,
			"\n--- [OUTPUT TRUNCATED: omitted %d of %d total bytes (%d lines); WARNING: failed to save full spill log (%v)] ---\n\n",
			omitted,
			res.TotalBytes,
			res.TotalLines,
			spillErr,
		)
	} else {
		fmt.Fprintf(
			&b,
			"\n--- [OUTPUT TRUNCATED: omitted %d of %d total bytes (%d lines); no spill writer configured] ---\n\n",
			omitted,
			res.TotalBytes,
			res.TotalLines,
		)
	}
	b.WriteString(tail)
	return b.String(), true
}
