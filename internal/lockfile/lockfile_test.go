package lockfile

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestLockWritesPIDAndExcludesSecondHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "lock", "zf-gnmi.pid") // dir created on demand
	l, err := Acquire(path)
	if err != nil {
		t.Fatalf("first Acquire: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil || strings.TrimSpace(string(b)) != strconv.Itoa(os.Getpid()) {
		t.Errorf("lock file = %q, %v; want our pid %d", b, err, os.Getpid())
	}

	// flock is per open file description, so a second open in this same
	// process contends exactly like a second zf-gnmi would.
	_, err = Acquire(path)
	var held *HeldError
	if !errors.As(err, &held) || held.PID != os.Getpid() {
		t.Fatalf("second Acquire = %v, want HeldError naming pid %d", err, os.Getpid())
	}

	l.Release()
	l2, err := Acquire(path)
	if err != nil {
		t.Fatalf("Acquire after Release: %v", err)
	}
	l2.Release()
}

func TestLockOverwritesStalePID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "zf-gnmi.pid")
	if err := os.WriteFile(path, []byte("999999999 trailing junk\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	l, err := Acquire(path) // nobody holds the flock: the old contents are stale
	if err != nil {
		t.Fatalf("Acquire over a stale file: %v", err)
	}
	defer l.Release()
	if b, _ := os.ReadFile(l.Path()); strings.TrimSpace(string(b)) != strconv.Itoa(os.Getpid()) {
		t.Errorf("lock file = %q, want only our pid", b)
	}
}

// A directory that cannot be created is a setup failure, not a held lock. A
// regular file in the path fails even for root, unlike a permissions test.
func TestLockSetupFailureIsNotHeld(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Acquire(filepath.Join(blocker, "lock", "zf-gnmi.pid"))
	var held *HeldError
	if err == nil || errors.As(err, &held) {
		t.Errorf("Acquire under a file = %v, want a setup error that is not HeldError", err)
	}
}
