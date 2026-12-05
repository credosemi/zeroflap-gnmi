package collector

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/credosemi/zf-gnmi/internal/config"
	"github.com/credosemi/zf-gnmi/internal/fakemodule"
	"github.com/credosemi/zf-gnmi/internal/model"
	"github.com/credosemi/zf-gnmi/internal/store"
)

// goTool locates a usable `go` binary (GOROOT first, then PATH), skipping the
// test if none is available — the sim-backed tests need to compile the simulator.
func goTool(t *testing.T) string {
	t.Helper()
	if cand := filepath.Join(runtime.GOROOT(), "bin", "go"); fileExists(cand) {
		return cand
	}
	if p, err := exec.LookPath("go"); err == nil {
		return p
	}
	t.Skip("go tool not found; skipping simulator integration test")
	return ""
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// buildSim compiles cmd/mlxreg-sim to a temp path for use as the register backend.
func buildSim(t *testing.T) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "mlxreg-sim")
	var stderr bytes.Buffer
	cmd := exec.Command(goTool(t), "build", "-o", out, "github.com/credosemi/zf-gnmi/cmd/mlxreg-sim")
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("build mlxreg-sim: %v: %s", err, stderr.String())
	}
	return out
}

// simBackends are the register paths the simulator-backed tests run on: mlxreg
// spawns cmd/mlxreg-sim per op; sysfs puts the same fake firmware behind the
// sysfs transport's file access, in process.
var simBackends = []string{"mlxreg", "sysfs"}

// forEachSimBackend runs fn as one subtest per simulated backend.
func forEachSimBackend(t *testing.T, fn func(t *testing.T, backend string)) {
	for _, b := range simBackends {
		t.Run(b, func(t *testing.T) { fn(t, b) })
	}
}

// simEnv isolates simulator state and configures the fake cables for both
// backends. CREDO_SIM_FAIL_FILE, if a test sets it, must be set first.
func simEnv(t *testing.T, modules string) {
	t.Helper()
	t.Setenv("CREDO_SIM_STATE", filepath.Join(t.TempDir(), "state.json"))
	t.Setenv("CREDO_SIM_MODULES", modules)
}

// stopWorkersAtCleanup gives c's workers a run context that ends with the
// test: at cleanup it cancels the context and waits for every worker to exit.
// Without it the workers outlive the test and keep running register ops (on
// the mlxreg backend, mlxreg-sim processes writing CREDO_SIM_STATE) while the
// test's temp dirs are being removed, which fails the test with "TempDir
// RemoveAll cleanup: directory not empty". Call it after the temp dirs the
// workers use are created, so this cleanup runs before theirs, and before any
// worker starts.
func stopWorkersAtCleanup(t *testing.T, c *Collector) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	c.baseCtx = ctx
	t.Cleanup(func() {
		cancel()
		c.mu.Lock()
		workers := make([]*moduleWorker, 0, len(c.workers))
		for _, w := range c.workers {
			workers = append(workers, w)
		}
		c.mu.Unlock()
		deadline := time.After(30 * time.Second)
		for _, w := range workers {
			select {
			case <-w.stopped:
			case <-deadline:
				t.Errorf("module %d worker still running 30s after cancel", w.module)
				return
			}
		}
	})
}

// simCollector builds a Collector from cfg whose transport is the named
// simulated backend. Any before hooks run after the collector is built but
// before its workers start (e.g. to record modes the workers should start in).
func simCollector(t *testing.T, backend, modules string, cfg *config.Config, st *store.Store, before ...func(*Collector)) *Collector {
	t.Helper()
	var c *Collector
	switch backend {
	case "mlxreg":
		tr := simTransport(t, modules)
		cfg.MstDev, cfg.MlxregBin = tr.mstDev, tr.bin
		c = New(cfg, st)
	case "sysfs":
		simEnv(t, modules)
		cfg.Access = "sysfs"
		c = New(cfg, st)
		c.sysfsFS = fakemodule.NewBankFromEnv(sysfsModuleRoot)
	default:
		t.Fatalf("unknown sim backend %q", backend)
	}
	stopWorkersAtCleanup(t, c)
	// Install the transport and start the workers as Run would, so the
	// workers characterize their modules and jobs can run without Run.
	if _, err := c.newTransport(); err != nil {
		t.Fatalf("newTransport: %v", err)
	}
	for _, fn := range before {
		fn(c)
	}
	c.startWorkers()
	return c
}

// newTransport builds the configured platform's transport and installs it on
// the collector, as Run would; tests call it to get the transport they then
// wrap (countingTransport) or inspect.
func (c *Collector) newTransport() (registerTransport, error) {
	if c.transport == nil {
		t, err := c.buildTransport()
		if err != nil {
			return nil, err
		}
		c.useTransport(t)
	}
	return c.transport, nil
}

// setMode sets an interface's operation_mode the way the set-mode task does,
// directly on its worker (tests only; production goes through SetModes).
func (c *Collector) setMode(iface string, mode model.OperationMode) {
	if w := c.workerFor(iface); w != nil {
		w.setMode(mode)
		return
	}
	c.state.SetMode(iface, mode)
}

// runRoutineNow runs one routine on demand over every module as a job
// (RunRoutine) and waits for it to finish, standing in for the worker's own
// cadence so a test can drive a routine and then inspect the job and the
// store. It returns the finished job.
func (c *Collector) runRoutineNow(ctx context.Context, op model.OpKind) model.Job {
	id, _, err := c.RunRoutine(ctx, op, model.OpScope{})
	if err != nil && id == 0 {
		return model.Job{}
	}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		for _, j := range c.jobsReg.Snapshot() {
			if j.ID == id && j.State.Done() {
				return j
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	return model.Job{}
}

// sweep, captureEventLogs and syncTimes are test shorthands for running the
// telemetry, event-log capture and time-sync routines through runRoutineNow.
func (c *Collector) sweep(ctx context.Context, _ bool) { c.runRoutineNow(ctx, model.OpTelemetry) }
func (c *Collector) captureEventLogs(ctx context.Context, _ bool) {
	c.runRoutineNow(ctx, model.OpEventCapture)
}
func (c *Collector) syncTimes(ctx context.Context, _ bool) { c.runRoutineNow(ctx, model.OpSyncTime) }

// simBackendTransport returns a bare transport on the named simulated backend.
func simBackendTransport(t *testing.T, backend, modules string) registerTransport {
	t.Helper()
	if backend == "sysfs" {
		simEnv(t, modules)
		return newSysfsTransport(0, sysfsModuleRoot, fakemodule.NewBankFromEnv(sysfsModuleRoot))
	}
	return simTransport(t, modules)
}

// simTransport builds the simulator, isolates its state, configures the fake
// cables, and returns a transport pointed at it.
func simTransport(t *testing.T, modules string) *mlxregTransport {
	t.Helper()
	sim := buildSim(t)
	simEnv(t, modules)
	return &mlxregTransport{
		bin:       sim,
		mstDev:    "sim0",
		i2cAddr:   mciaI2CAddr,
		chunk:     32,
		slotIndex: 0,
		opTimeout: 15 * time.Second,
	}
}

func TestSimDiscovery(t *testing.T) {
	forEachSimBackend(t, func(t *testing.T, backend string) {
		tr := simBackendTransport(t, backend, "0:CFZ8D8S2M12BA1HW,1:CFZ4D4S1M12EA1OR")
		ctx := context.Background()

		infos := map[int]cableInfo{}
		for _, m := range []int{0, 1, 2} {
			infos[m], _ = probeModule(ctx, tr, m)
		}
		if !infos[0].isCredo || infos[0].dportCount != 2 {
			t.Errorf("module 0 = %+v, want credo with 2 dports", infos[0])
		}
		if !infos[1].isCredo || infos[1].dportCount != 2 {
			t.Errorf("module 1 = %+v, want credo with 2 dports", infos[1])
		}
		if infos[2].isCredo {
			t.Errorf("module 2 = %+v, want not-credo (unpopulated)", infos[2])
		}
	})
}

func TestSimTelemetry(t *testing.T) {
	forEachSimBackend(t, func(t *testing.T, backend string) {
		tr := simBackendTransport(t, backend, "0:CFZ8D8S2M12BA1HW")
		ctx := context.Background()

		tel, err := newCDBSession(tr, 0).telemetry(ctx, false, true, 0, 3)
		if err != nil {
			t.Fatalf("telemetry: %v", err)
		}
		if !tel.LinkStatus {
			t.Fatal("LinkStatus = false, want true")
		}
		if tel.SNR == nil || *tel.SNR < 20 || *tel.SNR > 30 {
			t.Errorf("SNR = %v, want ~25", tel.SNR)
		}
		if tel.Temperature == nil || *tel.Temperature < 40 || *tel.Temperature > 50 {
			t.Errorf("Temperature = %v, want ~45", tel.Temperature)
		}
		if tel.Voltage == nil || *tel.Voltage < 3.0 || *tel.Voltage > 3.6 {
			t.Errorf("Voltage = %v, want ~3.3", tel.Voltage)
		}
		if tel.OpticalRxPowerMin == nil {
			t.Error("OpticalRxPowerMin = nil, want set for media side")
		}
		if tel.PreFecBer == nil || *tel.PreFecBer <= 0 {
			t.Errorf("PreFecBer = %v, want > 0", tel.PreFecBer)
		}
	})
}
