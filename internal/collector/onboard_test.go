package collector

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/credosemi/zf-gnmi/internal/config"
	"github.com/credosemi/zf-gnmi/internal/model"
	"github.com/credosemi/zf-gnmi/internal/persist"
	"github.com/credosemi/zf-gnmi/internal/store"
)

const onboardPN = "CFZ8D8S2M12BA1HW" // 2 dports, straight cable

// onboardSerial is the serial setCable gives it: "SN"+onboardPN, cut to the
// 16-byte CMIS field.
const onboardSerial = "SNCFZ8D8S2M12BA1"

// onboardCollector builds a managed collector over one module (swp1) on f,
// polling both sides and both targets. Its workers start on first use and
// stop at the end of the test. st, if non-nil, is restored first, as Run
// does.
func onboardCollector(t *testing.T, f *fakeTransport, st *persist.Store, managed bool) *Collector {
	t.Helper()
	c := New(&config.Config{
		Managed:          managed,
		OnboardFarEnd:    true,
		Sides:            []string{"Media", "Host"},
		Targets:          []string{"Local", "Remote"},
		ModuleRange:      "0-0",
		Concurrency:      1,
		Attempts:         1,
		OpTimeout:        5 * time.Second,
		PollInterval:     50 * time.Millisecond,
		EventLogInterval: time.Hour,
		TimeSyncInterval: time.Hour,
		ProbeInterval:    time.Hour,
		StateTTL:         time.Hour,
		JobHistory:       64,
	}, store.New())
	stopWorkersAtCleanup(t, c)
	c.useTransport(f)
	if st == nil {
		// Onboarding needs a state store (without one it is skipped).
		var err error
		if st, err = persist.Open(t.TempDir(), nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(st.Close)
	}
	c.SetPersist(st)
	c.restoreState()
	return c
}

// onboardCollectorNoStore is onboardCollector without a state store, as a
// daemon runs when state.db cannot be opened.
func onboardCollectorNoStore(t *testing.T, f *fakeTransport) *Collector {
	t.Helper()
	c := onboardCollector(t, f, nil, true)
	c.SetPersist(nil)
	return c
}

// headers is every CDB command block the fake has received, in order.
func (f *fakeTransport) headers() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]byte(nil), f.cmdHdrs...)
}

func (f *fakeTransport) setStatus(s *byte) {
	f.mu.Lock()
	f.statusOverride = s
	f.mu.Unlock()
}

func cmdID(h []byte) int { return int(h[0])<<8 | int(h[1]) }

// cmdIndexes returns the positions of the CDB commands with CMDID id.
func cmdIndexes(hdrs [][]byte, id int) []int {
	var out []int
	for i, h := range hdrs {
		if cmdID(h) == id {
			out = append(out, i)
		}
	}
	return out
}

func onboardJobs(c *Collector) []model.Job {
	var out []model.Job
	for _, j := range c.jobsReg.Snapshot() {
		if j.Kind == model.OpOnboard {
			out = append(out, j)
		}
	}
	return out
}

// waitOnboardJob waits until the collector has n onboard jobs and the newest
// is in state, and returns it.
func waitOnboardJob(t *testing.T, c *Collector, n int, state model.OpState) model.Job {
	t.Helper()
	var got model.Job
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		js := onboardJobs(c)
		if len(js) == n && js[0].State == state {
			return js[0]
		}
		if len(js) > 0 {
			got = js[0]
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no %d onboard jobs with the newest %s; newest %+v", n, state, got)
	return got
}

func onboarding(c *Collector) model.Onboarding {
	ls, _ := c.state.Get("swp1")
	return ls.Onboarding
}

// A new module is onboarded before it is collected: time sync, then a counter
// clear on every local link and every far-end link, then telemetry. The serial
// goes in the ledger and the job is an automatic onboard job.
func TestOnboardNewModule(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", onboardPN)
	st, err := persist.Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	c := onboardCollector(t, f, st, true)
	if m := c.state.Mode("swp1"); m != model.ModeStaging {
		t.Fatalf("managed default mode = %s, want staging", m)
	}
	c.worker(0)

	j := waitOnboardJob(t, c, 1, model.OpCompleted)
	if j.Origin != model.OriginAutomatic || j.Scope != "swp1" {
		t.Errorf("job origin %q scope %q, want automatic swp1", j.Origin, j.Scope)
	}
	// 0.9: one time sync per event-log link (local + remote) and 2 sides x 2
	// dports of clears at each end.
	if j.Counts.Total != 10 || j.Counts.Succeeded != 10 {
		t.Errorf("job counts %+v, want 10 planned and succeeded", j.Counts)
	}
	waitFor(t, func() bool { return len(cmdIndexes(f.headers(), cmdTelemetryV1)) > 0 })

	hdrs := f.headers()
	syncs, resets, reads := cmdIndexes(hdrs, cmdSyncTimeV1), cmdIndexes(hdrs, cmdResetCounterV1), cmdIndexes(hdrs, cmdTelemetryV1)
	if len(syncs) != 2 || len(resets) != 8 {
		t.Fatalf("time syncs %d, resets %d; want 2 and 8", len(syncs), len(resets))
	}
	if syncs[len(syncs)-1] > resets[0] || resets[len(resets)-1] > reads[0] {
		t.Errorf("order: syncs %v, resets %v, first telemetry %d; want syncs, then resets, then telemetry", syncs, resets, reads[0])
	}
	if local, remote := resetEnds(hdrs, resets); local != 4 || remote != 4 {
		t.Errorf("resets local %d, remote %d; want 4 at each end", local, remote)
	}
	if o := onboarding(c); o.State != model.OnboardDone || o.Serial != onboardSerial || o.Job != j.ID || o.Reason != "" {
		t.Errorf("link-state onboarding %+v, want done for the serial with the job", o)
	}
	if rec, ok := st.Onboarded()[onboardSerial]; !ok || rec.Interface != "swp1" || rec.PartNumber != onboardPN || rec.Canceled ||
		len(rec.FarEndsOwed) != 0 {
		t.Errorf("ledger %+v, want the serial on swp1, nothing owed", st.Onboarded())
	}
}

// resetEnds counts the counter resets at positions idx by end (cmd[8]).
func resetEnds(hdrs [][]byte, idx []int) (local, remote int) {
	for _, i := range idx {
		if hdrs[i][8] != 0 {
			remote++
		} else {
			local++
		}
	}
	return local, remote
}

// A serial already in the ledger (an earlier run) is not onboarded again: no
// job and no clear, and it is collected at once.
func TestOnboardKnownSerialSkipsOnboarding(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", onboardPN)
	st, err := persist.Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	if err := st.SetOnboarded(map[string]persist.Onboarded{onboardSerial: {Interface: "swp1", At: at, LastSeen: at}}); err != nil {
		t.Fatal(err)
	}
	c := onboardCollector(t, f, st, true)
	c.worker(0)

	waitFor(t, func() bool { return len(cmdIndexes(f.headers(), cmdTelemetryV1)) > 0 })
	if n := len(cmdIndexes(f.headers(), cmdResetCounterV1)); n != 0 {
		t.Errorf("%d counter resets on a known serial, want 0", n)
	}
	if js := onboardJobs(c); len(js) != 0 {
		t.Errorf("onboard jobs %+v on a known serial, want none", js)
	}
	if o := onboarding(c); o.State != model.OnboardDone || !o.At.Equal(at) || o.Job != 0 {
		t.Errorf("onboarding %+v, want done at the ledger's time, no job", o)
	}
}

// A different module put in the cage is onboarded in turn.
func TestOnboardSwappedModule(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", onboardPN)
	c := onboardCollector(t, f, nil, true)
	w := c.worker(0)
	waitOnboardJob(t, c, 1, model.OpCompleted)

	f.mu.Lock()
	f.mod.SetCable("CREDO", onboardPN, "OTHER")
	f.mu.Unlock()
	w.invalidate.Store(true)

	waitOnboardJob(t, c, 2, model.OpCompleted)
	if o := onboarding(c); o.State != model.OnboardDone || o.Serial != "OTHER" {
		t.Errorf("onboarding %+v, want done for the new serial", o)
	}
}

// A failed attempt is retried after a backoff, and nothing is collected until
// onboarding succeeds.
func TestOnboardRetriesUntilItSucceeds(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", onboardPN)
	bad := byte(0x03)
	f.setStatus(&bad)
	c := onboardCollector(t, f, nil, true)
	c.onboardBackoff = 20 * time.Millisecond
	c.worker(0)

	waitFor(t, func() bool {
		js := onboardJobs(c)
		return len(js) == 1 && strings.Contains(js[0].Stdout, "attempt 2 failed")
	})
	// The link state takes the failure just after the job's log does.
	waitFor(t, func() bool {
		o := onboarding(c)
		return o.State == model.OnboardRunning && strings.Contains(o.Reason, "failed")
	})
	if n := len(cmdIndexes(f.headers(), cmdTelemetryV1)); n != 0 {
		t.Errorf("%d telemetry reads before onboarding finished, want 0", n)
	}
	f.setStatus(nil)
	j := waitOnboardJob(t, c, 1, model.OpCompleted)
	if j.Counts.Failed != 0 || j.Counts.Succeeded != 10 {
		t.Errorf("job counts %+v, want only the final success", j.Counts)
	}
}

// A far end that cannot be reached (its host off, the link down) does not hold
// up onboarding: the local clock is synced, the local counters are cleared,
// the serial goes in the ledger with the far end owed, and the job completes
// with the far-end links failed. The periodic time sync keeps its slot, so it
// tries the far end's clock again.
func TestOnboardFarEndTimeSyncFailureDoesNotBlock(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", onboardPN)
	bad := byte(0x03)
	f.remoteStatus = &bad
	st, err := persist.Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	c := onboardCollector(t, f, st, true)
	c.worker(0)

	j := waitOnboardJob(t, c, 1, model.OpCompleted)
	// 0.9: the remote time sync is 1 of 10 planned links; the far end missed
	// it, so its 4 clears are owed without a try.
	if j.Counts.Total != 10 || j.Counts.Succeeded != 5 || j.Counts.Failed != 5 {
		t.Errorf("job counts %+v, want 5 succeeded, the far-end sync and its 4 clears failed", j.Counts)
	}
	if !strings.Contains(j.Detail, "far-end time sync failed") || !strings.Contains(j.Detail, "cleared when seen up") {
		t.Errorf("job detail %q, want the far-end miss and the owed clear", j.Detail)
	}
	if local, remote := resetEnds(f.headers(), cmdIndexes(f.headers(), cmdResetCounterV1)); local != 4 || remote != 0 {
		t.Errorf("resets local %d, remote %d during onboarding; want the 4 local links only", local, remote)
	}
	if rec, ok := st.Onboarded()[onboardSerial]; !ok || !slices.Equal(rec.FarEndsOwed, []int{0}) {
		t.Errorf("ledger %+v, want the serial onboarded with far end 0 owed", st.Onboarded())
	}
	if o := onboarding(c); o.State != model.OnboardDone || o.Reason != farOwedReason {
		t.Errorf("onboarding %+v, want done with the far end owed", o)
	}
	waitFor(t, func() bool { return len(cmdIndexes(f.headers(), cmdTelemetryV1)) > 0 })
	// Module 0's phased time-sync slot is now: kept, the periodic sync runs
	// right after onboarding and tries the far end again. (A clean onboarding
	// pushes it an interval out: TestOnboardNewModule sees 2 syncs only.)
	waitFor(t, func() bool {
		n := 0
		for _, h := range f.headers() {
			if reachesFarEnd(h) {
				n++
			}
		}
		return n >= 2
	})
}

// A 1.0 module has no remote-only time sync: when local + all remotes fails,
// onboarding syncs the local end alone and carries on, with the far end owed
// its clear.
func TestOnboardV2FarEndTimeSyncFallsBackToLocal(t *testing.T) {
	f := newFakeTransport()
	f.v2 = true
	f.setCable("CREDO", onboardPN)
	f.setVersions(2, 1)
	bad := byte(0x03)
	f.remoteStatus = &bad
	c := onboardCollector(t, f, nil, true)
	c.worker(0)

	j := waitOnboardJob(t, c, 1, model.OpCompleted)
	// The one set-time link succeeded at the local end; the far end's 4
	// clears are owed.
	if j.Counts.Failed != 4 || !strings.Contains(j.Detail, "far-end time sync failed") {
		t.Errorf("job %+v, want completed with the far-end miss in its detail and its clears owed", j)
	}
	var targets []byte
	for _, i := range cmdIndexes(f.headers(), cmdSetTimeV2) {
		targets = append(targets, f.headers()[i][17])
	}
	// The first two are onboarding's; a later one may be the owed far end's.
	if len(targets) < 2 || targets[0] != setTimeAllRemote || targets[1] != setTimeLocal {
		t.Errorf("set-time targets %v, want all-remotes then local", targets)
	}
	if n := len(cmdIndexes(f.headers(), cmdResetCounterV2)); n == 0 {
		t.Error("no local counter clear after the local time sync")
	}
}

// Onboarding that keeps failing gives up: the job fails, the module is
// collected anyway, and its serial goes in the ledger marked failed.
func TestOnboardGivesUp(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", onboardPN)
	bad := byte(0x03)
	f.setStatus(&bad)
	st, err := persist.Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	c := onboardCollector(t, f, st, true)
	c.onboardBackoff = 20 * time.Millisecond
	c.onboardGiveUp = 150 * time.Millisecond
	c.worker(0)

	j := waitOnboardJob(t, c, 1, model.OpFailed)
	if !strings.Contains(j.Detail, "gave up") {
		t.Errorf("job detail %q, want gave up", j.Detail)
	}
	if o := onboarding(c); o.State != model.OnboardFailed {
		t.Errorf("onboarding %+v, want failed", o)
	}
	waitFor(t, func() bool { return len(cmdIndexes(f.headers(), cmdTelemetryV1)) > 0 })
	if e, ok := st.Onboarded()[onboardSerial]; !ok || !e.Failed || !strings.Contains(e.Reason, "gave up") {
		t.Errorf("ledger entry %+v (ok %v) after giving up, want failed with the reason", e, ok)
	}
}

// Canceling the onboard job skips onboarding: the serial is recorded
// (canceled), and the module is collected as it is.
func TestOnboardCancel(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", onboardPN)
	bad := byte(0x03)
	f.setStatus(&bad)
	st, err := persist.Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	c := onboardCollector(t, f, st, true)
	c.onboardBackoff = time.Hour // waits out the backoff: the cancel must still land
	c.worker(0)

	j := waitOnboardJob(t, c, 1, model.OpRunning)
	waitFor(t, func() bool { return onboarding(c).Reason != "" })
	if !c.CancelJob(j.ID) {
		t.Fatal("cancel refused")
	}
	j = waitOnboardJob(t, c, 1, model.OpCanceled)
	if o := onboarding(c); o.State != model.OnboardSkipped || o.Reason != "canceled by operator" {
		t.Errorf("onboarding %+v, want skipped (canceled)", o)
	}
	if rec, ok := st.Onboarded()[onboardSerial]; !ok || !rec.Canceled {
		t.Errorf("ledger %+v, want the serial recorded as canceled", st.Onboarded())
	}
	waitFor(t, func() bool { return len(cmdIndexes(f.headers(), cmdTelemetryV1)) > 0 })
}

// A module first seen in provisioning stays pending, with no job and no clear,
// until its interface is promoted.
func TestOnboardWaitsForACollectingMode(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", onboardPN)
	c := onboardCollector(t, f, nil, true)
	c.state.SetMode("swp1", model.ModeProvisioning)
	w := c.worker(0)
	waitCharacterized(t, w)

	waitFor(t, func() bool { return onboarding(c).State == model.OnboardPending })
	time.Sleep(100 * time.Millisecond)
	if js := onboardJobs(c); len(js) != 0 {
		t.Errorf("onboard jobs %+v in provisioning, want none", js)
	}
	if n := len(cmdIndexes(f.headers(), cmdResetCounterV1)); n != 0 {
		t.Errorf("%d counter resets in provisioning, want 0", n)
	}
	c.setMode("swp1", model.ModeStaging)
	waitOnboardJob(t, c, 1, model.OpCompleted)
}

// Without managed mode nothing is onboarded, and never-set interfaces start in
// provisioning.
func TestUnmanagedDoesNotOnboard(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", onboardPN)
	c := onboardCollector(t, f, nil, false)
	if m := c.state.Mode("swp1"); m != model.ModeProvisioning {
		t.Fatalf("unmanaged default mode = %s, want provisioning", m)
	}
	c.setMode("swp1", model.ModeStaging)

	waitFor(t, func() bool { return len(cmdIndexes(f.headers(), cmdTelemetryV1)) > 0 })
	if n := len(cmdIndexes(f.headers(), cmdResetCounterV1)); n != 0 {
		t.Errorf("%d counter resets unmanaged, want 0", n)
	}
	if js := onboardJobs(c); len(js) != 0 {
		t.Errorf("onboard jobs %+v unmanaged, want none", js)
	}
	if o := onboarding(c); o.State != "" {
		t.Errorf("onboarding %+v unmanaged, want none", o)
	}
}

// A module seen becoming ready gets its clock synced at once, not at its
// phased slot: a switch reboot resets every module's clock. Module 2 of 4 has
// its slot half an hour out; its serial is in the ledger, so onboarding has no
// part in it.
func TestFreshModuleTimeSyncedAtOnce(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", onboardPN)
	st, err := persist.Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	at := time.Now().UTC().Add(-time.Hour)
	if err := st.SetOnboarded(map[string]persist.Onboarded{onboardSerial: {Interface: "swp3", At: at, LastSeen: at}}); err != nil {
		t.Fatal(err)
	}
	c := New(&config.Config{
		Managed:          true,
		Sides:            []string{"Media", "Host"},
		Targets:          []string{"Local"},
		ModuleRange:      "0-3",
		Concurrency:      1,
		Attempts:         1,
		OpTimeout:        5 * time.Second,
		PollInterval:     time.Hour,
		EventLogInterval: time.Hour,
		TimeSyncInterval: time.Hour,
		ProbeInterval:    time.Hour,
		StateTTL:         time.Hour,
		JobHistory:       64,
	}, store.New())
	stopWorkersAtCleanup(t, c)
	c.useTransport(f)
	c.SetPersist(st)
	c.restoreState()
	c.worker(2)

	waitFor(t, func() bool { return len(cmdIndexes(f.headers(), cmdSyncTimeV1)) > 0 })
	if js := onboardJobs(c); len(js) != 0 {
		t.Errorf("onboard jobs %+v on a known serial, want none", js)
	}
}

// A module without a serial cannot be keyed in the ledger: it is skipped, and
// collected without a clear.
func TestOnboardSkipsModuleWithoutSerial(t *testing.T) {
	f := newFakeTransport()
	f.mod.SetCable("CREDO", onboardPN, "")
	c := onboardCollector(t, f, nil, true)
	c.worker(0)

	waitFor(t, func() bool { return len(cmdIndexes(f.headers(), cmdTelemetryV1)) > 0 })
	if n := len(cmdIndexes(f.headers(), cmdResetCounterV1)); n != 0 {
		t.Errorf("%d counter resets without a serial, want 0", n)
	}
	if o := onboarding(c); o.State != model.OnboardSkipped || o.Reason != "no serial" {
		t.Errorf("onboarding %+v, want skipped (no serial)", o)
	}
}

// The ledger keeps a present serial fresh and drops one not seen for
// onboardKeep.
func TestPruneOnboarded(t *testing.T) {
	c := New(&config.Config{Managed: true}, store.New())
	now := time.Now().UTC()
	c.recordOnboarded("OLD", persist.Onboarded{LastSeen: now.Add(-onboardKeep - time.Hour)})
	c.recordOnboarded("NEW", persist.Onboarded{LastSeen: now.Add(-onboardKeep + time.Hour)})
	c.pruneOnboarded(now)
	if _, ok := c.onboardedLookup("OLD", "swp1", ""); ok {
		t.Error("a serial unseen past onboardKeep was kept")
	}
	o, ok := c.onboardedLookup("NEW", "swp1", "PN")
	if !ok || now.Sub(o.LastSeen) > time.Minute || o.Interface != "swp1" || o.PartNumber != "PN" {
		t.Errorf("lookup of a present serial %+v %v, want its last-seen and interface refreshed", o, ok)
	}
}

func TestOnboardRetryDelay(t *testing.T) {
	c := New(&config.Config{TimeSyncInterval: time.Minute}, store.New())
	c.onboardBackoff = 10 * time.Second
	for n, want := range map[int]time.Duration{1: 10 * time.Second, 2: 20 * time.Second, 3: 40 * time.Second, 4: time.Minute, 9: time.Minute} {
		if got := c.onboardRetryDelay(n); got != want {
			t.Errorf("retry delay after attempt %d = %s, want %s", n, got, want)
		}
	}
}

// D14: on an install upgraded from a version without the ledger, the module in
// place is adopted: entered in the ledger, marked adopted, with no job and no
// clear, and collected at once.
func TestOnboardAdoptsModuleInPlaceAtUpgrade(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", onboardPN)
	st, err := persist.Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	c := onboardCollector(t, f, st, true)
	c.adoptPresent = true // as restoreState sets it from a store that predates the ledger
	c.worker(0)

	waitFor(t, func() bool { return len(cmdIndexes(f.headers(), cmdTelemetryV1)) > 0 })
	if n := len(cmdIndexes(f.headers(), cmdResetCounterV1)); n != 0 {
		t.Errorf("%d counter resets on an adopted module, want 0", n)
	}
	if js := onboardJobs(c); len(js) != 0 {
		t.Errorf("onboard jobs %+v on an adopted module, want none", js)
	}
	if o := onboarding(c); o.State != model.OnboardSkipped || o.Reason != "adopted" || o.Serial != onboardSerial {
		t.Errorf("onboarding %+v, want skipped (adopted)", o)
	}
	if e, ok := st.Onboarded()[onboardSerial]; !ok || !e.Adopted || e.Interface != "swp1" {
		t.Errorf("ledger entry %+v (ok %v), want adopted on swp1", e, ok)
	}
}

// Adoption covers only the module in place at the upgrade: a module swapped in
// afterwards is onboarded.
func TestOnboardSwapAfterAdoption(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", onboardPN)
	c := onboardCollector(t, f, nil, true)
	c.adoptPresent = true
	w := c.worker(0)
	waitFor(t, func() bool { return onboarding(c).Reason == "adopted" })

	f.mu.Lock()
	f.mod.SetCable("CREDO", onboardPN, "OTHER")
	f.mu.Unlock()
	w.invalidate.Store(true)

	waitOnboardJob(t, c, 1, model.OpCompleted)
	if o := onboarding(c); o.State != model.OnboardDone || o.Serial != "OTHER" {
		t.Errorf("onboarding %+v, want done for the swapped-in serial", o)
	}
	if n := len(cmdIndexes(f.headers(), cmdResetCounterV1)); n == 0 {
		t.Error("no counter reset for the swapped-in module")
	}
}

// A cage empty at the upgrade has nothing to adopt: a module inserted later is
// new to the switch and is onboarded.
func TestOnboardModuleInsertedAfterUpgrade(t *testing.T) {
	f := newFakeTransport() // blank module: an empty cage
	c := onboardCollector(t, f, nil, true)
	c.adoptPresent = true
	w := c.worker(0)
	waitFor(t, func() bool {
		ls, _ := c.state.Get("swp1")
		return ls.Inventory.Probed && !ls.Inventory.Present
	})

	f.mu.Lock()
	f.mod.SetCable("CREDO", onboardPN, onboardSerial)
	f.mu.Unlock()
	w.invalidate.Store(true)

	waitOnboardJob(t, c, 1, model.OpCompleted)
	if o := onboarding(c); o.State != model.OnboardDone {
		t.Errorf("onboarding %+v, want done", o)
	}
}

// Adoption runs unmanaged too, so turning managed mode on later does not clear
// the modules that were in place at the upgrade. Unmanaged, the link state
// still shows no onboarding.
func TestAdoptionWhileUnmanaged(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", onboardPN)
	st, err := persist.Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	c := onboardCollector(t, f, st, false)
	c.adoptPresent = true
	c.worker(0)

	waitFor(t, func() bool { _, ok := st.Onboarded()[onboardSerial]; return ok })
	if e := st.Onboarded()[onboardSerial]; !e.Adopted {
		t.Errorf("ledger entry %+v, want adopted", e)
	}
	if o := onboarding(c); o.State != "" {
		t.Errorf("onboarding %+v unmanaged, want none", o)
	}
	if n := len(cmdIndexes(f.headers(), cmdResetCounterV1)); n != 0 {
		t.Errorf("%d counter resets, want 0", n)
	}
}

// A job that started but can no longer run (the interface left a collecting
// mode) still ends at its give-up time instead of staying running.
func TestOnboardStalledJobGivesUp(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", onboardPN)
	bad := byte(0x03)
	f.setStatus(&bad)
	c := onboardCollector(t, f, nil, true)
	c.onboardBackoff = time.Hour // the retry waits for the deadline
	c.onboardGiveUp = 300 * time.Millisecond
	c.worker(0)
	waitFor(t, func() bool { return strings.Contains(onboarding(c).Reason, "attempt 1 failed") })
	c.setMode("swp1", model.ModeProvisioning)

	j := waitOnboardJob(t, c, 1, model.OpFailed)
	if !strings.Contains(j.Detail, "does not collect") {
		t.Errorf("job detail %q, want the mode as the reason", j.Detail)
	}
	if o := onboarding(c); o.State != model.OnboardFailed {
		t.Errorf("onboarding %+v, want failed", o)
	}
}

// Onboarding clears both ends on both sides, and syncs the local end's time,
// even when the configuration collects only the remote end and one side.
func TestOnboardClearsBothEndsWhateverTheSides(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", onboardPN)
	c := onboardCollector(t, f, nil, true)
	c.cfg.Targets = []string{"Remote"}
	c.cfg.Sides = []string{"Media"}
	c.worker(0)

	j := waitOnboardJob(t, c, 1, model.OpCompleted)
	hdrs := f.headers()
	syncs, resets := cmdIndexes(hdrs, cmdSyncTimeV1), cmdIndexes(hdrs, cmdResetCounterV1)
	if len(syncs) != 2 || len(resets) != 8 {
		t.Fatalf("time syncs %d, resets %d; want 2 (local + remote) and 8 (2 dports x 2 sides x 2 ends)", len(syncs), len(resets))
	}
	if local, remote := resetEnds(hdrs, resets); local != 4 || remote != 4 {
		t.Errorf("resets local %d, remote %d; want 4 at each end", local, remote)
	}
	if j.Counts.Total != 10 || j.Counts.Succeeded != 10 {
		t.Errorf("job counts %+v, want 10 planned and succeeded", j.Counts)
	}
}

// With onboard-far-end off (the other switch of a switch-to-switch link owns
// the far end), or the remote end not polled, onboarding clears the local end
// only and owes nothing.
func TestOnboardFarEndOffClearsLocalOnly(t *testing.T) {
	for _, tc := range []struct {
		name    string
		farEnd  bool
		targets []string
	}{
		{"onboard-far-end off", false, []string{"Local", "Remote"}},
		{"remote not polled", true, []string{"Local"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeTransport()
			f.setCable("CREDO", onboardPN)
			bad := byte(0x03)
			f.remoteStatus = &bad // would leave a far end owed, were it cleared
			st, err := persist.Open(t.TempDir(), nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(st.Close)
			c := onboardCollector(t, f, st, true)
			c.cfg.OnboardFarEnd = tc.farEnd
			c.cfg.Targets = tc.targets
			c.worker(0)

			waitOnboardJob(t, c, 1, model.OpCompleted)
			waitFor(t, func() bool { return len(cmdIndexes(f.headers(), cmdTelemetryV1)) > 0 })
			if local, remote := resetEnds(f.headers(), cmdIndexes(f.headers(), cmdResetCounterV1)); local != 4 || remote != 0 {
				t.Errorf("resets local %d, remote %d; want the 4 local links only", local, remote)
			}
			if rec := st.Onboarded()[onboardSerial]; len(rec.FarEndsOwed) != 0 {
				t.Errorf("ledger %+v, want nothing owed", rec)
			}
			if o := onboarding(c); o.State != model.OnboardDone || o.Reason != "" {
				t.Errorf("onboarding %+v, want done, nothing owed", o)
			}
		})
	}
}

// A far end owed its clear is cleared the first time a telemetry pass sees it
// up: a failed try leaves it owed, and once it takes the clear the ledger and
// the link state drop it.
func TestOnboardFarEndClearedWhenSeenUp(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", onboardPN)
	bad := byte(0x03)
	f.remoteStatus = &bad
	st, err := persist.Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	c := onboardCollector(t, f, st, true)
	c.farEndGap = 20 * time.Millisecond
	c.worker(0)

	waitOnboardJob(t, c, 1, model.OpCompleted)
	// Seen up by telemetry, but still refusing: tried, still owed.
	waitFor(t, func() bool {
		_, remote := resetEnds(f.headers(), cmdIndexes(f.headers(), cmdResetCounterV1))
		return remote > 0
	})
	if rec := st.Onboarded()[onboardSerial]; !slices.Equal(rec.FarEndsOwed, []int{0}) {
		t.Fatalf("ledger %+v after a failed far-end clear, want far end 0 still owed", rec)
	}

	f.setRemoteStatus(nil)
	waitFor(t, func() bool { return len(st.Onboarded()[onboardSerial].FarEndsOwed) == 0 })
	if o := onboarding(c); o.State != model.OnboardDone || o.Reason != "" {
		t.Errorf("onboarding %+v, want done with nothing owed", o)
	}
	if js := onboardJobs(c); len(js) != 1 {
		t.Errorf("onboard jobs %+v, want the one from onboarding", js)
	}
}

// A far end still owed at a restart is cleared once seen up after it, with no
// onboarding job: the serial is already onboarded.
func TestOnboardFarEndOwedAcrossRestart(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", onboardPN)
	st, err := persist.Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	at := time.Now().UTC().Add(-time.Hour)
	if err := st.SetOnboarded(map[string]persist.Onboarded{onboardSerial: {Interface: "swp1", At: at, LastSeen: at,
		FarEndsOwed: []int{0}}}); err != nil {
		t.Fatal(err)
	}
	c := onboardCollector(t, f, st, true)
	c.worker(0)

	waitFor(t, func() bool { return len(st.Onboarded()[onboardSerial].FarEndsOwed) == 0 })
	if local, remote := resetEnds(f.headers(), cmdIndexes(f.headers(), cmdResetCounterV1)); local != 0 || remote != 4 {
		t.Errorf("resets local %d, remote %d; want the far end's 4 only", local, remote)
	}
	if js := onboardJobs(c); len(js) != 0 {
		t.Errorf("onboard jobs %+v, want none", js)
	}
}

// A serial whose interface still holds it is not pruned, however old its
// last-seen time (the check that refreshes it does not run in mode down).
func TestPruneKeepsHeldSerial(t *testing.T) {
	c := New(&config.Config{Managed: true, ModuleRange: "0-0"}, store.New())
	w := newModuleWorker(c, 0)
	w.known.Store(&cableInfo{present: true, serial: "HELD"})
	c.mu.Lock()
	c.workers[0] = w
	c.mu.Unlock()
	old := time.Now().UTC().Add(-onboardKeep - time.Hour)
	c.recordOnboarded("HELD", persist.Onboarded{Interface: w.iface, LastSeen: old})
	c.recordOnboarded("MOVED", persist.Onboarded{Interface: w.iface, LastSeen: old})
	c.pruneOnboarded(time.Now().UTC())
	c.persistMu.Lock()
	_, held := c.onboarded["HELD"]
	_, moved := c.onboarded["MOVED"]
	c.persistMu.Unlock()
	if !held {
		t.Error("a serial its interface still holds was pruned")
	}
	if moved {
		t.Error("a serial its interface no longer holds was kept")
	}
}

// Without a state store the ledger would be lost at every restart, and each
// start would clear every module again: onboarding is skipped instead, and the
// module collected as it is.
func TestOnboardSkippedWithoutStateStore(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", onboardPN)
	c := onboardCollectorNoStore(t, f)
	c.worker(0)

	waitFor(t, func() bool { return len(cmdIndexes(f.headers(), cmdTelemetryV1)) > 0 })
	if n := len(cmdIndexes(f.headers(), cmdResetCounterV1)); n != 0 {
		t.Errorf("%d counter resets without a state store, want 0", n)
	}
	if js := onboardJobs(c); len(js) != 0 {
		t.Errorf("onboard jobs %+v without a state store, want none", js)
	}
	if o := onboarding(c); o.State != model.OnboardSkipped || o.Reason != "no state store" {
		t.Errorf("onboarding %+v, want skipped (no state store)", o)
	}
}

// A give-up is final: a later start (or the module seen again) shows it failed
// and does not retry, since by then its counters are production history.
func TestOnboardGiveUpIsNotRetried(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", onboardPN)
	st, err := persist.Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	if err := st.SetOnboarded(map[string]persist.Onboarded{onboardSerial: {Interface: "swp1", At: at, LastSeen: at,
		Failed: true, Reason: "gave up after 5 attempts: busy"}}); err != nil {
		t.Fatal(err)
	}
	c := onboardCollector(t, f, st, true)
	c.worker(0)

	waitFor(t, func() bool { return len(cmdIndexes(f.headers(), cmdTelemetryV1)) > 0 })
	if n := len(cmdIndexes(f.headers(), cmdResetCounterV1)); n != 0 {
		t.Errorf("%d counter resets on a serial that gave up, want 0", n)
	}
	if js := onboardJobs(c); len(js) != 0 {
		t.Errorf("onboard jobs %+v on a serial that gave up, want none", js)
	}
	if o := onboarding(c); o.State != model.OnboardFailed || o.Reason != "gave up after 5 attempts: busy" {
		t.Errorf("onboarding %+v, want failed with the recorded reason", o)
	}
}
