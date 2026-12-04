// Command mlxreg-sim is a drop-in stand-in for mstflint's `mlxreg`, used to test
// zf-gnmi without hardware. It understands the MCIA --indexes/--get/--set
// invocations the collector makes and keeps a persistent memory image per
// (device, module). The cable behaviour itself (identity, Credo CDB firmware,
// fault injection) is internal/fakemodule; this command only adds the mlxreg
// CLI protocol and the state file that carries memory between invocations.
//
// Point the collector at it with -mlxreg-bin and a dummy -mst-dev, e.g.
//
//	./dist/zf-gnmi -listen :9339 -mlxreg-bin ./dist/mlxreg-sim -mst-dev sim0 -module-range 0-3
//
// Cables are configured via CREDO_SIM_MODULES (default a mixed set), e.g.
// "0:CFZ8D8S2M12BA1HW,1:CFZ4D4S1M12EA1OR". State lives in $CREDO_SIM_STATE
// (default <tmp>/credo-mlxreg-sim.json); delete it to reset.
//
// A cable speaks Credo telemetry 1.x by default. Suffixes select other firmware:
// "@v2" for telemetry 2.x opcodes and reply layouts, "@v<N>" for any other
// telemetry version register value, "@elog2" for revision-2 (32-byte,
// nanosecond) event-log entries, and "@bo<N>" (N = 2 or 4) for a 1:N breakout
// cable whose far-end modules each keep their own event log, e.g.
// "0:CFZ8D8S2M12BA1HW@v2@elog2". Commands from the other dialect fail with a
// non-success CDB status, as real firmware would.
//
// Fault injection: every op on a module listed in $CREDO_SIM_FAIL_FILE (default
// $CREDO_SIM_STATE.fail, e.g. "1" or "0,1") fails like a real mlxreg error. The
// file is re-read per op, so tests toggle failures at runtime by writing or
// removing it.
package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"github.com/credosemi/zf-gnmi/internal/fakemodule"
	"github.com/credosemi/zf-gnmi/internal/logging"
)

func main() {
	// Logs go to stderr only (stdout carries the dword output the collector parses);
	// quiet by default, raise with CREDO_SIM_LOG=debug to trace register ops.
	logging.Setup(logging.Options{Level: envOr("CREDO_SIM_LOG", "error"), Output: os.Stderr})

	args := os.Args[1:]
	dev := argValue(args, "-d")
	indexes := argValue(args, "--indexes")
	isGet := hasFlag(args, "--get")
	isSet := hasFlag(args, "--set")
	if indexes == "" || (!isGet && !isSet) {
		// Not an MCIA op we model (e.g. --show_reg); succeed quietly.
		slog.Debug("ignoring non-MCIA invocation", "args", strings.Join(args, " "))
		return
	}

	idx := parseIndexes(indexes)
	module := idx["module"]
	page := idx["page_number"]
	offset := idx["device_address"]
	size := idx["size"]
	slog.Debug("mcia op", "dev", dev, "module", module, "page", page, "offset", offset, "size", size, "get", isGet, "set", isSet)

	env := fakemodule.EnvConfig()
	if err := fakemodule.FailFile(env.FailPath)(module); err != nil {
		// Mimic a real mlxreg failure: an "-E-" line on stderr and a non-zero exit.
		fmt.Fprintf(os.Stderr, "-E- %v\n", err)
		os.Exit(1)
	}

	lock, err := os.OpenFile(env.StatePath+".lock", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		die("lock: %v", err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		die("flock: %v", err)
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)

	state := loadState(env.StatePath)
	mem := state.module(dev, module, env.Models)

	if isSet {
		fakemodule.Engine{}.Write(mem, module, page, offset, parseSet(size, argValue(args, "--set")))
		saveState(env.StatePath, state)
		return
	}
	printDwords(mem.Read(page, offset, size))
}

// ---- state persistence -----------------------------------------------------

type simState struct {
	Modules map[string]*fakemodule.Module `json:"modules"`
}

func (s *simState) module(dev string, module int, models map[int]string) *fakemodule.Module {
	key := fmt.Sprintf("%s/%d", dev, module)
	if m, ok := s.Modules[key]; ok {
		return m
	}
	m := fakemodule.NewFor(module, models)
	s.Modules[key] = m
	return m
}

func loadState(path string) *simState {
	s := &simState{Modules: map[string]*fakemodule.Module{}}
	b, err := os.ReadFile(path)
	if err != nil {
		return s
	}
	_ = json.Unmarshal(b, s)
	if s.Modules == nil {
		s.Modules = map[string]*fakemodule.Module{}
	}
	return s
}

func saveState(path string, s *simState) {
	b, err := json.Marshal(s)
	if err != nil {
		die("marshal state: %v", err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		die("write state: %v", err)
	}
}

// ---- mlxreg CLI compatibility ---------------------------------------------

var setRE = regexp.MustCompile(`dword\[(\d+)\]\s*=\s*0x([0-9a-fA-F]+)`)

// parseSet turns "dword[i]=0x..." assignments into size bytes (big-endian).
func parseSet(size int, sets string) []byte {
	data := make([]byte, size)
	for _, sub := range setRE.FindAllStringSubmatch(sets, -1) {
		i, _ := strconv.Atoi(sub[1])
		v, _ := strconv.ParseUint(sub[2], 16, 32)
		w := []byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}
		for j := 0; j < 4 && i*4+j < size; j++ {
			data[i*4+j] = w[j]
		}
	}
	return data
}

// printDwords emits big-endian dwords in the format the collector's parser reads.
func printDwords(data []byte) {
	for i := 0; i < (len(data)+3)/4; i++ {
		var w [4]byte
		for j := 0; j < 4; j++ {
			if i*4+j < len(data) {
				w[j] = data[i*4+j]
			}
		}
		dw := uint32(w[0])<<24 | uint32(w[1])<<16 | uint32(w[2])<<8 | uint32(w[3])
		fmt.Printf("dword[%d]: 0x%08x\n", i, dw)
	}
}

func parseIndexes(s string) map[string]int {
	out := map[string]int{}
	for _, part := range strings.Split(s, ",") {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err == nil {
			out[strings.TrimSpace(k)] = n
		}
	}
	return out
}

func argValue(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func hasFlag(args []string, flag string) bool {
	for _, a := range args {
		if a == flag {
			return true
		}
	}
	return false
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func die(format string, args ...interface{}) {
	slog.Error(fmt.Sprintf(format, args...))
	os.Exit(1)
}
