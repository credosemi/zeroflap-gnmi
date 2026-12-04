package fakemodule

import (
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"unicode"
)

// DefaultModules is the cable set used when CREDO_SIM_MODULES is unset.
const DefaultModules = "0:CFZ8D8S2M12BA1HW,1:CFZ4D4S1M12EA1OR,2:CFZ4D4S1M12EA1OR,3:CFZ8D8S2M12BA1HW"

// SimEnv is the simulator configuration shared by every simulated transport.
type SimEnv struct {
	Models    map[int]string // module index -> cable spec: part number plus optional @ suffixes (see NewSim)
	StatePath string         // mlxreg-sim state file; also anchors the default fail file
	FailPath  string         // fault-injection file, see FailFile
}

// EnvConfig reads CREDO_SIM_MODULES, CREDO_SIM_STATE (default
// <tmp>/credo-mlxreg-sim.json) and CREDO_SIM_FAIL_FILE (default
// $CREDO_SIM_STATE.fail).
func EnvConfig() SimEnv {
	state := envOr("CREDO_SIM_STATE", os.TempDir()+"/credo-mlxreg-sim.json")
	return SimEnv{
		Models:    ParseModules(envOr("CREDO_SIM_MODULES", DefaultModules)),
		StatePath: state,
		FailPath:  envOr("CREDO_SIM_FAIL_FILE", state+".fail"),
	}
}

// ParseModules parses "index:spec" pairs separated by commas, where spec is a
// part number with optional firmware suffixes (see NewSim).
func ParseModules(spec string) map[int]string {
	out := map[int]string{}
	for _, part := range strings.Split(spec, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), ":")
		if !ok {
			continue
		}
		if n, err := strconv.Atoi(strings.TrimSpace(k)); err == nil {
			out[n] = strings.TrimSpace(v)
		}
	}
	return out
}

// FailFile returns a fault predicate backed by the file at path: module indexes
// separated by commas or whitespace. The file is re-read on every call, so
// writing or removing it toggles failures at runtime; a missing file fails
// nothing. Bad tokens are logged and skipped.
func FailFile(path string) func(module int) error {
	return func(module int) error {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		for _, tok := range strings.FieldsFunc(string(b), func(r rune) bool { return r == ',' || unicode.IsSpace(r) }) {
			n, err := strconv.Atoi(tok)
			if err != nil {
				slog.Error("ignoring bad module index in fail file", "path", path, "token", tok)
				continue
			}
			if n == module {
				return fmt.Errorf("simulated failure: module %d is listed in %s", module, path)
			}
		}
		return nil
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
