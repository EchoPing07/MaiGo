//go:build windows

package grpcbridge

import (
	"errors"
	"io"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// managedProcess 托管子进程句柄；Windows 用 Job Object 绑定整棵进程树。
type managedProcess struct {
	cmd  *exec.Cmd
	job  windows.Handle
	once sync.Once
}

// prepareManagedCommand 隐藏 shim 窗口，避免控制台进程抢占前台。
func prepareManagedCommand(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
}

func attachManagedProcess(cmd *exec.Cmd) *managedProcess {
	process := &managedProcess{cmd: cmd}
	if cmd == nil || cmd.Process == nil {
		return process
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return process
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return process
	}
	handle, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err != nil {
		_ = windows.CloseHandle(job)
		return process
	}
	defer windows.CloseHandle(handle)
	if err := windows.AssignProcessToJobObject(job, handle); err != nil {
		_ = windows.CloseHandle(job)
		return process
	}
	process.job = job
	return process
}

func (p *managedProcess) kill() {
	if p == nil {
		return
	}
	if p.job != 0 {
		_ = windows.TerminateJobObject(p.job, 1)
	}
	if p.cmd != nil && p.cmd.Process != nil {
		_ = KillProcessTree(p.cmd.Process.Pid)
		_ = p.cmd.Process.Kill()
	}
}

func (p *managedProcess) close() {
	if p == nil {
		return
	}
	p.once.Do(func() {
		if p.job != 0 {
			_ = windows.CloseHandle(p.job)
			p.job = 0
		}
	})
}

// KillProcessTree 用 taskkill 终止 pid 及其全部子孙进程。
func KillProcessTree(pid int) error {
	if pid <= 0 {
		return nil
	}
	cmd := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid)) // #nosec G204 -- pid 来自自有进程
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return nil
		}
		return err
	}
	return nil
}
