//go:build !windows

package grpcbridge

import (
	"errors"
	"os/exec"
	"syscall"
)

// managedProcess 托管子进程句柄；Unix 通过进程组覆盖 shim 拉起的子进程。
type managedProcess struct {
	cmd *exec.Cmd
}

// prepareManagedCommand 让子进程成为独立进程组组长。
func prepareManagedCommand(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

func attachManagedProcess(cmd *exec.Cmd) *managedProcess {
	return &managedProcess{cmd: cmd}
}

func (p *managedProcess) kill() {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return
	}
	_ = KillProcessTree(p.cmd.Process.Pid)
	_ = p.cmd.Process.Kill()
}

func (p *managedProcess) close() {}

// KillProcessTree 终止 pid 所在进程组；没有独立进程组时回退到单进程终止。
func KillProcessTree(pid int) error {
	if pid <= 0 {
		return nil
	}
	err := syscall.Kill(-pid, syscall.SIGKILL)
	if err == nil || errors.Is(err, syscall.ESRCH) {
		return nil
	}
	fallback := syscall.Kill(pid, syscall.SIGKILL)
	if fallback == nil || errors.Is(fallback, syscall.ESRCH) {
		return nil
	}
	return err
}
