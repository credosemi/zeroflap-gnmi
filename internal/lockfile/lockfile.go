// Package lockfile is zf-gnmi's single-instance lock: one daemon per switch,
// enforced with an flock on a PID file, because two collectors would interleave
// their CDB conversations on the same modules.
package lockfile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// DefaultPath is where the lock lives: /var/lock is the system's lock
// directory (a symlink to the /run/lock tmpfs on Cumulus and EOS), cleared on
// reboot along with any stale lock.
const DefaultPath = "/var/lock/zf-gnmi.pid"

// HeldError reports that another process holds the single-instance lock.
type HeldError struct {
	Path string
	PID  int // holder's PID as written in the lock file; 0 if unreadable
}

func (e *HeldError) Error() string {
	if e.PID == 0 {
		return fmt.Sprintf("lock %s is held by another process", e.Path)
	}
	return fmt.Sprintf("lock %s is held by pid %d", e.Path, e.PID)
}

// Lock is a held single-instance lock. The kernel releases it when the
// process exits for any reason, so a crash never leaves a stale lock.
type Lock struct {
	f *os.File
}

// Acquire takes an exclusive, non-blocking flock on the file at path (creating
// its directory if needed) and writes our PID into it. If another process holds
// it, the error is a *HeldError naming that process's PID; any other error
// means the lock could not be set up at all.
func Acquire(path string) (*Lock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		defer f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, &HeldError{Path: path, PID: readPID(f)}
		}
		return nil, err
	}
	// We hold the lock, so the PID we overwrite (if any) is a dead process's.
	err = f.Truncate(0)
	if err == nil {
		_, err = f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return &Lock{f: f}, nil
}

// Path is the lock file's location.
func (l *Lock) Path() string { return l.f.Name() }

// Release drops the lock. The file stays: removing it would race the next
// starter, and its stale PID is overwritten by whoever locks it next.
func (l *Lock) Release() {
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	_ = l.f.Close()
}

func readPID(f *os.File) int {
	buf := make([]byte, 32)
	n, _ := f.ReadAt(buf, 0)
	pid, err := strconv.Atoi(strings.TrimSpace(string(buf[:n])))
	if err != nil {
		return 0
	}
	return pid
}
