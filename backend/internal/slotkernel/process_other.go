//go:build !unix

package slotkernel

import (
	"os"
	"os/exec"
)

// 非 unix 平台（windows）没有 POSIX 进程组：退化为只杀单进程。
// CI 的 windows_amd64 产物需要能编译通过；槽内核的正式运行面只支持 linux/darwin。

func setProcessGroup(cmd *exec.Cmd) {}

func terminateProcessGroup(pid int) error {
	if pid <= 1 {
		return nil
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}

func killProcessGroup(pid int) error { return terminateProcessGroup(pid) }

func processGroupAlive(pid int) bool {
	if pid <= 1 {
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return p.Signal(os.Signal(nil)) == nil
}
