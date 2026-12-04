//go:build simsysfs

package collector

import (
	"log/slog"

	"github.com/credosemi/zf-gnmi/internal/fakemodule"
)

// In simsysfs builds the sysfs transport talks to fake modules instead of
// /sys/module/sx_core, configured from CREDO_SIM_MODULES and CREDO_SIM_FAIL_FILE
// like mlxreg-sim. Run with -access sysfs (auto still probes the real tree).
// Production builds never compile this file.
func init() {
	defaultSysfsFS = fakemodule.NewBankFromEnv(sysfsModuleRoot)
	slog.Warn("simsysfs build: sysfs register access goes to simulated modules, not hardware")
}
