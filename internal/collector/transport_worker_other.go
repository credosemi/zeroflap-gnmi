//go:build !linux

package collector

import "syscall"

// workerSysProcAttr: parent-death signalling is Linux-only; the switch is
// Linux, this stub keeps the package building on dev machines.
func workerSysProcAttr() *syscall.SysProcAttr { return nil }
