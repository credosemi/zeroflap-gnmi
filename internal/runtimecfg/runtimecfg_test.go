package runtimecfg

import (
	"bytes"
	"log/slog"
	"math"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
)

// These tests change process-global runtime state (GOMAXPROCS, the memory
// limit, GC percent), so none of them run in parallel and each restores the
// original values on cleanup.
func restoreRuntime(t *testing.T) {
	t.Helper()
	procs := runtime.GOMAXPROCS(0)
	limit := debug.SetMemoryLimit(-1)
	gc := debug.SetGCPercent(-1)
	debug.SetGCPercent(gc)
	t.Cleanup(func() {
		runtime.GOMAXPROCS(procs)
		debug.SetMemoryLimit(limit)
		debug.SetGCPercent(gc)
	})
}

// fakeEnv is an in-memory Env, so tests never touch the real environment.
func fakeEnv(vars map[string]string) Env {
	return Env{
		Lookup: func(k string) (string, bool) { v, ok := vars[k]; return v, ok },
		Unset:  func(k string) error { delete(vars, k); return nil },
	}
}

func bufLogger() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})), &buf
}

func TestDefaultThreads(t *testing.T) {
	for _, tc := range []struct{ cpus, want int }{
		{1, 2}, {2, 2}, {3, 3}, {4, 4}, {8, 4}, {16, 4}, {128, 4},
	} {
		if got := DefaultThreads(tc.cpus); got != tc.want {
			t.Errorf("DefaultThreads(%d) = %d, want %d", tc.cpus, got, tc.want)
		}
	}
}

func TestApplySetsRuntime(t *testing.T) {
	restoreRuntime(t)
	log, buf := bufLogger()

	eff := apply(log, fakeEnv(map[string]string{}), 3, 128<<20)

	if got := runtime.GOMAXPROCS(0); got != 3 || eff.Threads != 3 {
		t.Errorf("GOMAXPROCS = %d (eff %d), want 3", got, eff.Threads)
	}
	if got := debug.SetMemoryLimit(-1); got != 128<<20 || eff.MemLimit != 128<<20 {
		t.Errorf("memory limit = %d (eff %d), want %d", got, eff.MemLimit, 128<<20)
	}
	if !strings.Contains(buf.String(), "threads=3") || !strings.Contains(buf.String(), "memLimit=128MiB") {
		t.Errorf("startup log missing effective values:\n%s", buf.String())
	}
}

func TestApplyAutoThreads(t *testing.T) {
	restoreRuntime(t)
	log, _ := bufLogger()

	eff := apply(log, fakeEnv(map[string]string{}), 0, math.MaxInt64)

	if want := DefaultThreads(runtime.NumCPU()); eff.Threads != want {
		t.Errorf("auto threads = %d, want %d", eff.Threads, want)
	}
	if eff.MemLimit != math.MaxInt64 {
		t.Errorf("memory limit = %d, want MaxInt64 (off)", eff.MemLimit)
	}
}

func TestNeutralizeRuntimeEnv(t *testing.T) {
	restoreRuntime(t)
	log, buf := bufLogger()
	vars := map[string]string{
		"GOMAXPROCS":                     "1",
		"GOMEMLIMIT":                     "1GiB",
		"GOGC":                           "off",
		"GOTRACEBACK":                    "crash",
		"GODEBUG":                        "gctrace=1",
		"GOFLAGS":                        "-x",
		"GOOGLE_APPLICATION_CREDENTIALS": "/keep/me.json",
		"PATH":                           "/usr/bin",
	}
	debug.SetGCPercent(-1) // simulate an inherited GOGC=off having taken effect

	eff := apply(log, fakeEnv(vars), 3, 128<<20)

	// The flag values win over the env values.
	if eff.Threads != 3 || eff.MemLimit != 128<<20 {
		t.Errorf("effective = %+v, want threads 3, memLimit %d", eff, 128<<20)
	}
	// GOGC is reset to the compiled default.
	if prev := debug.SetGCPercent(100); prev != 100 {
		t.Errorf("GC percent after neutralize = %d, want 100", prev)
	}
	// Every Go var is cleared; unrelated vars, including GO-prefixed ones, survive.
	for _, k := range goVars {
		if _, ok := vars[k]; ok {
			t.Errorf("%s still set after neutralize", k)
		}
	}
	for _, k := range []string{"GOOGLE_APPLICATION_CREDENTIALS", "PATH"} {
		if _, ok := vars[k]; !ok {
			t.Errorf("%s was cleared but is not a Go variable", k)
		}
	}
	// Each observed variable is reported.
	out := buf.String()
	for _, want := range []string{
		"GOMAXPROCS was set in the environment (=1); ignored, using -threads=3",
		"GOMEMLIMIT was set in the environment (=1GiB); ignored, using -mem-limit=128MiB",
		"GOGC was set", "GOTRACEBACK was set", "GODEBUG was set", "var=GOFLAGS",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "GOOGLE_APPLICATION_CREDENTIALS") {
		t.Errorf("log mentions an unrelated variable:\n%s", out)
	}
}

func TestFormatBytes(t *testing.T) {
	for _, tc := range []struct {
		in   int64
		want string
	}{
		{math.MaxInt64, "off"},
		{256 << 20, "256MiB"},
		{1 << 30, "1GiB"},
		{512 << 10, "512KiB"},
		{1000, "1000B"},
	} {
		if got := FormatBytes(tc.in); got != tc.want {
			t.Errorf("FormatBytes(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
