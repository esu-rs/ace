//go:build windows

package shell

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// descendantScript starts a background grandchild (Start-Process) and a native
// child of the shell. For "exit" the native child is started via
// System.Diagnostics.Process and left running when the script exits; for
// "timeout"/"cancel" it is a plain foreground `ping`, which blocks the script.
func descendantScript(mode string) string {
	s := `$ping = Join-Path $env:SystemRoot 'System32\PING.EXE'
$bg = Start-Process -FilePath $ping -ArgumentList '-n','60','127.0.0.1' -NoNewWindow -PassThru
[Console]::Out.WriteLine("ACE_BG_PID=$($bg.Id)")
`
	if mode == "exit" {
		return s + `$psi = New-Object System.Diagnostics.ProcessStartInfo $ping, '-n 60 127.0.0.1'
$psi.UseShellExecute = $false
$fg = [System.Diagnostics.Process]::Start($psi)
[Console]::Out.WriteLine("ACE_FG_PID=$($fg.Id)")
exit 0
`
	}
	return s + `[Console]::Out.WriteLine("ACE_FG_PARENT=$PID")
& $ping -n 60 127.0.0.1
`
}

var (
	reBGPID    = regexp.MustCompile(`ACE_BG_PID=(\d+)`)
	reFGPID    = regexp.MustCompile(`ACE_FG_PID=(\d+)`)
	reFGParent = regexp.MustCompile(`ACE_FG_PARENT=(\d+)`)
)

// resolveDescendants extracts the PIDs announced in output so far; a foreground
// child announced via ACE_FG_PARENT is located as the shell's PING.EXE child.
func resolveDescendants(output string) map[string]int {
	found := map[string]int{}
	if m := reBGPID.FindStringSubmatch(output); m != nil {
		found["bg"], _ = strconv.Atoi(m[1])
	}
	if m := reFGPID.FindStringSubmatch(output); m != nil {
		found["fg"], _ = strconv.Atoi(m[1])
	}
	if m := reFGParent.FindStringSubmatch(output); m != nil && found["bg"] != 0 {
		parent, _ := strconv.Atoi(m[1])
		for _, pid := range childPIDs(uint32(parent), "PING.EXE") {
			if int(pid) != found["bg"] {
				found["fg"] = int(pid)
				break
			}
		}
	}
	return found
}

func childPIDs(parent uint32, exe string) []uint32 {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(snap)
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	var out []uint32
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		if e.ParentProcessID == parent && strings.EqualFold(windows.UTF16ToString(e.ExeFile[:]), exe) {
			out = append(out, e.ProcessID)
		}
	}
	return out
}

// procWatch holds a handle opened while the process was alive, so later
// liveness checks cannot be fooled by PID reuse.
type procWatch struct {
	pid    int
	handle windows.Handle
}

func watchProcess(pid int) (*procWatch, error) {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return &procWatch{pid: pid}, nil // already gone
		}
		return nil, err
	}
	// Every descendant in descendantScript is PING.EXE; anything else means the
	// PID was already recycled, i.e. the original process is gone.
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &n); err == nil &&
		!strings.EqualFold(filepath.Base(windows.UTF16ToString(buf[:n])), "PING.EXE") {
		_ = windows.CloseHandle(h)
		return &procWatch{pid: pid}, nil
	}
	return &procWatch{pid: pid, handle: h}, nil
}

func (w *procWatch) gone(timeout time.Duration) bool {
	if w.handle == 0 {
		return true
	}
	ev, err := windows.WaitForSingleObject(w.handle, uint32(timeout.Milliseconds()))
	return err == nil && ev == windows.WAIT_OBJECT_0
}

func (w *procWatch) kill() {
	if w.handle != 0 {
		_ = windows.TerminateProcess(w.handle, 1)
		_, _ = windows.WaitForSingleObject(w.handle, 2000)
	}
}

func (w *procWatch) close() {
	if w.handle != 0 {
		_ = windows.CloseHandle(w.handle)
		w.handle = 0
	}
}

func TestContainmentSelfTestPassesForEveryPowerShell(t *testing.T) {
	env := DetectNativeShell()
	if strings.Contains(env.Warning, "containment") {
		t.Fatalf("startup containment self-test reported a problem: %s", env.Warning)
	}
	paths := []string{env.ShellPath}
	for _, name := range []string{"pwsh", "powershell.exe"} {
		if p, err := exec.LookPath(name); err == nil && !strings.EqualFold(p, env.ShellPath) {
			paths = append(paths, p)
		}
	}
	for _, p := range paths {
		t0 := time.Now()
		rep := runContainmentSelfTest(p)
		elapsed := time.Since(t0)
		if !rep.contained || !rep.verified {
			t.Fatalf("containment self-test failed for %s: %+v", p, rep)
		}
		if elapsed > 10*time.Second {
			t.Fatalf("containment self-test too slow for %s: %v", p, elapsed)
		}
		t.Logf("containment self-test for %s passed in %v", p, elapsed)
	}
}

// Store-installed pwsh (an MSIX/Desktop Bridge app) lets its children break
// away from ace's job unless the desktop-app policy attribute is applied. With
// the policy disabled the self-test must detect the escape (and clean up).
func TestContainmentSelfTestDetectsStorePowerShellBreakaway(t *testing.T) {
	p, err := exec.LookPath("pwsh")
	if err != nil || !strings.Contains(strings.ToLower(p), `\windowsapps\`) {
		t.Skip("Microsoft Store pwsh not installed; breakaway cannot be reproduced")
	}
	disableDesktopAppPolicy.Store(true)
	defer disableDesktopAppPolicy.Store(false)
	rep := runContainmentSelfTest(p)
	if rep.contained || !rep.verified {
		t.Fatalf("expected the self-test to detect Store pwsh breakaway without the policy, got %+v", rep)
	}
	warn := containmentSelfTest(EnvInfo{IsPS: true, ShellPath: p})
	if !strings.Contains(warn, "cancel/timeout may leave child processes running") {
		t.Fatalf("missing containment warning: %q", warn)
	}
}

// Windows PowerShell 5.1 defaults $OutputEncoding to ASCII, turning non-ASCII
// text piped into native commands into '?'. Verify the bootstrap on every
// available PowerShell edition, for both the inline and the stdin script path.
func TestPowerShellBootstrapPipesUTF8IntoNativeCommands(t *testing.T) {
	shells := map[string]string{}
	if p, err := exec.LookPath("pwsh"); err == nil {
		shells["pwsh"] = p
	}
	if p, err := exec.LookPath("powershell.exe"); err == nil {
		shells["powershell"] = p
	}
	if len(shells) == 0 {
		t.Skip("no PowerShell available")
	}
	const word = "café-ñandú-日本"
	for name, path := range shells {
		r := &Runner{env: EnvInfo{OS: "windows", ShellName: name, ShellPath: path, IsPS: true}, defaultCWD: t.TempDir()}
		for _, big := range []bool{false, true} {
			cmd := `'` + word + `' | findstr.exe "caf"`
			if big {
				cmd = "# " + strings.Repeat("pad ", 6000) + "\n" + cmd
			}
			res := r.Run(t.Context(), Request{CallID: "c-enc", Command: cmd, Timeout: 30 * time.Second})
			if res.ExitCode != 0 || !strings.Contains(res.FormattedText, word) {
				t.Fatalf("%s (large=%v): non-ASCII text did not survive a pipe into a native command: %+v", name, big, res)
			}
			if strings.Contains(res.FormattedText, "\ufeff") {
				t.Fatalf("%s (large=%v): BOM leaked into native stdin/output: %q", name, big, res.FormattedText)
			}
		}
	}
}

// PowerShell buffers tables, and exiting drops what it still holds. A script
// that fails must keep its output, in order, along with its exit code.
func TestPowerShellBootstrapKeepsOutputOfFailingScripts(t *testing.T) {
	shells := map[string]string{}
	for _, exe := range []string{"pwsh", "powershell.exe"} {
		if p, err := exec.LookPath(exe); err == nil {
			shells[exe] = p
		}
	}
	if len(shells) == 0 {
		t.Skip("no PowerShell available")
	}
	const table = "[pscustomobject]@{Name='cell-1'}; 'after-table'; "
	for _, tc := range []struct {
		name, script string
		code         int
		want         []string // in this order
	}{
		{"failing native command", table + "cmd /c exit 5", 5, []string{"cell-1", "after-table"}},
		{"failing cmdlet", table + "Get-Item no-such-item", 1, []string{"cell-1", "after-table", "no-such-item"}},
		{"explicit exit", table + "exit 7", 7, []string{"cell-1", "after-table"}},
		{"explicit exit 0", table + "cmd /c exit 5; exit 0", 0, []string{"cell-1", "after-table"}},
		{"uncaught error", table + "throw 'thrown-text'; 'not-reached'", 1, []string{"cell-1", "after-table", "thrown-text"}},
		{"earlier failure only", "cmd /c exit 5; " + table, 0, []string{"cell-1", "after-table"}},
		{"return after success", table + "return", 0, []string{"cell-1", "after-table"}},
		{"syntax error", "if (", 1, []string{"Missing condition"}},
	} {
		for name, path := range shells {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				t.Parallel()
				r := &Runner{env: EnvInfo{OS: "windows", ShellName: name, ShellPath: path, IsPS: true}, defaultCWD: t.TempDir()}
				res := r.Run(t.Context(), Request{CallID: "c-exit", Command: tc.script, Timeout: 60 * time.Second})
				if res.ExitCode != tc.code {
					t.Errorf("exit code = %d, want %d", res.ExitCode, tc.code)
				}
				rest := res.FormattedText
				for _, w := range tc.want {
					_, after, ok := strings.Cut(rest, w)
					if !ok {
						t.Fatalf("output lacks %q in the expected order: %q", w, res.FormattedText)
					}
					rest = after
				}
				if strings.Contains(res.FormattedText, "not-reached") {
					t.Errorf("the script went on after an uncaught error: %q", res.FormattedText)
				}
			})
		}
	}
}

// The probe must reject something that is not a working PowerShell quickly.
func TestProbeShellExecutableRejectsUnusableExecutable(t *testing.T) {
	t0 := time.Now()
	if err := probeShellExecutable(`C:\definitely\missing\pwsh.exe`); err == nil {
		t.Fatal("expected probe of a missing executable to fail")
	}
	// findstr.exe exits non-zero for PowerShell's arguments.
	if err := probeShellExecutable(`C:\Windows\System32\findstr.exe`); err == nil {
		t.Fatal("expected probe of a non-PowerShell executable to fail")
	}
	if elapsed := time.Since(t0); elapsed > 5*time.Second {
		t.Fatalf("probe failures should be fast, took %v", elapsed)
	}
	if p, err := exec.LookPath("pwsh"); err == nil {
		if err := probeShellExecutable(p); err != nil {
			t.Fatalf("probe of installed pwsh failed: %v", err)
		}
	}
}

func TestCreateEnvBlockDedupesAndKeepsSystemRoot(t *testing.T) {
	block, err := createEnvBlock([]string{"b=1", "A=2", "a=3", "=C:=C:\\x", "Path=p"})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	start := 0
	for i, c := range block {
		if c == 0 {
			if i == start {
				break
			}
			got = append(got, windows.UTF16ToString(block[start:i]))
			start = i + 1
		}
	}
	joined := strings.Join(got, "|")
	if strings.Count(strings.ToUpper(joined), "A=") != 1 || !strings.Contains(joined, "a=3") {
		t.Fatalf("expected case-insensitive dedupe keeping the last value, got %q", joined)
	}
	if !strings.Contains(joined, "SYSTEMROOT=") || !strings.Contains(joined, "=C:=C:\\x") {
		t.Fatalf("missing SYSTEMROOT or per-drive entry: %q", joined)
	}
}

func TestShellProcessReleaseTerminatesProcessWhenJobMissing(t *testing.T) {
	ps, err := exec.LookPath("powershell.exe")
	if err != nil {
		t.Skip("powershell.exe not available")
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	args, stdin := powerShellArgs("Start-Sleep -Seconds 30")
	proc, err := startShellProcess(shellLaunch{
		Path:  ps,
		Args:  args,
		Stdin: stdin,
		Env:   buildNonInteractiveEnv(os.Environ()),
		Out:   pw,
	})
	_ = pw.Close()
	if err != nil {
		t.Fatalf("startShellProcess: %v", err)
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(proc.Pid()))
	if err != nil {
		proc.Release()
		t.Fatalf("OpenProcess(%d): %v", proc.Pid(), err)
	}
	defer windows.CloseHandle(h)

	// Simulate job-creation failure by closing the job without killing the process
	// (we cannot unset KILL_ON_JOB_CLOSE once set, so create a fresh process-only handle
	// by verifying Release calls TerminateProcess when job==0).
	proc.mu.Lock()
	if proc.job != 0 {
		// Unset KILL_ON_JOB_CLOSE first so closing the job handle does not kill the process.
		var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
		_, _ = windows.SetInformationJobObject(proc.job, windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)))
		_ = windows.CloseHandle(proc.job)
		proc.job = 0
	}
	proc.mu.Unlock()

	proc.Release()
	if ev, err := windows.WaitForSingleObject(h, 3000); err != nil || ev != windows.WAIT_OBJECT_0 {
		_ = windows.TerminateProcess(h, 1)
		t.Fatalf("Release() with job==0 leaked shell process (ev=0x%x, err=%v)", ev, err)
	}
}
