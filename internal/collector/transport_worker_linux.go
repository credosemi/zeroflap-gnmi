//go:build linux

package collector

import "syscall"

// workerSysProcAttr asks the kernel to SIGTERM the worker if the daemon dies,
// so a crashed or killed daemon cannot leave a module in diagnostic mode.
func workerSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
}
