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

	// maxInlineScriptBytes is the largest Unix script passed via `-c`; larger
	// scripts would approach Linux MAX_ARG_STRLEN (128 KiB per argument).
	maxInlineScriptBytes = 100_000

	// overflowTailKeep is the size of the rolling tail kept once raw capture
	// exceeds MaxRawCaptureBytes.
	overflowTailKeep = TailBytes + 4096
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

var (
	detectOnce  sync.Once
	detectedEnv EnvInfo
)

// DetectNativeShell resolves the canonical native shell for the current OS:
//   - Windows: pwsh (PowerShell 7) preferred, falling back to powershell.exe
//   - Linux:   /bin/bash preferred, falling back to /bin/sh
//   - macOS:   /bin/zsh preferred, falling back to /bin/bash with a warning
//
// On Windows the chosen shell is also launched through the real execution path
// for a one-off process-tree containment self-test. Detection runs once per
// process; later calls return the cached result.
func DetectNativeShell() EnvInfo {
	detectOnce.Do(func() {
		detectedEnv = detectNativeShell()
	})
	return detectedEnv
}

func detectNativeShell() EnvInfo {
	info := EnvInfo{
		OS:   runtime.GOOS,
		Arch: runtime.GOARCH,
	}

	switch runtime.GOOS {
	case "windows":
		info.IsPS = true
		var pwshFailure string
		if p, err := exec.LookPath("pwsh"); err == nil {
			probeErr := probeShellExecutable(p)
			if probeErr == nil {
				info.ShellName = "pwsh"
				info.ShellPath = p
				return withContainmentSelfTest(info)
			}
			pwshFailure = fmt.Sprintf("%s (%v)", p, probeErr)
		}
		if p, err := exec.LookPath("powershell.exe"); err == nil {
			info.ShellName = "powershell"
			info.ShellPath = p
			if pwshFailure != "" {
				info.Warning = legacyPowerShellFallbackWarning(pwshFailure)
			} else {
				info.Warning = legacyPowerShellMissingWarning()
			}
			return withContainmentSelfTest(info)
		}
		info.ShellName = "powershell"
		info.ShellPath = "powershell.exe"
		info.Warning = "Neither pwsh nor powershell.exe was found on PATH; commands may fail."
		if pwshFailure != "" {
			info.Warning += " PowerShell 7 (pwsh) was found at " + pwshFailure + " but failed its startup probe."
		}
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

const legacyPowerShellCaveats = "Windows PowerShell 5.1 differs from pwsh 7: " +
	"no `&&`/`||` pipeline-chain operators (use `; if ($?) { ... }` or check $LASTEXITCODE), no ternary or `??` operators, " +
	"legacy default file encodings (`>`/Out-File write UTF-16LE; Set-Content/Add-Content use the ANSI code page; pass -Encoding explicitly), " +
	"and different quoting of arguments passed to native executables (embedded double quotes are not escaped automatically)."

// legacyPowerShellFallbackWarning explains a fallback from an installed but
// unusable pwsh to Windows PowerShell 5.1 so the model and reviewer adapt.
func legacyPowerShellFallbackWarning(pwshFailure string) string {
	return "PowerShell 7 (pwsh) was found at " + pwshFailure + " but did not pass its startup probe, " +
		"so this session uses Windows PowerShell 5.1 (powershell.exe) instead. " + legacyPowerShellCaveats
}

// legacyPowerShellMissingWarning explains a fallback to Windows PowerShell 5.1
// when PowerShell 7 (pwsh) is not installed on PATH.
func legacyPowerShellMissingWarning() string {
	return "PowerShell 7 (pwsh) was not found on PATH, so this session uses Windows PowerShell 5.1 (powershell.exe) instead. " +
		legacyPowerShellCaveats
}

func withContainmentSelfTest(info EnvInfo) EnvInfo {
	if w := containmentSelfTest(info); w != "" {
		info.Warning = joinWarnings(info.Warning, w)
	}
	return info
}

func joinWarnings(a, b string) string {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	switch {
	case a == "":
		return b
	case b == "":
		return a
	default:
		return a + " " + b
	}
}

// shellProbeTimeouts bounds each startup-probe attempt. A cold PowerShell 7
// start (first launch after boot, Store alias activation, AV scanning) can
// exceed a few seconds, so the probe is generous and retried once before
// falling back to Windows PowerShell 5.1.
var shellProbeTimeouts = []time.Duration{8 * time.Second, 12 * time.Second}

// probeShellExecutable checks whether a LookPath result is actually launchable
// through the real launch path (guards against inaccessible WindowsApps
// execution aliases in restricted environments).
func probeShellExecutable(path string) error {
	var err error
	for _, timeout := range shellProbeTimeouts {
		if err = probeShellOnce(path, timeout); err == nil {
			return nil
		}
	}
	return err
}

func probeShellOnce(path string, timeout time.Duration) error {
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer devNull.Close()

	proc, err := startShellProcess(shellLaunch{
		Path: path,
		Args: []string{"-NoProfile", "-NonInteractive", "-Command", "exit 0"},
		Env:  buildNonInteractiveEnv(os.Environ()),
		Out:  devNull,
	})
	if err != nil {
		return err
	}
	defer proc.Release()

	done := make(chan waitOutcome, 1)
	go func() {
		code, werr := proc.Wait()
		done <- waitOutcome{code: code, err: werr}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case w := <-done:
		if w.err != nil {
			return w.err
		}
		if w.code != 0 {
			return fmt.Errorf("probe exited with code %d", w.code)
		}
		return nil
	case <-timer.C:
		proc.KillTree()
		return fmt.Errorf("probe did not finish within %v", timeout)
	}
}

// shellLaunch is a platform-neutral description of one native shell process.
type shellLaunch struct {
	Path string
	Args []string // arguments after argv[0]
	Dir  string   // empty: inherit ace's working directory
	Env  []string
	// Stdin nil means the null device; otherwise the bytes are written to a
	// pipe that is closed afterwards so the shell sees EOF.
	Stdin []byte
	// Out is the write end of the combined stdout/stderr pipe.
	Out *os.File
}

type waitOutcome struct {
	code int
	err  error
}

// SpillWriter persists tool output permanently inside
// ~/.ace_harness/sessions/<id>/outputs/.
type SpillWriter func(callID string, raw []byte) (string, error)

// Request configures one shell command invocation.
type Request struct {
	CallID string
	// CallSeq is the session-log sequence number of the tool-call item that
	// requested this command. Provider call IDs can repeat across turns, so
	// when CallSeq > 0 spill guidance points at session_history by seq instead
	// of by call_id.
	CallSeq  int64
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
	// When output exceeded MaxRawCaptureBytes the spill log is partial: it holds
	// the first SpillHeadBytes and the last SpillTailBytes of output, separated
	// by a gap marker line, and SpillOmittedBytes in between were never
	// captured. All three are zero when the spill log is complete.
	SpillHeadBytes    int
	SpillTailBytes    int
	SpillOmittedBytes int
	FormattedText     string
}

// Runner executes native OS shell commands with process-tree cleanup, live
// output streaming, binary detection, and hardcoded 48k-byte truncation.
type Runner struct {
	env         EnvInfo
	defaultCWD  string
	spillWriter SpillWriter

	mu         sync.Mutex
	scratchDir string
}

// NewRunner creates a Runner bound to defaultCWD and optional spill persistence.
func NewRunner(defaultCWD string, spill SpillWriter) *Runner {
	return &Runner{
		env:         DetectNativeShell(),
		defaultCWD:  defaultCWD,
		spillWriter: spill,
	}
}

// SetScratchDir sets a private directory owned by ace (e.g. inside the session
// directory) for short-lived files the runner needs. On Unix, scripts larger
// than 100,000 bytes are written there as 0600 files, executed with stdin
// redirected from /dev/null, and deleted afterwards. The directory is created
// (0700) on demand. An empty dir disables this; the runner never falls back to
// the system temp directory.
func (r *Runner) SetScratchDir(dir string) {
	r.mu.Lock()
	r.scratchDir = strings.TrimSpace(dir)
	r.mu.Unlock()
}

func (r *Runner) scratch() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.scratchDir
}

// Env returns the detected native shell metadata.
func (r *Runner) Env() EnvInfo {
	return r.env
}

// Run executes req cleanly, terminating the entire process tree on timeout or
// context cancellation. Timed-out and canceled commands report exit code -1.
func (r *Runner) Run(ctx context.Context, req Request) Result {
	start := time.Now()
	ref := spillRef{callID: req.CallID, seq: req.CallSeq}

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
		res.FormattedText, _ = formatShellResultRef(ref, res, nil, nil, nil)
		return res
	}

	launch, cleanupLaunch := r.buildLaunch(req.Command)
	defer cleanupLaunch()
	launch.Dir = cwd
	launch.Env = buildNonInteractiveEnv(os.Environ())

	pr, pw, pipeErr := os.Pipe()
	if pipeErr != nil {
		dur := time.Since(start)
		return Result{
			ExitCode:      -1,
			Duration:      dur,
			FormattedText: fmt.Sprintf("exit_code: -1\nerror: failed to create shell output pipe: %v", pipeErr),
		}
	}
	launch.Out = pw

	var (
		rawBuf        bytes.Buffer
		overflowTail  []byte
		totalBytes    int
		totalNewlines int
		lastByte      byte
		hasAnyByte    bool
		overflow      bool
		bufMu         sync.Mutex
		outMu         sync.Mutex
		outClosed     bool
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
					outMu.Lock()
					if !outClosed {
						req.OnOutput(string(chunk))
					}
					outMu.Unlock()
				}
			}
			if err != nil {
				return
			}
		}
	}()

	proc, err := startShellProcess(launch)
	if err != nil {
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

	waitCh := make(chan waitOutcome, 1)
	go func() {
		code, werr := proc.Wait()
		waitCh <- waitOutcome{code: code, err: werr}
	}()

	var (
		exitCode int
		waitErr  error
		timedOut bool
		canceled bool
	)

	select {
	case w := <-waitCh:
		exitCode = w.code
		waitErr = w.err
		if err := runCtx.Err(); err != nil && (w.code != 0 || w.err != nil) {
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
		proc.KillTree()
		// Wait briefly for the process to exit after termination.
		select {
		case <-waitCh:
		case <-time.After(3 * time.Second):
		}
	}

	// Releasing terminates any lingering background grandchildren in the
	// Windows Job Object or Unix process group so their inherited pipe writers
	// close promptly.
	proc.Release()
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
	// Prevent any still-blocked reader goroutine from invoking req.OnOutput
	// after Run returns.
	outMu.Lock()
	outClosed = true
	outMu.Unlock()

	dur := time.Since(start)
	if timedOut || canceled {
		// The real exit status of a killed tree is platform noise (1 from
		// TerminateJobObject on Windows, 128 plus the signal on Unix).
		exitCode = -1
	}

	readerFinished := false
	select {
	case <-readDone:
		readerFinished = true
	default:
	}

	bufMu.Lock()
	capturedBytes := rawBuf.Bytes()
	if !readerFinished {
		// The reader may still append; take a private copy.
		capturedBytes = append([]byte(nil), capturedBytes...)
	}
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
	// the captured prefix with the true final rolling tail (bridging from the
	// end of capturedBytes when tailAfterCap is shorter than overflowTailKeep)
	// so head/tail truncation never glues the prefix into the tail.
	displayBytes, tailBinary := buildOverflowDisplay(capturedBytes, tailAfterCap, wasOverflow)

	res := Result{
		ExitCode:       exitCode,
		TimedOut:       timedOut,
		Canceled:       canceled,
		Duration:       dur,
		OverflowCapped: wasOverflow,
		TotalBytes:     obsTotalBytes,
		TotalLines:     obsLines,
	}

	res.IsBinary = looksBinary(capturedBytes) || tailBinary
	needsSpill := res.IsBinary || obsTotalBytes > MaxOutputBytes || wasOverflow
	var spillErr error
	if needsSpill && r.spillWriter != nil {
		payload := capturedBytes
		if wasOverflow {
			var sp spillPartial
			payload, sp = buildOverflowSpill(capturedBytes, tailAfterCap, obsTotalBytes, res.IsBinary)
			res.SpillHeadBytes, res.SpillTailBytes, res.SpillOmittedBytes = sp.head, sp.tail, sp.omitted
		}
		if sp, err := r.spillWriter(req.CallID, payload); err == nil {
			res.SpillPath = sp
		} else {
			spillErr = err
			res.SpillHeadBytes, res.SpillTailBytes, res.SpillOmittedBytes = 0, 0, 0
		}
	}

	res.FormattedText, res.Truncated = formatShellResultRef(ref, res, displayBytes, spillErr, waitErr)
	return res
}

// buildOverflowDisplay assembles the head+tail display buffer when raw capture
// overflowed MaxRawCaptureBytes, bridging from the end of capturedBytes if
// tailAfterCap alone is shorter than overflowTailKeep, and reports whether the
// overflow tail looks binary (tolerating a UTF-8 rune split across the 64 MB
// boundary).
func buildOverflowDisplay(capturedBytes, tailAfterCap []byte, wasOverflow bool) ([]byte, bool) {
	if !wasOverflow || len(tailAfterCap) == 0 {
		return capturedBytes, false
	}
	trueTail := tailAfterCap
	if len(trueTail) < overflowTailKeep && len(capturedBytes) > 0 {
		need := overflowTailKeep - len(trueTail)
		if need > len(capturedBytes) {
			need = len(capturedBytes)
		}
		merged := make([]byte, 0, need+len(trueTail))
		merged = append(merged, capturedBytes[len(capturedBytes)-need:]...)
		merged = append(merged, trueTail...)
		trueTail = merged
	}
	tailForBinary := trueTail
	if bytes.IndexByte(tailAfterCap, 0) >= 0 {
		tailForBinary = tailAfterCap
	} else {
		tailForBinary = trimLeadingContinuationBytes(tailForBinary)
	}
	tailBinary := looksBinary(tailForBinary)

	if len(capturedBytes) < HeadBytes+4096 {
		return capturedBytes, tailBinary
	}
	displayBytes := make([]byte, 0, HeadBytes+4096+len(trueTail))
	displayBytes = append(displayBytes, capturedBytes[:HeadBytes+4096]...)
	displayBytes = append(displayBytes, trueTail...)
	return displayBytes, tailBinary
}

type spillPartial struct {
	head, tail, omitted int
}

// spillGapMarker is the line inserted into a partial spill log where output
// was dropped because it exceeded MaxRawCaptureBytes.
func spillGapMarker(head, omitted, tail, total int) string {
	return fmt.Sprintf(
		"\n--- [ace: OUTPUT GAP: %d bytes omitted here and never captured. Output exceeded the %d-byte in-memory capture cap; "+
			"this log holds the first %d bytes before this line and the last %d bytes after it, out of %d total bytes.] ---\n",
		omitted, MaxRawCaptureBytes, head, tail, total,
	)
}

// buildOverflowSpill assembles the spill payload for output that exceeded
// MaxRawCaptureBytes: the captured head, an explicit gap marker, and the
// rolling tail. If head and tail together cover the whole output nothing was
// lost and they are simply concatenated.
func buildOverflowSpill(head, tail []byte, total int, binary bool) ([]byte, spillPartial) {
	if len(head)+len(tail) >= total {
		out := make([]byte, 0, len(head)+len(tail))
		out = append(out, head...)
		out = append(out, tail...)
		return out, spillPartial{}
	}
	if !binary {
		// Keep both sides on UTF-8 rune boundaries; partial runes count as omitted.
		head = trimIncompleteTrailingRune(head)
		tail = trimLeadingContinuationBytes(tail)
	}
	omitted := total - len(head) - len(tail)
	marker := spillGapMarker(len(head), omitted, len(tail), total)
	out := make([]byte, 0, len(head)+1+len(marker)+len(tail))
	out = append(out, head...)
	if len(head) > 0 && head[len(head)-1] != '\n' {
		out = append(out, '\n')
	}
	out = append(out, marker...)
	out = append(out, tail...)
	return out, spillPartial{head: len(head), tail: len(tail), omitted: omitted}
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

// PowerShell bootstrap pieces. The prelude silences progress records, makes
// native output decode as UTF-8 ([Console]::OutputEncoding), and makes text
// piped INTO native commands UTF-8 without BOM ($OutputEncoding; Windows
// PowerShell 5.1 defaults to ASCII and turns non-ASCII into '?').
//
// psRunScript runs the script in $__s and passes on its exit code: that of the
// script's last statement, or the one it exits with. PowerShell holds back a
// table for up to 300 ms to size its columns, and with it everything after it,
// and drops all of that when an exit statement or an uncaught error ends the
// session. So the bootstrap itself never uses exit, shows an uncaught error as
// ordinary output, and, if the script exits, waits and writes an empty line,
// which makes PowerShell let go of what it holds.
const (
	psPrelude = "$ProgressPreference='SilentlyContinue'; " +
		"[Console]::OutputEncoding=[System.Text.Encoding]::UTF8; " +
		"$OutputEncoding=[System.Text.UTF8Encoding]::new($false); "
	psRunScript = "$global:__code=0; " +
		"$__t=\"`r`n`$global:__code=if (`$?) { 0 } elseif (`$LASTEXITCODE) { `$LASTEXITCODE } else { 1 }\"; " +
		"$__sb=try { [scriptblock]::Create($__s + $__t) } catch { [scriptblock]::Create($__s) }; " +
		"try { & $__sb; if (-not $? -and -not $__code) { $__code=if ($LASTEXITCODE) { $LASTEXITCODE } else { 1 } }; $__done=$true } " +
		"catch { $_; $__code=1; $__done=$true } " +
		"finally { if (-not $__done) { Start-Sleep -Milliseconds 350; '' } }; " +
		"if ($__code) { $host.SetShouldExit($__code) }"
)

// powerShellArgs returns the pwsh/powershell.exe arguments (and stdin payload,
// if any) that run script through the bootstrap.
func powerShellArgs(script string) (args []string, stdin []byte) {
	// Base64 UTF-8 scriptblock via -Command avoids both Windows quoting/newline
	// mangling AND -EncodedCommand's hardcoded `#< CLIXML` stderr/progress XML,
	// while keeping stdin on the null device for normal-sized scripts.
	b64 := base64.StdEncoding.EncodeToString([]byte(script))
	if len(b64) <= 24_000 {
		boot := psPrelude +
			"$global:LASTEXITCODE=0; " +
			"$__s=[System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('" + b64 + "')); " +
			psRunScript
		return []string{"-NoProfile", "-NonInteractive", "-Command", boot}, nil
	}
	// Very large scripts stream base64 over stdin and drain it to EOF before
	// invoking the scriptblock so subcommands inside the script still see EOF.
	boot := psPrelude +
		"$__b64=[Console]::In.ReadToEnd(); " +
		"$global:LASTEXITCODE=0; " +
		"$__s=[System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String($__b64)); " +
		psRunScript
	return []string{"-NoProfile", "-NonInteractive", "-Command", boot}, []byte(b64)
}

func unixShellFlags(shellName string) []string {
	switch shellName {
	case "bash":
		return []string{"--noprofile", "--norc"}
	case "zsh":
		return []string{"--no-rcs"}
	default:
		return nil
	}
}

// buildLaunch returns the launch description for script plus a cleanup func
// that must run after the command finishes.
func (r *Runner) buildLaunch(script string) (shellLaunch, func()) {
	noop := func() {}
	if r.env.IsPS {
		args, stdin := powerShellArgs(script)
		return shellLaunch{Path: r.env.ShellPath, Args: args, Stdin: stdin}, noop
	}

	flags := unixShellFlags(r.env.ShellName)
	// On Unix, prefer -c with stdin=/dev/null so stdin-reading commands inside a
	// multi-line script cannot swallow subsequent script lines.
	if len(script) <= maxInlineScriptBytes {
		args := append(append([]string(nil), flags...), "-c", script)
		return shellLaunch{Path: r.env.ShellPath, Args: args}, noop
	}

	// Scripts beyond Linux MAX_ARG_STRLEN headroom run from a private 0600 file
	// in the engine-supplied scratch directory, still with stdin=/dev/null.
	if path, err := r.writeScratchScript(script); err == nil {
		args := append(append([]string(nil), flags...), path)
		return shellLaunch{Path: r.env.ShellPath, Args: args}, func() { _ = os.Remove(path) }
	}

	// Legacy fallback (no scratch dir configured, or it is unwritable): feed the
	// script on stdin via -s. Commands in the script that read stdin can consume
	// the remainder of the script in this mode.
	args := append(append([]string(nil), flags...), "-s")
	return shellLaunch{Path: r.env.ShellPath, Args: args, Stdin: []byte(script + "\n")}, noop
}

var errNoScratchDir = errors.New("no scratch directory configured")

func (r *Runner) writeScratchScript(script string) (string, error) {
	dir := r.scratch()
	if dir == "" {
		return "", errNoScratchDir
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, "ace-script-*.sh") // created with mode 0600
	if err != nil {
		return "", err
	}
	path := f.Name()
	if _, err := f.WriteString(script + "\n"); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

// nonInteractiveOverrides are forced into every command's environment so tools
// fail fast instead of waiting for input that can never arrive.
var nonInteractiveOverrides = []struct{ key, value string }{
	{"GIT_TERMINAL_PROMPT", "0"},
	{"PAGER", "cat"},
	{"GIT_PAGER", "cat"},
	{"NO_COLOR", "1"},
	{"TERM", "dumb"},
	// Editors: `false` exits non-zero immediately, so `git commit` without -m,
	// `git rebase -i`, `crontab -e`, etc. fail fast. (`true` would silently
	// accept defaults such as an unedited rebase todo list.)
	{"GIT_EDITOR", "false"},
	{"GIT_SEQUENCE_EDITOR", "false"},
	{"EDITOR", "false"},
	{"VISUAL", "false"},
	// Git Credential Manager: never show GUI/TTY credential prompts.
	{"GCM_INTERACTIVE", "never"},
	// OpenSSH 8.4+: never launch an askpass helper (GUI dialog) for passwords
	// or host-key confirmation.
	{"SSH_ASKPASS_REQUIRE", "never"},
	// Git, which ignores SSH_ASKPASS_REQUIRE, also asks for HTTPS credentials
	// through the helper named here, which many Linux desktops set to a GUI
	// dialog. A helper chosen for Git itself (GIT_ASKPASS or core.askPass) stays.
	{"SSH_ASKPASS", ""},
}

func buildNonInteractiveEnv(base []string) []string {
	overrides := make(map[string]string, len(nonInteractiveOverrides))
	for _, o := range nonInteractiveOverrides {
		overrides[o.key] = o.value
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
	for _, o := range nonInteractiveOverrides {
		if !seen[o.key] {
			out = append(out, o.key+"="+o.value)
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
	return string(raw[:hEnd]), string(raw[tStart:]), tStart - hEnd, true
}

// spillRef identifies the tool call whose spill log the model should inspect.
type spillRef struct {
	callID string
	seq    int64
}

// historyCall renders the session_history invocation that retrieves the spill.
func (s spillRef) historyCall() string {
	if s.seq > 0 {
		return fmt.Sprintf(`session_history(view="spill", seq=%d)`, s.seq)
	}
	return fmt.Sprintf(`session_history(view="spill", call_id=%q)`, s.callID)
}

func formatShellResult(callID string, res Result, raw []byte, spillErr error) (string, bool) {
	return formatShellResultRef(spillRef{callID: callID}, res, raw, spillErr, nil)
}

func formatShellResultRef(ref spillRef, res Result, raw []byte, spillErr, waitErr error) (string, bool) {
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
	if waitErr != nil && !res.TimedOut && !res.Canceled {
		if errors.Is(waitErr, exec.ErrWaitDelay) {
			b.WriteString(" | io_wait_exceeded: true")
		} else {
			fmt.Fprintf(&b, " | wait_error: %s", waitErr.Error())
		}
	}
	b.WriteByte('\n')

	partialSpill := res.SpillPath != "" && res.SpillOmittedBytes > 0

	if res.IsBinary {
		fmt.Fprintf(&b, "[binary output: %d bytes", res.TotalBytes)
		switch {
		case partialSpill:
			fmt.Fprintf(&b,
				"; PARTIAL spill log saved permanently: first %d bytes and last %d bytes (the %d bytes between them exceeded the %d-byte capture cap and were never captured; an OUTPUT GAP marker line separates them) — inspect via %s",
				res.SpillHeadBytes, res.SpillTailBytes, res.SpillOmittedBytes, MaxRawCaptureBytes, ref.historyCall())
		case res.SpillPath != "":
			fmt.Fprintf(&b, "; full output saved permanently to session spill log — inspect via %s", ref.historyCall())
		case spillErr != nil:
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
	switch {
	case partialSpill:
		fmt.Fprintf(
			&b,
			"\n--- [OUTPUT TRUNCATED: omitted %d of %d total bytes (%d lines) from this view. Output exceeded the %d-byte in-memory capture cap, so the spill log saved permanently is PARTIAL: it holds the first %d bytes and the last %d bytes; the %d bytes between them were never captured (an OUTPUT GAP marker line marks the spot) — inspect via %s] ---\n\n",
			omitted,
			res.TotalBytes,
			res.TotalLines,
			MaxRawCaptureBytes,
			res.SpillHeadBytes,
			res.SpillTailBytes,
			res.SpillOmittedBytes,
			ref.historyCall(),
		)
	case res.SpillPath != "":
		fmt.Fprintf(
			&b,
			"\n--- [OUTPUT TRUNCATED: omitted %d of %d total bytes (%d lines); full output saved permanently — inspect via %s] ---\n\n",
			omitted,
			res.TotalBytes,
			res.TotalLines,
			ref.historyCall(),
		)
	case spillErr != nil:
		fmt.Fprintf(
			&b,
			"\n--- [OUTPUT TRUNCATED: omitted %d of %d total bytes (%d lines); WARNING: failed to save full spill log (%v)] ---\n\n",
			omitted,
			res.TotalBytes,
			res.TotalLines,
			spillErr,
		)
	default:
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
