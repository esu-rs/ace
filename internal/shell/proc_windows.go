//go:build windows

package shell

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"unsafe"
)

var (
	modKernel32                 = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObjectW        = modKernel32.NewProc("CreateJobObjectW")
	procSetInformationJobObject = modKernel32.NewProc("SetInformationJobObject")
	procAssignProcessToJobObj   = modKernel32.NewProc("AssignProcessToJobObject")
	procTerminateJobObject      = modKernel32.NewProc("TerminateJobObject")

	modNtdll            = syscall.NewLazyDLL("ntdll.dll")
	procNtResumeProcess = modNtdll.NewProc("NtResumeProcess")
)

const (
	jobObjectExtendedLimitInformation = 9
	jobObjectLimitKillOnJobClose      = 0x00002000
	processSetQuota                   = 0x0100
	processTerminate                  = 0x0001
	processSuspendResume              = 0x0800
	processJobAssignAccess            = processSetQuota | processTerminate | processSuspendResume

	createSuspended = 0x00000004
	createNoWindow  = 0x08000000
)

type ioCounters struct {
	ReadOperationCount  uint64
	WriteOperationCount uint64
	OtherOperationCount uint64
	ReadTransferCount   uint64
	WriteTransferCount  uint64
	OtherTransferCount  uint64
}

type jobObjectBasicLimitInformation struct {
	PerProcessUserTimeLimit int64
	PerJobUserTimeLimit     int64
	LimitFlags              uint32
	MinimumWorkingSetSize   uintptr
	MaximumWorkingSetSize   uintptr
	ActiveProcessLimit      uint32
	Affinity                uintptr
	PriorityClass           uint32
	SchedulingClass         uint32
}

type jobObjectExtendedLimitInfo struct {
	BasicLimitInformation jobObjectBasicLimitInformation
	IoInfo                ioCounters
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

type procTreeGuard struct {
	job syscall.Handle
}

func (g *procTreeGuard) Close() {
	if g != nil && g.job != 0 {
		_ = syscall.CloseHandle(g.job)
		g.job = 0
	}
}

func configureProbeIsolation(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow,
	}
}

func configureProcIsolation(cmd *exec.Cmd) {
	// Detach from ace.exe's console (CREATE_NO_WINDOW) so interactive CONIN$
	// readers fail immediately instead of hanging the parent terminal, and start
	// suspended (CREATE_SUSPENDED) so AssignProcessToJobObject attaches before
	// the child can spawn any grandchildren.
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow | createSuspended,
	}
}

func attachProcessTreeGuard(proc *os.Process) (*procTreeGuard, error) {
	if proc == nil {
		return nil, nil
	}
	hProc, openErr := syscall.OpenProcess(processJobAssignAccess, false, uint32(proc.Pid))
	if openErr != nil {
		// Fall back to minimal suspend/resume access so we never leave proc suspended.
		hResume, resErr := syscall.OpenProcess(processSuspendResume, false, uint32(proc.Pid))
		if resErr != nil {
			_ = proc.Kill()
			return nil, fmt.Errorf("open process for resume: %w", openErr)
		}
		st, _, _ := procNtResumeProcess.Call(uintptr(hResume))
		_ = syscall.CloseHandle(hResume)
		if st != 0 {
			_ = proc.Kill()
			return nil, fmt.Errorf("NtResumeProcess status 0x%x after open error: %w", st, openErr)
		}
		return nil, openErr
	}
	defer syscall.CloseHandle(hProc)

	var (
		guard  *procTreeGuard
		jobErr error
	)
	hJob, _, createErr := procCreateJobObjectW.Call(0, 0)
	if hJob == 0 {
		jobErr = createErr
	} else {
		var info jobObjectExtendedLimitInfo
		info.BasicLimitInformation.LimitFlags = jobObjectLimitKillOnJobClose
		r1, _, setErr := procSetInformationJobObject.Call(
			hJob,
			uintptr(jobObjectExtendedLimitInformation),
			uintptr(unsafe.Pointer(&info)),
			unsafe.Sizeof(info),
		)
		if r1 == 0 {
			_ = syscall.CloseHandle(syscall.Handle(hJob))
			jobErr = setErr
		} else {
			r2, _, assignErr := procAssignProcessToJobObj.Call(hJob, uintptr(hProc))
			if r2 == 0 {
				_ = syscall.CloseHandle(syscall.Handle(hJob))
				jobErr = assignErr
			} else {
				guard = &procTreeGuard{job: syscall.Handle(hJob)}
			}
		}
	}

	st, _, _ := procNtResumeProcess.Call(uintptr(hProc))
	if st != 0 {
		if guard != nil {
			killProcessTree(proc, guard)
			guard.Close()
		} else {
			_ = proc.Kill()
		}
		return nil, fmt.Errorf("NtResumeProcess failed with NTSTATUS 0x%x", st)
	}
	return guard, jobErr
}

func killProcessTree(proc *os.Process, guard *procTreeGuard) {
	if guard != nil && guard.job != 0 {
		_, _, _ = procTerminateJobObject.Call(uintptr(guard.job), 1)
	}
	if proc != nil {
		_ = proc.Kill()
	}
}
