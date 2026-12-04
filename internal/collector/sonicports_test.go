package collector

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/credosemi/zf-gnmi/internal/config"
	"github.com/credosemi/zf-gnmi/internal/persist"
	"github.com/credosemi/zf-gnmi/internal/store"
)

// The SONiC post-Run port toggle against a fake
// CONFIG_DB/STATE_DB. The module itself is a simulated sysfs module, so the
// final "module reads ready" check runs for real.

type fakePortDB struct {
	mu     sync.Mutex
	list   []cfgPort
	adminS map[string]string
	fields map[string]string // "port|field" -> value; absent = not set
	writes []string          // "port=status" (admin) or "port.field=value" / "port.field-" (delete), in order
	ready  bool
	// onSet runs after each setAdmin, outside the lock (operator meddling,
	// mid-toggle inspection).
	onSet func(port, status string)
	// onField runs after each setField, outside the lock.
	onField func(port, name, val string)
}

func newFakePortDB(ports ...cfgPort) *fakePortDB {
	f := &fakePortDB{list: ports, adminS: map[string]string{}, fields: map[string]string{}, ready: true}
	for _, p := range ports {
		f.adminS[p.name] = p.admin
	}
	return f
}

func (f *fakePortDB) ports(context.Context) ([]cfgPort, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]cfgPort, len(f.list))
	for i, p := range f.list {
		p.admin = f.adminS[p.name]
		out[i] = p
	}
	return out, nil
}

func (f *fakePortDB) admin(_ context.Context, port string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.adminS[port], nil
}

func (f *fakePortDB) setAdmin(_ context.Context, port, status string) error {
	f.mu.Lock()
	f.adminS[port] = status
	f.writes = append(f.writes, port+"="+status)
	hook := f.onSet
	f.mu.Unlock()
	if hook != nil {
		hook(port, status)
	}
	return nil
}

func (f *fakePortDB) field(_ context.Context, port, name string) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.fields[port+"|"+name]
	return v, ok, nil
}

func (f *fakePortDB) setField(_ context.Context, port, name, val string) error {
	f.mu.Lock()
	f.fields[port+"|"+name] = val
	f.writes = append(f.writes, port+"."+name+"="+val)
	hook := f.onField
	f.mu.Unlock()
	if hook != nil {
		hook(port, name, val)
	}
	return nil
}

func (f *fakePortDB) delField(_ context.Context, port, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.fields, port+"|"+name)
	f.writes = append(f.writes, port+"."+name+"-")
	return nil
}

// operatorField sets a field without it counting as one of the job's writes.
func (f *fakePortDB) operatorField(port, name, val string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fields[port+"|"+name] = val
}

func (f *fakePortDB) fieldSnapshot() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]string{}
	for k, v := range f.fields {
		out[k] = v
	}
	return out
}

// operatorSet changes a port without it counting as one of the job's writes.
func (f *fakePortDB) operatorSet(port, status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.adminS[port] = status
}

func (f *fakePortDB) moduleStatus(context.Context, string) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ready {
		return "ModuleReady", "READY", nil
	}
	return "ModuleLowPwr", "READY", nil
}

func (f *fakePortDB) snapshot() (map[string]string, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a := map[string]string{}
	for k, v := range f.adminS {
		a[k] = v
	}
	return a, append([]string(nil), f.writes...)
}

// Module 0's cage is PORT index 1 (base 1): Ethernet0 and Ethernet2 (a
// breakout), with Ethernet2 admin down by the operator. Ethernet8 is the next
// cage and must never be touched.
func labPorts() *fakePortDB {
	return newFakePortDB(
		cfgPort{name: "Ethernet2", index: 1, subport: 2, admin: "down"},
		cfgPort{name: "Ethernet0", index: 1, subport: 1, admin: "up"},
		cfgPort{name: "Ethernet8", index: 2, subport: 0, admin: "up"},
	)
}

func shortSonicTimings(t *testing.T) {
	t.Helper()
	s, r, p, d := fwToggleSettle, fwSonicReadyTimeout, fwSonicReadyPoll, fwDOMSettle
	fwToggleSettle, fwSonicReadyTimeout, fwSonicReadyPoll, fwDOMSettle = 10*time.Millisecond, 300*time.Millisecond, 10*time.Millisecond, time.Millisecond
	t.Cleanup(func() { fwToggleSettle, fwSonicReadyTimeout, fwSonicReadyPoll, fwDOMSettle = s, r, p, d })
}

// toggleSim returns a one-module sim collector using db for SONiC ports, with
// a state store, and a pipeline on module 0.
func toggleSim(t *testing.T, db sonicPortDB, toggle bool) (*Collector, *fwPipeline) {
	t.Helper()
	shortSonicTimings(t)
	cfg := &config.Config{
		Sides: []string{"Media", "Host"}, Targets: []string{"Local", "Remote"}, ModuleRange: "0-0",
		Concurrency: 4, Attempts: 3, OpTimeout: 15 * time.Second, PollInterval: time.Hour,
		SonicFirmwarePortToggle: toggle,
	}
	c := simCollector(t, "sysfs", "0:CFZ8D8S2M12AA1HW", cfg, store.New(), func(c *Collector) {
		c.sonicPorts = db
	})
	ps, err := persist.Open(t.TempDir(), c.log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ps.Close)
	c.persist = ps
	w := c.workers[0]
	if w == nil {
		t.Fatal("no worker for module 0")
	}
	return c, &fwPipeline{c: c, id: 1, w: w, sess: newModuleSession(c.transport, 0, cableInfo{})}
}

func TestSonicToggleUpPortsOnly(t *testing.T) {
	db := labPorts()
	var midToggle map[string]persist.PortRestore
	c, p := toggleSim(t, db, true)
	db.onSet = func(port, status string) {
		if status == "down" {
			midToggle = c.persist.PortRestores()
		}
	}
	if err := c.sonicRecover(context.Background(), p); err != nil {
		t.Fatalf("sonicRecover: %v", err)
	}
	admin, writes := db.snapshot()
	if strings.Join(writes, " ") != "Ethernet0=down Ethernet0=up" {
		t.Fatalf("writes %v, want only Ethernet0 toggled", writes)
	}
	if admin["Ethernet2"] != "down" || admin["Ethernet8"] != "up" || admin["Ethernet0"] != "up" {
		t.Fatalf("admin after toggle %v", admin)
	}
	if r, ok := midToggle["Ethernet0"]; !ok || r.Was != "up" || r.SetTo != "down" || len(midToggle) != 1 {
		t.Fatalf("restore record while down %+v, want Ethernet0 up->down only", midToggle)
	}
	if left := c.persist.PortRestores(); len(left) != 0 {
		t.Fatalf("restore records left after toggle: %v", left)
	}
}

// An operator who changes a port while it is down wins: the job does not put
// it back over their change.
func TestSonicToggleOperatorChangeWins(t *testing.T) {
	db := newFakePortDB(
		cfgPort{name: "Ethernet0", index: 1, subport: 1, admin: "up"},
		cfgPort{name: "Ethernet2", index: 1, subport: 2, admin: "up"},
	)
	c, p := toggleSim(t, db, true)
	db.onSet = func(port, status string) {
		if port == "Ethernet2" && status == "down" {
			db.operatorSet("Ethernet2", "up") // operator brings it back by hand
		}
	}
	if err := c.sonicRecover(context.Background(), p); err != nil {
		t.Fatalf("sonicRecover: %v", err)
	}
	_, writes := db.snapshot()
	got := strings.Join(writes, " ")
	if strings.Count(got, "Ethernet2=") != 1 || !strings.Contains(got, "Ethernet0=up") {
		t.Fatalf("writes %q: Ethernet2 must be written once (down), Ethernet0 restored", got)
	}
	if left := c.persist.PortRestores(); len(left) != 0 {
		t.Fatalf("records left: %v", left)
	}
}

func TestSonicToggleAllPortsDown(t *testing.T) {
	db := newFakePortDB(cfgPort{name: "Ethernet0", index: 1, subport: 0, admin: "down"})
	c, p := toggleSim(t, db, true)
	err := c.sonicRecover(context.Background(), p)
	if err == nil || !strings.Contains(err.Error(), "admin down") {
		t.Fatalf("want admin-down error, got %v", err)
	}
	if _, writes := db.snapshot(); len(writes) != 0 {
		t.Fatalf("writes %v, want none", writes)
	}
}

func TestSonicToggleOff(t *testing.T) {
	db := labPorts()
	c, p := toggleSim(t, db, false)
	err := c.sonicRecover(context.Background(), p)
	if err == nil || !strings.Contains(err.Error(), "sonic-firmware-port-toggle is off") {
		t.Fatalf("want toggle-off error, got %v", err)
	}
	if _, writes := db.snapshot(); len(writes) != 0 {
		t.Fatalf("writes %v, want none", writes)
	}
}

// xcvrd never reports the module ready: the job fails (no commit follows), but
// the ports are back up and no record is left.
func TestSonicToggleNotReadyStillRestores(t *testing.T) {
	db := labPorts()
	db.ready = false
	c, p := toggleSim(t, db, true)
	err := c.sonicRecover(context.Background(), p)
	if err == nil || !strings.Contains(err.Error(), "did not have the module ready") {
		t.Fatalf("want readiness timeout, got %v", err)
	}
	if admin, _ := db.snapshot(); admin["Ethernet0"] != "up" {
		t.Fatalf("Ethernet0 %q after failed wait, want up", admin["Ethernet0"])
	}
	if left := c.persist.PortRestores(); len(left) != 0 {
		t.Fatalf("records left: %v", left)
	}
}

func TestCagePortsUnknownModule(t *testing.T) {
	c, _ := toggleSim(t, labPorts(), true)
	if _, err := c.cagePorts(context.Background(), 7); err == nil || !strings.Contains(err.Error(), "index 8") {
		t.Fatalf("want no-port error for index 8, got %v", err)
	}
	ps, err := c.cagePorts(context.Background(), 0)
	if err != nil || len(ps) != 2 || ps[0].name != "Ethernet0" || ps[1].name != "Ethernet2" {
		t.Fatalf("cage 0 ports %+v (%v), want Ethernet0, Ethernet2 by subport", ps, err)
	}
}

// A daemon that stopped mid-toggle left records: startup puts back the ports
// still reading what the job set, leaves the rest, and clears every record.
func TestApplyPendingPortRestores(t *testing.T) {
	db := newFakePortDB(
		cfgPort{name: "Ethernet0", index: 1, admin: "down"}, // left down by the job
		cfgPort{name: "Ethernet8", index: 2, admin: "up"},   // operator already fixed it
	)
	c, _ := toggleSim(t, db, true)
	now := time.Now().UTC()
	if err := c.persist.SetPortRestores(map[string]persist.PortRestore{
		"Ethernet0": {Was: "up", SetTo: "down", Module: 0, Job: 3, At: now},
		"Ethernet8": {Was: "up", SetTo: "down", Module: 1, Job: 3, At: now},
	}); err != nil {
		t.Fatal(err)
	}
	c.applyPendingPortRestores(context.Background())
	admin, writes := db.snapshot()
	if strings.Join(writes, " ") != "Ethernet0=up" || admin["Ethernet0"] != "up" || admin["Ethernet8"] != "up" {
		t.Fatalf("writes %v admin %v, want only Ethernet0 restored", writes, admin)
	}
	if left := c.persist.PortRestores(); len(left) != 0 {
		t.Fatalf("records left: %v", left)
	}
}

// DOM polling is paused on every port of the module's cage, recorded first,
// and put back as it was: deleted where it was absent, re-set where it had a
// value. A port the operator already disabled, and the next cage, are left
// alone.
func TestSonicPauseDOMPolling(t *testing.T) {
	db := newFakePortDB(
		cfgPort{name: "Ethernet0", index: 1, subport: 1, admin: "up"},
		cfgPort{name: "Ethernet2", index: 1, subport: 2, admin: "up"},
		cfgPort{name: "Ethernet4", index: 1, subport: 3, admin: "up"},
		cfgPort{name: "Ethernet8", index: 2, subport: 0, admin: "up"},
	)
	db.operatorField("Ethernet2", "dom_polling", "enabled")
	db.operatorField("Ethernet4", "dom_polling", "disabled") // the operator's own
	c, p := toggleSim(t, db, true)
	var midPause map[string]persist.PortRestore
	db.onField = func(_, _, val string) {
		if val == "disabled" {
			midPause = c.persist.PortRestores()
		}
	}

	resume, err := c.pauseDOMPolling(context.Background(), p)
	if err != nil {
		t.Fatalf("pauseDOMPolling: %v", err)
	}
	f := db.fieldSnapshot()
	if f["Ethernet0|dom_polling"] != "disabled" || f["Ethernet2|dom_polling"] != "disabled" || f["Ethernet4|dom_polling"] != "disabled" {
		t.Fatalf("fields while paused %v", f)
	}
	if _, ok := f["Ethernet8|dom_polling"]; ok {
		t.Fatal("the next cage's port was touched")
	}
	if len(midPause) != 2 || midPause["Ethernet0|dom_polling"].Was != "" || midPause["Ethernet2|dom_polling"].Was != "enabled" {
		t.Fatalf("records while paused %+v, want Ethernet0 (absent) and Ethernet2 (enabled)", midPause)
	}

	resume()
	f = db.fieldSnapshot()
	if _, ok := f["Ethernet0|dom_polling"]; ok || f["Ethernet2|dom_polling"] != "enabled" || f["Ethernet4|dom_polling"] != "disabled" {
		t.Fatalf("fields after resume %v", f)
	}
	if _, writes := db.snapshot(); strings.Contains(strings.Join(writes, " "), "Ethernet4") {
		t.Fatalf("writes %v touched the operator's Ethernet4", writes)
	}
	if left := c.persist.PortRestores(); len(left) != 0 {
		t.Fatalf("records left after resume: %v", left)
	}
}

// An operator who changes dom_polling while the job holds it wins.
func TestSonicPauseDOMOperatorChangeWins(t *testing.T) {
	db := newFakePortDB(cfgPort{name: "Ethernet0", index: 1, subport: 1, admin: "up"})
	c, p := toggleSim(t, db, true)
	resume, err := c.pauseDOMPolling(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	db.operatorField("Ethernet0", "dom_polling", "enabled")
	resume()
	if f := db.fieldSnapshot(); f["Ethernet0|dom_polling"] != "enabled" {
		t.Fatalf("dom_polling %q, want the operator's enabled", f["Ethernet0|dom_polling"])
	}
	if left := c.persist.PortRestores(); len(left) != 0 {
		t.Fatalf("records left: %v", left)
	}
}

// A daemon that stopped mid-download left a dom_polling record beside an
// admin_status one: startup puts both back.
func TestApplyPendingDOMRestore(t *testing.T) {
	db := newFakePortDB(cfgPort{name: "Ethernet0", index: 1, admin: "down"})
	db.operatorField("Ethernet0", "dom_polling", "disabled") // left by the job
	c, _ := toggleSim(t, db, true)
	now := time.Now().UTC()
	if err := c.persist.SetPortRestores(map[string]persist.PortRestore{
		"Ethernet0":             {Was: "up", SetTo: "down", Job: 3, At: now},
		"Ethernet0|dom_polling": {Field: "dom_polling", Was: "", SetTo: "disabled", Job: 3, At: now},
	}); err != nil {
		t.Fatal(err)
	}
	c.applyPendingPortRestores(context.Background())
	admin, _ := db.snapshot()
	if _, ok := db.fieldSnapshot()["Ethernet0|dom_polling"]; ok || admin["Ethernet0"] != "up" {
		t.Fatalf("after startup restore: admin %v fields %v", admin, db.fieldSnapshot())
	}
	if left := c.persist.PortRestores(); len(left) != 0 {
		t.Fatalf("records left: %v", left)
	}
}
