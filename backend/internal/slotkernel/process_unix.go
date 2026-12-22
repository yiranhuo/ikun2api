//go:build unix

package slotkernel

import (
	"os/exec"
	"syscall"
)

// setProcessGroup 让子进程自成一个进程组（pgid = pid），这样 Stop/孤儿清理
// 可以整组发信号，不会留下 bash 子壳或孙进程。
func setProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

func terminateProcessGroup(pid int) error {
	if pid <= 1 {
		return nil
	}
	return syscall.Kill(-pid, syscall.SIGTERM)
}

func killProcessGroup(pid int) error {
	if pid <= 1 {
		return nil
	}
	return syscall.Kill(-pid, syscall.SIGKILL)
}

// processGroupAlive 判断进程组是否还有成员（kill -0 语义；EPERM 也算存活）。
func processGroupAlive(pid int) bool {
	if pid <= 1 {
		return false
	}
	err := syscall.Kill(-pid, 0)
	if err == nil {
		return true
	}
	return err == syscall.EPERM
}
