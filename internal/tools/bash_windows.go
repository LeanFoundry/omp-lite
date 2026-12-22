//go:build windows

package tools

import (
	"os"
	"os/exec"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// shellCommand builds the shell invocation for Windows hosts.
func shellCommand(command string) *exec.Cmd {
	comspec := os.Getenv("COMSPEC")
	if comspec == "" {
		comspec = "cmd.exe"
	}
	return exec.Command(comspec, "/C", command)
}

func shellFallbackPossible(*exec.Cmd) bool { return false }

func fallbackShellCommand(command string) *exec.Cmd { return shellCommand(command) }

// procGroup owns a Windows job object. The job carries
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE, so TerminateJobObject (and closing the
// handle) kills every process the shell started, not just the leader.
type procGroup struct {
	job  windows.Handle
	proc *os.Process
}

func startProcessGroup(cmd *exec.Cmd) (*procGroup, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	group := &procGroup{proc: cmd.Process}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return group, nil // fall back to killing the leader only
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(job)
		return group, nil
	}
	handle, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.SYNCHRONIZE, false, uint32(cmd.Process.Pid))
	if err != nil {
		windows.CloseHandle(job)
		return group, nil
	}
	defer windows.CloseHandle(handle)
	if err := windows.AssignProcessToJobObject(job, handle); err != nil {
		windows.CloseHandle(job)
		return group, nil
	}
	group.job = job
	return group, nil
}

func (p *procGroup) kill() {
	if p == nil {
		return
	}
	if p.job != 0 {
		_ = windows.TerminateJobObject(p.job, 1)
		return
	}
	if p.proc != nil {
		_ = p.proc.Kill()
	}
}

func (p *procGroup) gone() bool {
	if p == nil {
		return true
	}
	if p.job == 0 {
		return true // no job handle: the leader was killed synchronously
	}
	var accounting jobBasicAccounting
	if err := windows.QueryInformationJobObject(p.job, windows.JobObjectBasicAccountingInformation,
		uintptr(unsafe.Pointer(&accounting)), uint32(unsafe.Sizeof(accounting)), nil); err != nil {
		return true
	}
	return accounting.ActiveProcesses == 0
}

func (p *procGroup) waitGone(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if p.gone() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// jobBasicAccounting mirrors JOBOBJECT_BASIC_ACCOUNTING_INFORMATION, which
// x/sys/windows does not declare.
type jobBasicAccounting struct {
	TotalUserTime             int64
	TotalKernelTime           int64
	ThisPeriodTotalUserTime   int64
	ThisPeriodTotalKernelTime int64
	TotalPageFaultCount       uint32
	TotalProcesses            uint32
	ActiveProcesses           uint32
	TotalTerminatedProcesses  uint32
}

func (p *procGroup) close() {
	if p != nil && p.job != 0 {
		_ = windows.CloseHandle(p.job)
		p.job = 0
	}
}
