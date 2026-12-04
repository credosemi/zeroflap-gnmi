package collector

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/credosemi/zf-gnmi/internal/config"
	"github.com/credosemi/zf-gnmi/internal/fakemodule"
	"github.com/credosemi/zf-gnmi/internal/fwcache"
	"github.com/credosemi/zf-gnmi/internal/fwimage"
	"github.com/credosemi/zf-gnmi/internal/model"
	"github.com/credosemi/zf-gnmi/internal/store"
)

// The firmware job end to end against the simulator: the fake module's
// firmware management (fakemodule/firmware.go) behind both simulated backends.

var (
	simPIDA = fwimage.ProductID{Major: 30, Minor: 31}
	simPIDB = fwimage.ProductID{Major: 34, Minor: 32}
)

func simImage(pid fwimage.ProductID, major, minor, build, size int) []byte {
	p := make([]byte, size)
	for i := range p {
		p[i] = byte(i * 31)
	}
	return fwimage.Build(pid, fwimage.Version{Major: major, Minor: minor, Build: build}, p)
}

// fwSim builds a one-module collector on backend with a firmware cache holding
// images, and returns it with the cached images' SHA-256s.
func fwSim(t *testing.T, backend, spec string, images ...[]byte) (*Collector, *store.Store, []string) {
	t.Helper()
	return fwSimWith(t, backend, spec, nil, images...)
}

// fwSimWith is fwSim with a hook run before the workers start (to give the
// collector a run context a test can cancel, as a shutdown does).
func fwSimWith(t *testing.T, backend, spec string, before func(*Collector), images ...[]byte) (*Collector, *store.Store, []string) {
	t.Helper()
	cfg := &config.Config{
		Sides: []string{"Media", "Host"}, Targets: []string{"Local", "Remote"}, ModuleRange: "0-0",
		Concurrency: 4, Attempts: 3, OpTimeout: 15 * time.Second, PollInterval: time.Hour,
		FirmwareConcurrency: 2, FirmwarePassword: 0x1011,
	}
	st := store.New()
	var hooks []func(*Collector)
	if before != nil {
		hooks = append(hooks, before)
	}
	c := simCollector(t, backend, "0:"+spec, cfg, st, hooks...)
	cache, err := fwcache.Open(t.TempDir(), 16<<20, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.SetFirmwareCache(cache)
	var shas []string
	for _, b := range images {
		e, err := cache.PutBytes(b, "")
		if err != nil {
			t.Fatal(err)
		}
		shas = append(shas, e.SHA256)
	}
	return c, st, shas
}

// runFirmwareNow starts a firmware job and waits for it to finish.
func (c *Collector) runFirmwareNow(t *testing.T, op model.OpKind, scope model.OpScope, req model.FirmwareRequest) model.Job {
	t.Helper()
	id, _, err := c.StartFirmware(context.Background(), op, scope, req)
	if err != nil && id == 0 {
		t.Fatalf("StartFirmware: %v", err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		for _, j := range c.jobsReg.Snapshot() {
			if j.ID == id && j.State.Done() {
				return j
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("firmware job did not finish")
	return model.Job{}
}

// jobNow returns job id's current state, or false if the registry has none.
func (c *Collector) jobNow(id int64) (model.Job, bool) {
	for _, j := range c.jobsReg.Snapshot() {
		if j.ID == id {
			return j, true
		}
	}
	return model.Job{}, false
}

// waitJob waits up to d for job id to reach a final state.
func (c *Collector) waitJob(t *testing.T, id int64, d time.Duration) (model.Job, bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if j, ok := c.jobNow(id); ok && j.State.Done() {
			return j, true
		}
		time.Sleep(10 * time.Millisecond)
	}
	j, _ := c.jobNow(id)
	return j, false
}

func localFirmware(t *testing.T, st *store.Store) model.FirmwareInfo {
	t.Helper()
	for _, s := range st.FirmwareSnapshot() {
		if s.Interface == "swp1" && s.Target == "Local" {
			return s.Firmware
		}
	}
	t.Fatal("no local firmware reading for swp1")
	return model.FirmwareInfo{}
}

// The firmware tests run on the sysfs simulator only: mlxreg (slated for
// deletion) spawns mlxreg-sim per 32-byte write, so one image takes
// about a minute there. It works; it is just not worth the test time.
func TestFirmwareUpdateRunCommit(t *testing.T) {
	{
		backend := "sysfs"
		c, st, sha := fwSim(t, backend, "CFZ8D8S2M12AA1HW@fw0.5.15", simImage(simPIDA, 0, 5, 19, 5000))
		c.setMode("swp1", model.ModeDebug)
		j := c.runFirmwareNow(t, model.OpFirmwareUpdate, model.OpScope{Interface: "swp1"},
			model.FirmwareRequest{Image: sha[0], Run: true, Commit: true})
		if j.State != model.OpCompleted {
			t.Fatalf("job %s: %s\n%s", j.State, j.Detail, j.Stdout)
		}
		if !strings.Contains(j.Stdout, "downloaded 0.5.19 (was running 0.5.15)") || !strings.Contains(j.Stdout, "committed") ||
			!strings.Contains(j.Stdout, "download 100%") {
			t.Fatalf("stdout:\n%s", j.Stdout)
		}
		fw := localFirmware(t, st)
		if fw.ImageB != "0.5.19" || fw.Operational != "b" || fw.Administrative != "b" || fw.Uncommitted() {
			t.Fatalf("firmware after update %+v", fw)
		}
	}
}

func TestFirmwareDownloadOnlyNotDisruptive(t *testing.T) {
	c, st, sha := fwSim(t, "sysfs", "CFZ8D8S2M12AA1HW@fw0.5.15", simImage(simPIDA, 0, 5, 19, 3000))
	c.setMode("swp1", model.ModeStaging)
	j := c.runFirmwareNow(t, model.OpFirmwareUpdate, model.OpScope{Interface: "swp1"}, model.FirmwareRequest{Image: sha[0]})
	if j.State != model.OpCompleted || j.Disruptive {
		t.Fatalf("download-only in staging: %s disruptive=%v\n%s", j.State, j.Disruptive, j.Stdout)
	}
	fw := localFirmware(t, st)
	if fw.ImageB != "0.5.19" || fw.Operational != "a" {
		t.Fatalf("download must touch only the inactive bank: %+v", fw)
	}

	// Running it is disruptive: blocked outside debug.
	j = c.runFirmwareNow(t, model.OpFirmwareRunImage, model.OpScope{Interface: "swp1"}, model.FirmwareRequest{})
	if j.State != model.OpBlocked || !j.Disruptive {
		t.Fatalf("run in staging: %s disruptive=%v", j.State, j.Disruptive)
	}
	// In debug, run then commit as separate jobs.
	c.setMode("swp1", model.ModeDebug)
	if j = c.runFirmwareNow(t, model.OpFirmwareRunImage, model.OpScope{Interface: "swp1"}, model.FirmwareRequest{}); j.State != model.OpCompleted {
		t.Fatalf("run: %s\n%s", j.State, j.Stdout)
	}
	if fw = localFirmware(t, st); fw.Operational != "b" || !fw.Uncommitted() {
		t.Fatalf("after run %+v", fw)
	}
	// While the running image is uncommitted, the inactive bank is the boot
	// image: neither Run nor a download is allowed until it is committed.
	j = c.runFirmwareNow(t, model.OpFirmwareRunImage, model.OpScope{Interface: "swp1"}, model.FirmwareRequest{})
	if j.State != model.OpFailed || !strings.Contains(j.Stdout+j.Detail, "not committed") {
		t.Fatalf("run while uncommitted: %s %s\n%s", j.State, j.Detail, j.Stdout)
	}
	other := simImage(simPIDA, 0, 5, 21, 3000)
	e, err := c.fwCache.PutBytes(other, "")
	if err != nil {
		t.Fatal(err)
	}
	j = c.runFirmwareNow(t, model.OpFirmwareUpdate, model.OpScope{Interface: "swp1"}, model.FirmwareRequest{Image: e.SHA256})
	if j.State != model.OpFailed || strings.Contains(j.Stdout, "download 10%") {
		t.Fatalf("download while uncommitted: %s\n%s", j.State, j.Stdout)
	}
	if fw = localFirmware(t, st); fw.ImageA != "0.5.15" || fw.Operational != "b" {
		t.Fatalf("refused jobs changed the banks: %+v", fw)
	}
	if j = c.runFirmwareNow(t, model.OpFirmwareCommit, model.OpScope{Interface: "swp1"}, model.FirmwareRequest{}); j.State != model.OpCompleted {
		t.Fatalf("commit: %s\n%s", j.State, j.Stdout)
	}
	if fw = localFirmware(t, st); fw.Uncommitted() || fw.Administrative != "b" {
		t.Fatalf("after commit %+v", fw)
	}
}

func TestFirmwareSkipsSameVersion(t *testing.T) {
	c, _, sha := fwSim(t, "sysfs", "CFZ8D8S2M12AA1HW@fw0.5.15", simImage(simPIDA, 0, 5, 15, 2000))
	c.setMode("swp1", model.ModeDebug)
	j := c.runFirmwareNow(t, model.OpFirmwareUpdate, model.OpScope{Interface: "swp1"},
		model.FirmwareRequest{Image: sha[0], Run: true, Commit: true})
	if j.State != model.OpCompleted || !strings.Contains(j.Stdout, "skipped: already running and committed 0.5.15") {
		t.Fatalf("%s\n%s", j.State, j.Stdout)
	}
	// --force downloads anyway.
	j = c.runFirmwareNow(t, model.OpFirmwareUpdate, model.OpScope{Interface: "swp1"},
		model.FirmwareRequest{Image: sha[0], Force: true})
	if j.State != model.OpCompleted || !strings.Contains(j.Stdout, "downloaded 0.5.15") {
		t.Fatalf("force: %s\n%s", j.State, j.Stdout)
	}
}

func TestFirmwareRefusals(t *testing.T) {
	cases := []struct {
		name, spec string
		img        []byte
		want       string
	}{
		{"wrong product", "CFZ8D8S2M12AA1HW@fw0.5.15", simImage(simPIDB, 0, 3, 1, 2000), "not for this product"},
		{"write fails", "CFZ8D8S2M12AA1HW@fw0.5.15@fwfailwrite", simImage(simPIDA, 0, 5, 19, 2000), "write block 1 of"},
		{"module rejects", "CFZ8D8S2M12AA1HW@fw0.5.15@fwfailcomplete", simImage(simPIDA, 0, 5, 19, 2000), "0x74"},
		{"no firmware management", "CFZ8D8S2M12AA1HW", simImage(simPIDA, 0, 5, 19, 2000), "does not support firmware update"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _, sha := fwSim(t, "sysfs", tc.spec, tc.img)
			c.setMode("swp1", model.ModeDebug)
			j := c.runFirmwareNow(t, model.OpFirmwareUpdate, model.OpScope{Interface: "swp1"},
				model.FirmwareRequest{Image: sha[0], Run: true, Commit: true})
			if j.State != model.OpFailed || !strings.Contains(j.Stdout, tc.want) {
				t.Fatalf("%s, want failure with %q\n%s", j.State, tc.want, j.Stdout)
			}
		})
	}
}

func TestFirmwareFarEnd2x(t *testing.T) {
	c, st, sha := fwSim(t, "sysfs", "CFZ8D8S2M12AB1HW@v2@fw0.3.1@pid34.32", simImage(simPIDB, 0, 2, 6, 3000))
	c.setMode("swp1", model.ModeDebug)
	j := c.runFirmwareNow(t, model.OpFirmwareUpdate, model.OpScope{Interface: "swp1"},
		model.FirmwareRequest{Image: sha[0], Run: true, Commit: true, Remote: true})
	if j.State != model.OpCompleted {
		t.Fatalf("%s: %s\n%s", j.State, j.Detail, j.Stdout)
	}
	for _, s := range st.FirmwareSnapshot() {
		switch {
		case s.Target == "Remote" && (s.Firmware.ImageB != "0.2.6" || s.Firmware.Operational != "b" || s.Firmware.Uncommitted()):
			t.Fatalf("far end after update %+v", s.Firmware)
		case s.Target == "Local" && s.Firmware.ImageB == "0.2.6":
			t.Fatalf("far-end update touched the local module %+v", s.Firmware)
		}
	}
}

// A module waiting for a firmware-concurrency slot keeps collecting: the slot
// is taken before the task reaches the module's worker, not on the worker.
func TestFirmwareSlotWaitDoesNotParkWorker(t *testing.T) {
	c, _, sha := fwSim(t, "sysfs", "CFZ8D8S2M12AA1HW@fw0.5.15", simImage(simPIDA, 0, 5, 19, 3000))
	c.setMode("swp1", model.ModeStaging)
	// Other updates hold every slot.
	for range cap(c.fwSlots) {
		c.fwSlots <- struct{}{}
	}
	fw, _, err := c.StartFirmware(context.Background(), model.OpFirmwareUpdate, model.OpScope{Interface: "swp1"},
		model.FirmwareRequest{Image: sha[0]})
	if err != nil {
		t.Fatal(err)
	}

	tel, _, err := c.RunRoutine(context.Background(), model.OpTelemetry, model.OpScope{Interface: "swp1"})
	if err != nil {
		t.Fatal(err)
	}
	if j, done := c.waitJob(t, tel, 10*time.Second); !done || j.State != model.OpCompleted {
		t.Fatalf("telemetry on swp1 while its firmware update waits for a slot: %s, done=%v (worker parked?)", j.State, done)
	}
	if j, _ := c.jobNow(fw); j.State.Done() || strings.Contains(j.Stdout, "download") {
		t.Fatalf("the firmware job ran without a slot: %s\n%s", j.State, j.Stdout)
	}

	// Free the slots: the update now runs.
	for range cap(c.fwSlots) {
		<-c.fwSlots
	}
	if j, done := c.waitJob(t, fw, 60*time.Second); !done || j.State != model.OpCompleted {
		t.Fatalf("firmware job after the slots freed: %s, done=%v\n%s", j.State, done, j.Stdout)
	}
}

// A daemon shutdown mid-download sends Abort, so the module is not left with an
// open download, even though the job's context has ended.
func TestFirmwareShutdownAbortsDownload(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, _, sha := fwSimWith(t, "sysfs", "CFZ8D8S2M12AA1HW@fw0.5.15", func(c *Collector) { c.baseCtx = ctx },
		simImage(simPIDA, 0, 5, 19, 4<<20)) // 2048 blocks: long enough to stop part-way
	c.setMode("swp1", model.ModeStaging)
	id, _, err := c.StartFirmware(context.Background(), model.OpFirmwareUpdate, model.OpScope{Interface: "swp1"},
		model.FirmwareRequest{Image: sha[0]})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		j, _ := c.jobNow(id)
		if strings.Contains(j.Stdout, "download 10%") {
			break
		}
		if j.State.Done() || time.Now().After(deadline) {
			t.Fatalf("download never reached 10%%: %s\n%s", j.State, j.Stdout)
		}
		time.Sleep(5 * time.Millisecond)
	}

	cancel() // what Run's context does on SIGTERM
	c.waitFirmwareJobs(fwStopWait)

	j, done := c.waitJob(t, id, 5*time.Second)
	if !done || j.State == model.OpCompleted {
		t.Fatalf("job after shutdown: %s, done=%v\n%s", j.State, done, j.Stdout)
	}
	if !strings.Contains(j.Stdout, "zf-gnmi stopping") || strings.Contains(j.Stdout, "abort also failed") {
		t.Fatalf("want a clean abort on shutdown:\n%s", j.Stdout)
	}
	c.sysfsFS.(*fakemodule.Bank).Inspect(0, func(m *fakemodule.Module) {
		if m.Firmware.Aborts != 1 || m.Firmware.Download != nil {
			t.Fatalf("module after shutdown: %d aborts, download open %v", m.Firmware.Aborts, m.Firmware.Download != nil)
		}
	})
}

// cumulusLowPower builds a sim whose module stays in low power after Run (as
// some do on Spectrum under Cumulus) with commit-before-reset on.
func cumulusLowPower(t *testing.T, spec string, images ...[]byte) (*Collector, *store.Store, []string) {
	t.Helper()
	w := fwLowPowerWait
	fwLowPowerWait = 100 * time.Millisecond
	t.Cleanup(func() { fwLowPowerWait = w })
	return fwSimWith(t, "sysfs", spec, func(c *Collector) { c.cfg.CumulusFirmwareCommitBeforeReset = true }, images...)
}

// The module stays in low power after Run: the job commits the new image,
// resets the module and verifies it came up on it.
func TestFirmwareLowPowerCommitThenReset(t *testing.T) {
	c, st, sha := cumulusLowPower(t, "CFZ8D8S2M12AA1HW@fw0.5.15@lpstuck", simImage(simPIDA, 0, 5, 19, 3000))
	c.setMode("swp1", model.ModeDebug)
	j := c.runFirmwareNow(t, model.OpFirmwareUpdate, model.OpScope{Interface: "swp1"},
		model.FirmwareRequest{Image: sha[0], Run: true, Commit: true})
	if j.State != model.OpCompleted || !strings.Contains(j.Stdout, "committed before a module reset") {
		t.Fatalf("%s: %s\n%s", j.State, j.Detail, j.Stdout)
	}
	if fw := localFirmware(t, st); fw.ImageB != "0.5.19" || fw.Operational != "b" || fw.Uncommitted() {
		t.Fatalf("firmware after update %+v", fw)
	}
}

// Without --commit a Run cannot complete there: the module is reset back to
// its committed image and nothing is committed.
func TestFirmwareLowPowerRunWithoutCommit(t *testing.T) {
	c, _, sha := cumulusLowPower(t, "CFZ8D8S2M12AA1HW@fw0.5.15@lpstuck", simImage(simPIDA, 0, 5, 19, 3000))
	c.setMode("swp1", model.ModeDebug)
	j := c.runFirmwareNow(t, model.OpFirmwareUpdate, model.OpScope{Interface: "swp1"},
		model.FirmwareRequest{Image: sha[0], Run: true})
	if j.State != model.OpFailed || !strings.Contains(j.Stdout, "update with --commit") {
		t.Fatalf("%s\n%s", j.State, j.Stdout)
	}
	c.sysfsFS.(*fakemodule.Bank).Inspect(0, func(m *fakemodule.Module) {
		if fw := m.Firmware; fw.Running != 0 || fw.Committed != 0 || m.Lower[3] != 0x07 {
			t.Fatalf("module after the failed run: running %d committed %d state %#x", fw.Running, fw.Committed, m.Lower[3])
		}
	})
}

// The new image does not come up after the reset: the job rolls back to the
// previous image, committed, and reports the failure.
func TestFirmwareLowPowerRollback(t *testing.T) {
	c, _, sha := cumulusLowPower(t, "CFZ8D8S2M12AA1HW@fw0.5.15@lpstuck@fwfailboot", simImage(simPIDA, 0, 5, 19, 3000))
	c.setMode("swp1", model.ModeDebug)
	j := c.runFirmwareNow(t, model.OpFirmwareUpdate, model.OpScope{Interface: "swp1"},
		model.FirmwareRequest{Image: sha[0], Run: true, Commit: true})
	if j.State != model.OpFailed || !strings.Contains(j.Stdout, "rolled back to 0.5.15") {
		t.Fatalf("%s\n%s", j.State, j.Stdout)
	}
	c.sysfsFS.(*fakemodule.Bank).Inspect(0, func(m *fakemodule.Module) {
		if fw := m.Firmware; fw.Running != 0 || fw.Committed != 0 || m.Lower[3] != 0x07 {
			t.Fatalf("module after rollback: running %d committed %d state %#x", fw.Running, fw.Committed, m.Lower[3])
		}
	})
}

func TestFirmwareRequestCheck(t *testing.T) {
	c, _, _ := fwSim(t, "sysfs", "CFZ8D8S2M12AA1HW@fw0.5.15")
	if _, _, err := c.StartFirmware(context.Background(), model.OpFirmwareUpdate, model.OpScope{Interface: "swp1"},
		model.FirmwareRequest{Image: strings.Repeat("ab", 32)}); err == nil {
		t.Fatal("an image not in the cache was accepted")
	}
	if _, _, err := c.StartFirmware(context.Background(), model.OpFirmwareUpdate, model.OpScope{Interface: "swp1"},
		model.FirmwareRequest{Image: strings.Repeat("ab", 32), Commit: true}); err == nil {
		t.Fatal("commit without run was accepted")
	}
}
