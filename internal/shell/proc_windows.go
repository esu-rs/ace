//go:build windows

package shell

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	// PROC_THREAD_ATTRIBUTE_DESKTOP_APP_POLICY
	// (ProcThreadAttributeValue(18, FALSE, TRUE, FALSE)); Windows 10 1703+.
	procThreadAttributeDesktopAppPolicy = 0x00020012
	// PROCESS_CREATION_DESKTOP_APP_BREAKAWAY_DISABLE_PROCESS_TREE: the new
	// process and all of its descendants may not use the packaged-app
	// (Desktop Bridge) breakaway that otherwise lets children of Microsoft
	// Store apps such as Store-installed pwsh escape ace's Job Object.
	desktopAppBreakawayDisableProcessTree = 0x2
)

var (
	modKernel32        = windows.NewLazySystemDLL("kernel32.dll")
	procIsProcessInJob = modKernel32.NewProc("IsProcessInJob")
)

var (
	// desktopAppPolicyUnsupported is latched once this OS has rejected the
	// desktop-app policy attribute but accepted the same launch without it.
	desktopAppPolicyUnsupported atomic.Bool
	// disableDesktopAppPolicy is a test hook that reproduces the pre-fix launch.
	disableDesktopAppPolicy atomic.Bool
)

// shellProcess is a running shell inside its own kill-on-close Job Object.
//
// The shell is created with CREATE_NO_WINDOW, so it gets its own new,
// windowless console instead of sharing ace's terminal: programs that open
// CONIN$/CON directly (bypassing stdin, which is NUL or a pipe) cannot steal
// keystrokes from or write into ace's terminal. Such readers do NOT fail fast,
// though; they block waiting for console input that can never arrive (e.g.
// `cmd /c "set /p x=<CON"`), and the per-command timeout or a user cancel is
// the backstop that kills the tree.
//
// It is also created CREATE_SUSPENDED and only resumed after it has been
// assigned to the job, so no grandchild can be spawned outside the job.
type shellProcess struct {
	pid int

	mu       sync.Mutex
	process  windows.Handle
	job      windows.Handle // 0 if a job could not be created/assigned
	waiting  bool
	waited   bool
	released bool

	closeStdin func() // closes the parent's end of the stdin pipe (if any)
}

type desktopPolicyError struct{ err error }

func (e *desktopPolicyError) Error() string {
	return "desktop app breakaway policy rejected: " + e.err.Error()
}

func (e *desktopPolicyError) Unwrap() error { return e.err }

func startShellProcess(l shellLaunch) (*shellProcess, error) {
	usePolicy := !desktopAppPolicyUnsupported.Load() && !disableDesktopAppPolicy.Load()
	p, err := createShellProcess(l, usePolicy)
	var perr *desktopPolicyError
	if err != nil && usePolicy && errors.As(err, &perr) {
		// Older Windows without PROC_THREAD_ATTRIBUTE_DESKTOP_APP_POLICY: fall
		// back to the plain launch (job + suspended start, no policy).
		p2, err2 := createShellProcess(l, false)
		if err2 != nil {
			return nil, err2
		}
		desktopAppPolicyUnsupported.Store(true)
		return p2, nil
	}
	return p, err
}

func createShellProcess(l shellLaunch, useDesktopPolicy bool) (*shellProcess, error) {
	if l.Out == nil {
		return nil, errors.New("shell output pipe is required")
	}
	cur := windows.CurrentProcess()

	// Inheritable duplicates handed to the child; the parent's copies are
	// closed as soon as CreateProcess has returned.
	var inherit []windows.Handle
	defer func() {
		for _, h := range inherit {
			_ = windows.CloseHandle(h)
		}
	}()
	dupInheritable := func(f *os.File) (windows.Handle, error) {
		var d windows.Handle
		err := windows.DuplicateHandle(cur, windows.Handle(f.Fd()), cur, &d, 0, true, windows.DUPLICATE_SAME_ACCESS)
		runtime.KeepAlive(f)
		if err != nil {
			return 0, err
		}
		inherit = append(inherit, d)
		return d, nil
	}

	var (
		stdinR     windows.Handle
		stdinW     *os.File
		closeStdin = func() {}
	)
	if l.Stdin == nil {
		nul, err := os.Open(os.DevNull)
		if err != nil {
			return nil, fmt.Errorf("open %s for stdin: %w", os.DevNull, err)
		}
		stdinR, err = dupInheritable(nul)
		_ = nul.Close()
		if err != nil {
			return nil, fmt.Errorf("duplicate stdin handle: %w", err)
		}
	} else {
		r, w, err := os.Pipe()
		if err != nil {
			return nil, fmt.Errorf("create stdin pipe: %w", err)
		}
		stdinR, err = dupInheritable(r)
		_ = r.Close()
		if err != nil {
			_ = w.Close()
			return nil, fmt.Errorf("duplicate stdin handle: %w", err)
		}
		stdinW = w
		var once sync.Once
		closeStdin = func() { once.Do(func() { _ = w.Close() }) }
	}
	ok := false
	defer func() {
		if !ok {
			closeStdin()
		}
	}()

	// Separate stdout/stderr duplicates mirror os/exec when Stdout == Stderr.
	stdoutH, err := dupInheritable(l.Out)
	if err != nil {
		return nil, fmt.Errorf("duplicate stdout handle: %w", err)
	}
	stderrH, err := dupInheritable(l.Out)
	if err != nil {
		return nil, fmt.Errorf("duplicate stderr handle: %w", err)
	}

	nAttrs := uint32(1)
	if useDesktopPolicy {
		nAttrs = 2
	}
	attrs, err := windows.NewProcThreadAttributeList(nAttrs)
	if err != nil {
		return nil, fmt.Errorf("allocate process attribute list: %w", err)
	}
	defer attrs.Delete()

	// Only these handles are inherited, even though other inheritable handles
	// (e.g. os.Pipe ends of concurrent commands) may exist in ace.
	handles := []windows.Handle{stdinR, stdoutH, stderrH}
	if err := attrs.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&handles[0]), uintptr(len(handles))*unsafe.Sizeof(handles[0])); err != nil {
		return nil, fmt.Errorf("set inherited handle list: %w", err)
	}
	if useDesktopPolicy {
		policy := new(uint32)
		*policy = desktopAppBreakawayDisableProcessTree
		if err := attrs.Update(procThreadAttributeDesktopAppPolicy, unsafe.Pointer(policy), unsafe.Sizeof(*policy)); err != nil {
			return nil, &desktopPolicyError{err}
		}
	}

	si := new(windows.StartupInfoEx)
	si.Cb = uint32(unsafe.Sizeof(*si))
	si.Flags = windows.STARTF_USESTDHANDLES | windows.STARTF_USESHOWWINDOW
	si.ShowWindow = windows.SW_HIDE
	si.StdInput = stdinR
	si.StdOutput = stdoutH
	si.StdErr = stderrH
	si.ProcThreadAttributeList = attrs.List()

	appName, err := windows.UTF16PtrFromString(l.Path)
	if err != nil {
		return nil, err
	}
	cmdLine, err := windows.UTF16PtrFromString(composeCommandLine(l.Path, l.Args))
	if err != nil {
		return nil, err
	}
	var dir *uint16
	if l.Dir != "" {
		if dir, err = windows.UTF16PtrFromString(l.Dir); err != nil {
			return nil, err
		}
	}
	var envBlock *uint16
	if l.Env != nil {
		block, err := createEnvBlock(l.Env)
		if err != nil {
			return nil, err
		}
		envBlock = &block[0]
	}

	flags := uint32(windows.CREATE_NO_WINDOW | windows.CREATE_SUSPENDED |
		windows.CREATE_UNICODE_ENVIRONMENT | windows.EXTENDED_STARTUPINFO_PRESENT)
	pi := new(windows.ProcessInformation)
	err = windows.CreateProcess(appName, cmdLine, nil, nil, true, flags, envBlock, dir, &si.StartupInfo, pi)
	runtime.KeepAlive(handles)
	if err != nil {
		if useDesktopPolicy && (errors.Is(err, windows.ERROR_INVALID_PARAMETER) || errors.Is(err, windows.ERROR_NOT_SUPPORTED)) {
			return nil, &desktopPolicyError{err}
		}
		return nil, err
	}
	defer windows.CloseHandle(pi.Thread)

	p := &shellProcess{
		pid:        int(pi.ProcessId),
		process:    pi.Process,
		closeStdin: closeStdin,
	}
	// Best effort: on hosts where a job cannot be created or assigned the shell
	// still runs and is killed directly; only its descendants are unprotected.
	p.job, _ = newKillOnCloseJob(pi.Process)

	if _, err := windows.ResumeThread(pi.Thread); err != nil {
		if p.job != 0 {
			_ = windows.TerminateJobObject(p.job, 1)
			_ = windows.CloseHandle(p.job)
		}
		_ = windows.TerminateProcess(pi.Process, 1)
		_ = windows.CloseHandle(pi.Process)
		return nil, fmt.Errorf("resume shell process: %w", err)
	}
	ok = true

	if stdinW != nil {
		go func(data []byte) {
			_, _ = stdinW.Write(data)
			closeStdin()
		}(l.Stdin)
	}
	return p, nil
}

func newKillOnCloseJob(process windows.Handle) (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	if err := windows.AssignProcessToJobObject(job, process); err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

// Pid returns the shell's process ID.
func (p *shellProcess) Pid() int {
	return p.pid
}

// Wait blocks until the shell exits and returns its exit code. A non-nil
// error means the wait itself failed; the code is then -1.
func (p *shellProcess) Wait() (int, error) {
	p.mu.Lock()
	if p.process == 0 || p.waiting {
		p.mu.Unlock()
		return -1, errors.New("shell process handle unavailable")
	}
	p.waiting = true
	h := p.process
	p.mu.Unlock()

	ev, err := windows.WaitForSingleObject(h, windows.INFINITE)
	var code uint32
	if err == nil {
		if ev == windows.WAIT_OBJECT_0 {
			err = windows.GetExitCodeProcess(h, &code)
		} else {
			err = fmt.Errorf("WaitForSingleObject returned 0x%x", ev)
		}
	}

	p.mu.Lock()
	p.waiting = false
	p.waited = true
	if p.released {
		_ = windows.CloseHandle(h)
		p.process = 0
	}
	p.mu.Unlock()

	if err != nil {
		return -1, err
	}
	return int(code), nil
}

// KillTree terminates every process in the job (or just the shell if no job
// could be created).
func (p *shellProcess) KillTree() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.released {
		return
	}
	if p.job != 0 {
		_ = windows.TerminateJobObject(p.job, 1)
	}
	if p.process != 0 && !p.waited {
		_ = windows.TerminateProcess(p.process, 1)
	}
}

// Release terminates whatever is left in the job (e.g. background
// grandchildren holding the output pipe open) and frees OS resources. It is
// idempotent and safe to call while Wait is blocked.
func (p *shellProcess) Release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.released {
		return
	}
	p.released = true
	if p.job != 0 {
		_ = windows.TerminateJobObject(p.job, 1)
		_ = windows.CloseHandle(p.job)
		p.job = 0
	} else if p.process != 0 && !p.waited {
		_ = windows.TerminateProcess(p.process, 1)
	}
	if p.process != 0 && !p.waiting {
		_ = windows.CloseHandle(p.process)
		p.process = 0
	}
	p.closeStdin()
}

// jobContains reports whether process h is a member of the shell's job.
func (p *shellProcess) jobContains(h windows.Handle) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.job == 0 {
		return false, errors.New("the shell is not in a Job Object (job creation or assignment failed)")
	}
	var result int32
	r1, _, callErr := procIsProcessInJob.Call(uintptr(h), uintptr(p.job), uintptr(unsafe.Pointer(&result)))
	if r1 == 0 {
		return false, callErr
	}
	return result != 0, nil
}

// composeCommandLine matches os/exec's command line construction on Windows.
func composeCommandLine(path string, args []string) string {
	var b strings.Builder
	b.WriteString(syscall.EscapeArg(path))
	for _, a := range args {
		b.WriteByte(' ')
		b.WriteString(syscall.EscapeArg(a))
	}
	return b.String()
}

// createEnvBlock mirrors os/exec + syscall on Windows: case-insensitive
// de-duplication (last value wins), SYSTEMROOT always present, entries sorted
// by upper-cased name, UTF-16, double-NUL terminated.
func createEnvBlock(env []string) ([]uint16, error) {
	type entry struct{ key, kv string }
	seen := make(map[string]bool, len(env))
	var entries []entry
	hasSystemRoot := false
	for i := len(env) - 1; i >= 0; i-- {
		kv := env[i]
		if strings.IndexByte(kv, 0) >= 0 {
			return nil, errors.New("environment variable contains NUL")
		}
		eq := strings.IndexByte(kv, '=')
		if eq == 0 {
			// Per-drive cwd entries such as "=C:=C:\dir" start with '='.
			eq = strings.IndexByte(kv[1:], '=') + 1
		}
		if eq <= 0 {
			continue
		}
		key := strings.ToUpper(kv[:eq])
		if seen[key] {
			continue
		}
		seen[key] = true
		if key == "SYSTEMROOT" {
			hasSystemRoot = true
		}
		entries = append(entries, entry{key: key, kv: kv})
	}
	if !hasSystemRoot {
		entries = append(entries, entry{key: "SYSTEMROOT", kv: "SYSTEMROOT=" + os.Getenv("SYSTEMROOT")})
	}
	slices.SortStableFunc(entries, func(a, b entry) int { return strings.Compare(a.key, b.key) })

	block := make([]uint16, 0, 4096)
	for _, e := range entries {
		block = append(block, utf16.Encode([]rune(e.kv))...)
		block = append(block, 0)
	}
	if len(entries) == 0 {
		block = append(block, 0)
	}
	block = append(block, 0)
	return block, nil
}
