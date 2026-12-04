// Package runtimecfg applies the Go-runtime half of the collector's footprint
// budget (the switch's CPU and RAM belong to the platform agents first): a cap
// on Go-side CPU parallelism (GOMAXPROCS) and a soft heap ceiling (GOMEMLIMIT).
// It also neutralizes inherited GO* environment variables so an ambient shell
// setting can neither reshape our runtime behind the configured settings' back
// nor leak into the subprocesses we exec.
package runtimecfg

import (
	"fmt"
	"log/slog"
	"math"
	"os"
	"runtime"
	"runtime/debug"
)

// Effective is the runtime state read back after Apply, so callers log and
// test what the runtime actually holds rather than what was requested.
type Effective struct {
	Threads  int   // runtime.GOMAXPROCS(0)
	MemLimit int64 // debug.SetMemoryLimit(-1); math.MaxInt64 = no limit
}

// Env abstracts the process environment so tests can exercise neutralization
// without stripping the test binary's own GOROOT/GOCACHE (the sim and e2e
// harnesses shell out to `go build`).
type Env struct {
	Lookup func(key string) (string, bool)
	Unset  func(key string) error
}

// OSEnv is the real process environment.
func OSEnv() Env { return Env{Lookup: os.LookupEnv, Unset: os.Unsetenv} }

// goVars is the explicit set of Go runtime and toolchain variables cleared at
// startup. It is a list rather than a "GO" prefix match on purpose: a prefix
// sweep would also delete unrelated variables such as
// GOOGLE_APPLICATION_CREDENTIALS.
var goVars = []string{
	// Runtime: read by the Go runtime before main() runs.
	"GOMAXPROCS", "GOMEMLIMIT", "GOGC", "GOTRACEBACK", "GODEBUG",
	// Toolchain: no effect on us, but inherited by any Go tool we exec.
	"GOFLAGS", "GOROOT", "GOPATH", "GOTOOLCHAIN", "GOCACHE", "GOMODCACHE",
	"GOENV", "GOOS", "GOARCH", "GOEXPERIMENT", "GOPROXY", "GOPRIVATE",
	"GONOSUMDB", "GOWORK",
}

// DefaultThreads is the compiled -threads default: NumCPU clamped to [2, 4].
// Modest switch SoCs land inside the cap; large linecards are capped so a GC
// pause or encoding burst cannot take every core the platform agent needs; the
// floor of 2 keeps some parallelism on single-core boxes.
func DefaultThreads(numCPU int) int {
	return max(2, min(numCPU, 4))
}

// Apply neutralizes inherited GO* variables, then sets GOMAXPROCS and the soft
// memory limit. threads <= 0 selects DefaultThreads; memLimit is in bytes
// (math.MaxInt64 = no limit). It logs and returns the effective values.
func Apply(log *slog.Logger, threads int, memLimit int64) Effective {
	return apply(log, OSEnv(), threads, memLimit)
}

func apply(log *slog.Logger, env Env, threads int, memLimit int64) Effective {
	if threads <= 0 {
		threads = DefaultThreads(runtime.NumCPU())
	}
	neutralizeRuntimeEnv(log, env, threads, memLimit)
	runtime.GOMAXPROCS(threads)
	debug.SetMemoryLimit(memLimit)

	eff := Effective{Threads: runtime.GOMAXPROCS(0), MemLimit: debug.SetMemoryLimit(-1)}
	log.Info("runtime limits", "threads", eff.Threads, "memLimit", FormatBytes(eff.MemLimit),
		"memLimitBytes", eff.MemLimit, "numCPU", runtime.NumCPU())
	return eff
}

// neutralizeRuntimeEnv clears every variable in goVars that is set, resetting
// the runtime-affecting ones to Go's compiled defaults, and logs each one so a
// developer who expected an env override is told it was ignored.
func neutralizeRuntimeEnv(log *slog.Logger, env Env, threads int, memLimit int64) {
	for _, k := range goVars {
		v, ok := env.Lookup(k)
		if !ok {
			continue
		}
		switch k {
		case "GOMAXPROCS":
			log.Warn(fmt.Sprintf("GOMAXPROCS was set in the environment (=%s); ignored, using -threads=%d instead. Use the flag, not the env var.", v, threads))
		case "GOMEMLIMIT":
			log.Warn(fmt.Sprintf("GOMEMLIMIT was set in the environment (=%s); ignored, using -mem-limit=%s instead. Use the flag, not the env var.", v, FormatBytes(memLimit)))
		case "GOGC":
			debug.SetGCPercent(100)
			log.Warn(fmt.Sprintf("GOGC was set in the environment (=%s); reset to the Go default (100).", v))
		case "GOTRACEBACK":
			debug.SetTraceback("single")
			log.Warn(fmt.Sprintf("GOTRACEBACK was set in the environment (=%s); reset to the Go default (single).", v))
		case "GODEBUG":
			log.Warn(fmt.Sprintf("GODEBUG was set in the environment (=%s); the runtime read it before startup and it cannot be undone, but it is cleared for subprocesses. Do not set it for zf-gnmi.", v))
		default:
			log.Info("cleared Go toolchain variable so subprocesses do not inherit it", "var", k)
		}
		if err := env.Unset(k); err != nil {
			log.Warn("could not clear environment variable", "var", k, "err", err)
		}
	}
}

// FormatBytes renders a memory limit for logs: "off" for no limit, an exact
// GiB/MiB/KiB value when it divides evenly, else raw bytes.
func FormatBytes(n int64) string {
	switch {
	case n == math.MaxInt64:
		return "off"
	case n > 0 && n%(1<<30) == 0:
		return fmt.Sprintf("%dGiB", n>>30)
	case n > 0 && n%(1<<20) == 0:
		return fmt.Sprintf("%dMiB", n>>20)
	case n > 0 && n%(1<<10) == 0:
		return fmt.Sprintf("%dKiB", n>>10)
	default:
		return fmt.Sprintf("%dB", n)
	}
}
