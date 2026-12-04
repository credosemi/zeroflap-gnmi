package collector

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/credosemi/zf-gnmi/internal/config"
)

// eosInventoryJSON is shaped like `show inventory | json` on a DCS-7060X6-64PE:
// slot 3 is empty (omitted), slot 4 holds a non-Credo optic, slot 5 is empty and
// listed blank, and the two SFP slots are listed empty as "Not Present" (65, as
// the text form shows on that switch) and with no fields at all (66).
const eosInventoryJSON = `{
  "systemInformation": {"name": "DCS-7060X6-64PE"},
  "xcvrSlots": {
    "1": {"mfgName": "Credo", "modelName": "CFZ8D8S2M12AA1HW", "serialNum": "CO8BA54800336", "hardwareRev": "A1"},
    "2": {"mfgName": "Credo  ", "modelName": "CFZ8D8S2M12AA1HW", "serialNum": " CO8BA54800329 "},
    "4": {"mfgName": "Arista Networks", "modelName": "OSFP-400G-DR4", "serialNum": "XYZ"},
    "5": {"mfgName": "", "modelName": "", "serialNum": ""},
    "65": {"mfgName": "Not Present", "modelName": "", "serialNum": ""},
    "66": {}
  }
}`

// countingInventory returns a source whose CLI run is counted and returns out
// (or err).
func countingInventory(out string, err error) (*eosInventoryIdentity, *int, *time.Time) {
	runs := 0
	now := time.Unix(1000, 0)
	s := &eosInventoryIdentity{
		run: func(context.Context) ([]byte, error) {
			runs++
			return []byte(out), err
		},
		maxAge: 15 * time.Second,
		now:    func() time.Time { return now },
	}
	return s, &runs, &now
}

func TestEOSInventoryIdentity(t *testing.T) {
	s, _, _ := countingInventory(eosInventoryJSON, nil)
	// Module 1's padding is trimmed; module 2 (slot 3, not listed) is an empty
	// cage, as are module 4 (blank), 64 ("Not Present") and 65 (no fields).
	for _, tc := range []struct {
		module               int
		present, credo       bool
		vendor, part, serial string
	}{
		{0, true, true, "Credo", "CFZ8D8S2M12AA1HW", "CO8BA54800336"},
		{1, true, true, "Credo", "CFZ8D8S2M12AA1HW", "CO8BA54800329"},
		{2, false, false, "", "", ""},
		{3, true, false, "Arista Networks", "OSFP-400G-DR4", "XYZ"},
		{4, false, false, "", "", ""},
		{64, false, false, "", "", ""},
		{65, false, false, "", "", ""},
	} {
		info, err := s.identity(context.Background(), nil, tc.module)
		if err != nil {
			t.Fatalf("module %d: %v", tc.module, err)
		}
		if info.present != tc.present || info.isCredo != tc.credo || info.vendor != tc.vendor ||
			info.partNumber != tc.part || info.serial != tc.serial {
			t.Errorf("module %d: got %+v, want present=%v credo=%v %q %q %q",
				tc.module, info, tc.present, tc.credo, tc.vendor, tc.part, tc.serial)
		}
	}
}

func TestEOSInventorySharedAndRefreshed(t *testing.T) {
	s, runs, now := countingInventory(eosInventoryJSON, nil)
	var wg sync.WaitGroup
	for m := 0; m < 64; m++ {
		wg.Add(1)
		go func(m int) {
			defer wg.Done()
			_, _ = s.identity(context.Background(), nil, m)
		}(m)
	}
	wg.Wait()
	if *runs != 1 {
		t.Fatalf("64 workers within maxAge: %d CLI runs, want 1", *runs)
	}
	*now = now.Add(14 * time.Second)
	_, _ = s.identity(context.Background(), nil, 0)
	if *runs != 1 {
		t.Fatalf("within maxAge: %d CLI runs, want 1", *runs)
	}
	*now = now.Add(2 * time.Second)
	_, _ = s.identity(context.Background(), nil, 0)
	if *runs != 2 {
		t.Fatalf("after maxAge: %d CLI runs, want 2", *runs)
	}
}

func TestEOSInventoryFailure(t *testing.T) {
	s, runs, now := countingInventory("", errors.New("exec: FastCli: not found"))
	_, err := s.identity(context.Background(), nil, 0)
	var te *transportError
	if !errors.As(err, &te) {
		t.Fatalf("CLI failure: got %v, want a transportError (held like a failed register read)", err)
	}
	_, _ = s.identity(context.Background(), nil, 1)
	if *runs != 1 {
		t.Fatalf("failure reused within readErrHold: %d CLI runs, want 1", *runs)
	}
	*now = now.Add(readErrHold)
	_, _ = s.identity(context.Background(), nil, 1)
	if *runs != 2 {
		t.Fatalf("after readErrHold: %d CLI runs, want 2", *runs)
	}

	bad, _, _ := countingInventory("not json", nil)
	if _, err := bad.identity(context.Background(), nil, 0); !errors.As(err, &te) {
		t.Fatalf("unparseable output: got %v, want a transportError", err)
	}
}

func TestEOSInventoryLinecardKey(t *testing.T) {
	s := &eosInventoryIdentity{linecard: "3"}
	if got := s.slotKey(15); got != "3/16" {
		t.Fatalf("linecard slot key: got %q, want 3/16", got)
	}
	if got := (&eosInventoryIdentity{}).slotKey(15); got != "16" {
		t.Fatalf("fixed-system slot key: got %q, want 16", got)
	}
}

func TestIdentitySourceByPlatform(t *testing.T) {
	if got := newIdentitySource(&config.Config{Platform: "eos", ProbeInterval: 30 * time.Second}, nil).name(); got != "eos-inventory" {
		t.Errorf("eos: %s, want eos-inventory", got)
	}
	if got := newIdentitySource(&config.Config{Platform: "sonic"}, nil).name(); got != "sonic-statedb" {
		t.Errorf("sonic: %s, want sonic-statedb", got)
	}
	if got := newIdentitySource(&config.Config{Platform: "cumulus"}, nil).name(); got != "register" {
		t.Errorf("cumulus: %s, want register", got)
	}
	if got := (cablePolicy{}).source().name(); got != "register" {
		t.Errorf("unset policy source: %s, want register", got)
	}
}

func TestEOSInventoryDrivesCheck(t *testing.T) {
	s, _, _ := countingInventory(eosInventoryJSON, nil)
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12AA1HW")
	p := cablePolicy{now: time.Now, stateTTL: time.Minute, ident: s}
	e, read, _, err := p.check(context.Background(), f, 0, cableEntry{}, noTx)
	if err != nil || !read {
		t.Fatalf("check: read=%v err=%v", read, err)
	}
	if e.info.serial != "CO8BA54800336" || !e.info.present || !e.info.isCredo {
		t.Fatalf("identity not from the inventory: %+v", e.info)
	}
}

func TestPortMap(t *testing.T) {
	for _, tc := range []struct {
		platform, name string
		id             int
	}{{"cumulus", "swp1", 0}, {"cumulus", "swp64", 63}, {"eos", "Ethernet17", 16}} {
		c := &Collector{cfg: &config.Config{Platform: tc.platform, ModuleRange: "0-63"}}
		if id, ok := c.PortID(tc.name); !ok || id != tc.id {
			t.Errorf("%s PortID(%s) = %d, %v; want %d", tc.platform, tc.name, id, ok, tc.id)
		}
		if name, ok := c.Interface(tc.id); !ok || name != tc.name {
			t.Errorf("%s Interface(%d) = %q, %v; want %s", tc.platform, tc.id, name, ok, tc.name)
		}
	}
	c := &Collector{cfg: &config.Config{Platform: "cumulus", ModuleRange: "0-3"}}
	if _, ok := c.PortID("swp5"); ok {
		t.Error("swp5 outside module range 0-3 has a port_id")
	}
	if _, ok := c.Interface(4); ok {
		t.Error("port_id 4 outside module range 0-3 resolves")
	}
}

func TestEOSInventoryCancelledCallers(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	runs := 0
	s := &eosInventoryIdentity{
		run: func(context.Context) ([]byte, error) {
			runs++
			close(started)
			<-release
			return []byte(eosInventoryJSON), nil
		},
		maxAge: 15 * time.Second,
		now:    time.Now,
	}

	// The caller that starts the read is cancelled while the CLI runs: it
	// returns at once, and the read carries on for everyone else.
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderErr := make(chan error, 1)
	go func() {
		_, err := s.identity(leaderCtx, nil, 0)
		leaderErr <- err
	}()
	<-started

	waiterCtx, cancelWaiter := context.WithCancel(context.Background())
	waiterErr := make(chan error, 1)
	go func() {
		_, err := s.identity(waiterCtx, nil, 0)
		waiterErr <- err
	}()
	other := make(chan cableInfo, 1)
	go func() {
		info, _ := s.identity(context.Background(), nil, 0)
		other <- info
	}()

	cancelLeader()
	cancelWaiter()
	for name, ch := range map[string]chan error{"leader": leaderErr, "waiter": waiterErr} {
		select {
		case err := <-ch:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled %s: got %v, want context.Canceled", name, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("cancelled %s still blocked on the CLI", name)
		}
	}

	close(release)
	if info := <-other; info.serial != "CO8BA54800336" {
		t.Fatalf("uncancelled caller: got %+v, want the inventory read", info)
	}
	if _, err := s.identity(context.Background(), nil, 1); err != nil {
		t.Fatalf("after the read: %v", err)
	}
	if runs != 1 {
		t.Fatalf("%d CLI runs, want 1 (the cancelled leader's read is shared and cached)", runs)
	}
}

// countTx is a tx that runs fn and counts how often a bus transaction was
// taken.
func countTx(n *int) func(context.Context, func() error) error {
	return func(_ context.Context, fn func() error) error {
		*n++
		return fn()
	}
}

func TestEOSCheckTakesSlotOnlyForStateReads(t *testing.T) {
	s, _, _ := countingInventory(eosInventoryJSON, nil)
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12AA1HW") // seeds a ready module state
	p := cablePolicy{now: time.Now, identityTTL: time.Hour, stateTTL: time.Hour, ident: s}
	txs := 0

	// New cable: its state is read from the registers, inside one transaction.
	e, read, fresh, err := p.check(context.Background(), f, 0, cableEntry{}, countTx(&txs))
	if err != nil || !read || !fresh || txs != 1 {
		t.Fatalf("new cable: read=%v fresh=%v err=%v txs=%d; want a fresh read in 1 transaction", read, fresh, err, txs)
	}

	// Same cable re-checked: identity from the inventory, cached state reused,
	// no transaction.
	e.stale = true
	e2, read, fresh, err := p.check(context.Background(), f, 0, e, countTx(&txs))
	if err != nil || !read || fresh || txs != 1 {
		t.Fatalf("same cable: read=%v fresh=%v err=%v txs=%d; want a re-read with no new transaction", read, fresh, err, txs)
	}
	if e2.info.serial != "CO8BA54800336" || !e2.info.ready() {
		t.Fatalf("same cable: %+v, want the cached ready state with the inventory serial", e2.info)
	}

	// Empty cage (slot 3 not listed): nothing to read, no transaction.
	e3, _, _, err := p.check(context.Background(), f, 2, cableEntry{}, countTx(&txs))
	if err != nil || e3.info.present || txs != 1 {
		t.Fatalf("empty cage: present=%v err=%v txs=%d; want absent with no new transaction", e3.info.present, err, txs)
	}

	// Inventory failure: held like a failed register read, no transaction.
	bad, _, _ := countingInventory("", errors.New("FastCli: timeout"))
	pb := p
	pb.ident = bad
	e4, read, _, err := pb.check(context.Background(), f, 0, cableEntry{}, countTx(&txs))
	if err == nil || !read || e4.err == nil || txs != 1 {
		t.Fatalf("inventory failure: read=%v err=%v held=%v txs=%d; want a held error with no transaction", read, err, e4.err, txs)
	}
}

func TestRegisterCheckReadsIdentityInTx(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12AA1HW")
	p := cablePolicy{now: time.Now, identityTTL: time.Hour, stateTTL: time.Hour}
	txs := 0
	e, _, _, err := p.check(context.Background(), f, 0, cableEntry{}, countTx(&txs))
	if err != nil || txs != 1 {
		t.Fatalf("first check: err=%v txs=%d, want 1", err, txs)
	}
	e.stale = true
	if _, _, _, err := p.check(context.Background(), f, 0, e, countTx(&txs)); err != nil || txs != 2 {
		t.Fatalf("re-check: err=%v txs=%d; want the register identity read in a transaction (2)", err, txs)
	}
}
