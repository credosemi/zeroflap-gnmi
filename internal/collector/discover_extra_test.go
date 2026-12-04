package collector

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/credosemi/zf-gnmi/internal/model"
)

// Discovery and caching decide which modules get polled; these tests probe the
// parsing edge cases and the cache's correctness under failure.

func TestParseModuleRangeReversed(t *testing.T) {
	if _, err := parseModuleRange("5-3"); err == nil {
		t.Error("parseModuleRange(\"5-3\") expected an error for start > end")
	}
}

func TestParseModuleRangeBadBounds(t *testing.T) {
	for _, in := range []string{"-5", "3-", "a-2", "2-b", "x"} {
		if _, err := parseModuleRange(in); err == nil {
			t.Errorf("parseModuleRange(%q) expected an error", in)
		}
	}
}

func TestParseDwordsRobustness(t *testing.T) {
	// Out-of-order indices, uppercase hex, gaps and surrounding noise the regex
	// must ignore; a later duplicate index overwrites an earlier one.
	text := `garbage line
dword[2] = 0xDEADBEEF
noise dword[0]: 0x00000001 noise
dword_5 | 0xffffffff
dword[0]=0x00000002
`
	got := parseDwords(text)
	if got[2] != 0xDEADBEEF || got[5] != 0xFFFFFFFF {
		t.Errorf("parseDwords = %v, missing/incorrect high indices", got)
	}
	if got[0] != 0x00000002 {
		t.Errorf("dword[0] = %#x, want 0x2 (last write wins)", got[0])
	}
	if _, ok := got[1]; ok {
		t.Errorf("dword[1] should be absent (gap), got %#x", got[1])
	}
}

func TestBytesFromDwordsGapsAndZero(t *testing.T) {
	// A missing dword must read back as zeros; a zero count yields an empty slice.
	dwords := map[int]uint32{0: 0x11223344, 2: 0xaabbccdd}
	got := bytesFromDwords(dwords, 12)
	want := []byte{0x11, 0x22, 0x33, 0x44, 0, 0, 0, 0, 0xaa, 0xbb, 0xcc, 0xdd}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("bytesFromDwords gaps = % x, want % x", got, want)
	}
	if b := bytesFromDwords(dwords, 0); len(b) != 0 {
		t.Errorf("bytesFromDwords(count=0) = % x, want empty", b)
	}
}

func TestReadCableInfoNonCredo(t *testing.T) {
	f := newFakeTransport() // no cable configured -> vendor is blank
	info, err := readCableInfo(context.Background(), f, 0)
	if err != nil {
		t.Fatalf("readCableInfo: %v", err)
	}
	if info.isCredo {
		t.Errorf("info = %+v, want not credo", info)
	}
}

func TestReadCableInfoReadErrorPropagates(t *testing.T) {
	f := newFakeTransport()
	f.readFailsLeft = 1 // the vendor read fails
	if _, err := readCableInfo(context.Background(), f, 0); err == nil {
		t.Fatal("readCableInfo should surface the transport error instead of reporting absent")
	}
}

// probeModule characterizes a module off the wire through an uncached check,
// for the decode tests below.
func probeModule(ctx context.Context, t registerTransport, module int) (cableInfo, error) {
	e, _, _, err := cablePolicy{now: time.Now}.check(ctx, t, module, cableEntry{}, noTx)
	return e.info, err
}

// noTx runs a check's wire reads directly, for tests that exercise the cache
// policy without a collector's op slots.
func noTx(_ context.Context, fn func() error) error { return fn() }

// cache is a test stand-in for one worker's cached entry under a policy.
type cache struct {
	cablePolicy
	entry cableEntry
}

func (c *cache) check(ctx context.Context, t registerTransport, module int) (cableInfo, bool, bool, error) {
	var read, fresh bool
	var err error
	c.entry, read, fresh, err = c.cablePolicy.check(ctx, t, module, c.entry, noTx)
	return c.entry.info, read, fresh, err
}

func (c *cache) invalidate() { c.entry = cableEntry{} }

func (c *cache) peek() (cableInfo, bool) {
	if !c.entry.known() {
		return cableInfo{}, false
	}
	return c.entry.info, true
}

// testClock is a manually advanced clock for cache TTL tests.
type testClock struct{ t time.Time }

func (c *testClock) now() time.Time          { return c.t }
func (c *testClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func clockedCache(identityTTL, stateTTL time.Duration) (*cache, *testClock) {
	clk := &testClock{t: time.Unix(1_700_000_000, 0)}
	return &cache{cablePolicy: cablePolicy{identityTTL: identityTTL, stateTTL: stateTTL, now: clk.now}}, clk
}

// fullReads is a full characterization's register reads: identity, the module
// state as two reads (bytes 0-3 and 85-89, skipping the latched flags), then the
// telemetry version (page 1 byte 191) and event-log revision (page 0xF9 byte 240).
const fullReads = 5

// checkReads runs one check and returns its result plus how many register reads
// it issued.
func checkReads(t *testing.T, c *cache, f *fakeTransport) (info cableInfo, read, fresh bool, err error, reads int) {
	t.Helper()
	before := f.reads
	info, read, fresh, err = c.check(context.Background(), f, 0)
	return info, read, fresh, err, f.reads - before
}

func TestCheckServesFreshIdentityFromCache(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	c, _ := clockedCache(time.Hour, time.Hour)

	if _, read, fresh, err, n := checkReads(t, c, f); err != nil || !read || !fresh || n == 0 {
		t.Fatalf("first check: read=%v fresh=%v err=%v reads=%d, want a fresh wire read", read, fresh, err, n)
	}
	if info, read, fresh, err, n := checkReads(t, c, f); err != nil || read || fresh || n != 0 || !info.ready() {
		t.Errorf("second check: read=%v fresh=%v err=%v reads=%d, want a cache hit on the ready cable", read, fresh, err, n)
	}
}

func TestCheckZeroTTLAlwaysReads(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	c, _ := clockedCache(0, 0)

	checkReads(t, c, f)
	if _, read, _, _, n := checkReads(t, c, f); !read || n == 0 {
		t.Errorf("read=%v reads=%d, want a 0 identity TTL to re-read every check", read, n)
	}
}

func TestCheckStaleIdentityReusesReadyState(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	c, clk := clockedCache(30*time.Second, time.Hour)

	checkReads(t, c, f)
	clk.advance(31 * time.Second)
	info, read, fresh, err, n := checkReads(t, c, f)
	if err != nil || !read || fresh || !info.ready() {
		t.Fatalf("read=%v fresh=%v err=%v, want identity re-read reusing the ready state", read, fresh, err)
	}
	if n != 1 {
		t.Errorf("reads = %d, want 1 (identity only; the same ready cable reuses its state)", n)
	}
}

func TestCheckRereadsStateOnSwap(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	c, clk := clockedCache(30*time.Second, time.Hour)

	checkReads(t, c, f)
	f.setCable("CREDO", "CFZ4D4S1M12EA1OR") // a different cable in the same cage
	clk.advance(31 * time.Second)
	info, _, fresh, err, n := checkReads(t, c, f)
	if err != nil || !fresh || info.partNumber != "CFZ4D4S1M12EA1OR" {
		t.Fatalf("info=%+v fresh=%v err=%v, want the swapped cable freshly characterized", info, fresh, err)
	}
	if n != fullReads {
		t.Errorf("reads = %d, want %d (identity and state)", n, fullReads)
	}
}

// TestCheckRereadsStateWhenExpired verifies an expired state TTL causes a full
// re-read of the same ready cable without it counting as fresh: its static
// data was captured when it first became ready.
func TestCheckRereadsStateWhenExpired(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	c, clk := clockedCache(30*time.Second, time.Minute)

	checkReads(t, c, f)
	clk.advance(61 * time.Second)
	if _, _, fresh, err, n := checkReads(t, c, f); err != nil || fresh || n != fullReads {
		t.Errorf("fresh=%v err=%v reads=%d, want expired state re-read in full (%d reads) but not fresh", fresh, err, n, fullReads)
	}
}

// TestCheckStaleRereadsIdentityOnly verifies a stale mark (a task's transport
// failure) forces an identity re-read inside the TTL and, for the same ready
// cable, reuses its state without a fresh capture.
func TestCheckStaleRereadsIdentityOnly(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	c, _ := clockedCache(time.Hour, time.Hour)

	checkReads(t, c, f)
	c.entry.stale = true
	if d := c.cablePolicy.due(c.entry, c.cablePolicy.now()); d > 0 {
		t.Errorf("due = %v for a stale entry, want now", d)
	}
	info, read, fresh, err, n := checkReads(t, c, f)
	if err != nil || !read || fresh || n != 1 || !info.ready() || c.entry.stale {
		t.Errorf("read=%v fresh=%v err=%v reads=%d stale=%v, want one identity read, state reused, stale cleared",
			read, fresh, err, n, c.entry.stale)
	}
}

func TestCheckNotReadyRereadsStateThenFreshWhenReady(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	f.lower[3] = 0x02 // low-power (not ready)
	c, clk := clockedCache(30*time.Second, time.Hour)

	if _, _, fresh, _, _ := checkReads(t, c, f); fresh {
		t.Error("a not-ready module must not be fresh (no static data to capture)")
	}
	f.lower[3] = 0x07 // powered up
	clk.advance(31 * time.Second)
	info, _, fresh, err, n := checkReads(t, c, f)
	if err != nil || !fresh || !info.ready() || n != fullReads {
		t.Errorf("info=%+v fresh=%v err=%v reads=%d, want the powered-up module re-read and fresh", info, fresh, err, n)
	}
}

func TestCheckCachesAbsentCage(t *testing.T) {
	f := newFakeTransport() // blank vendor -> empty cage
	c, clk := clockedCache(30*time.Second, time.Hour)

	info, _, fresh, err, _ := checkReads(t, c, f)
	if err != nil || info.present || fresh {
		t.Fatalf("info=%+v fresh=%v err=%v, want an absent, non-fresh cage", info, fresh, err)
	}
	if _, read, _, _, n := checkReads(t, c, f); read || n != 0 {
		t.Errorf("read=%v reads=%d, want the absent cage served from cache within the TTL", read, n)
	}
	clk.advance(31 * time.Second)
	if _, read, _, _, n := checkReads(t, c, f); !read || n == 0 {
		t.Errorf("read=%v reads=%d, want the cage re-checked for an insertion after the TTL", read, n)
	}
}

func TestCheckHoldsReadError(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	f.readFailsLeft = 1
	c, clk := clockedCache(30*time.Second, time.Hour)

	if _, read, _, err, _ := checkReads(t, c, f); err == nil || !read {
		t.Fatalf("read=%v err=%v, want a live read failure", read, err)
	}
	if _, read, _, err, n := checkReads(t, c, f); err == nil || read || n != 0 {
		t.Errorf("read=%v err=%v reads=%d, want the failure held without touching the bus", read, err, n)
	}
	if _, ok := c.peek(); ok {
		t.Error("peek must not report a usable entry for a held read error")
	}
	clk.advance(readErrHold + time.Second)
	if info, _, _, err, _ := checkReads(t, c, f); err != nil || !info.ready() {
		t.Errorf("info=%+v err=%v, want a retry after the hold to succeed", info, err)
	}
}

func TestCheckRecoveryAfterReadErrorReusesState(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	c, clk := clockedCache(30*time.Second, time.Hour)

	checkReads(t, c, f) // characterized and ready
	clk.advance(31 * time.Second)
	f.readFailsLeft = 1
	if _, _, _, err, _ := checkReads(t, c, f); err == nil {
		t.Fatal("want the identity re-read to fail")
	}
	clk.advance(readErrHold + time.Second)
	info, _, fresh, err, n := checkReads(t, c, f)
	if err != nil || !info.ready() {
		t.Fatalf("info=%+v err=%v, want the recovered cable ready", info, err)
	}
	if fresh || n != 1 {
		t.Errorf("fresh=%v reads=%d, want the same cable to reuse its state (not fresh, identity read only)", fresh, n)
	}
}

func TestCheckCanceledReadIsNotHeld(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	c, _ := clockedCache(30*time.Second, time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, _, err := c.check(ctx, f, 0); err == nil {
		t.Fatal("check with a canceled ctx should fail")
	}
	if info, read, _, err, _ := checkReads(t, c, f); err != nil || !read || !info.ready() {
		t.Errorf("info=%+v read=%v err=%v, want a read cut short by ctx not to be held", info, read, err)
	}
}

func TestCheckInvalidateForcesReread(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	c, _ := clockedCache(time.Hour, time.Hour)

	checkReads(t, c, f)
	c.invalidate()
	if _, read, fresh, _, n := checkReads(t, c, f); !read || !fresh || n != fullReads {
		t.Errorf("read=%v fresh=%v reads=%d, want a full fresh re-read after invalidate", read, fresh, n)
	}
}

func TestCheckConcurrentModules(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	p := cablePolicy{identityTTL: time.Hour, stateTTL: time.Hour, now: time.Now}

	var wg sync.WaitGroup
	infos := make([]cableInfo, 4)
	for m := range infos {
		wg.Add(1)
		go func(m int) {
			defer wg.Done()
			e, _, _, _ := p.check(context.Background(), f, m, cableEntry{}, noTx)
			infos[m] = e.info
		}(m)
	}
	wg.Wait()
	for m, info := range infos {
		if !info.isCredo || info.dportCount != 2 {
			t.Errorf("module %d = %+v, want credo with 2 dports", m, info)
		}
	}
}

func TestProbeModulePresentCredoReady(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW") // seeds Ready state + optical-smf + 400GBASE-DR4
	info, err := probeModule(context.Background(), f, 0)
	if err != nil {
		t.Fatalf("probeModule: %v", err)
	}
	if !info.present || !info.isCredo || !info.ready() {
		t.Errorf("info = %+v, want present credo ready", info)
	}
	if info.state != model.ModuleReady {
		t.Errorf("state = %q, want ready", info.state)
	}
	if info.cableType != "optical-smf" {
		t.Errorf("cableType = %q, want optical-smf", info.cableType)
	}
	if info.formFactor != "osfp" {
		t.Errorf("formFactor = %q, want osfp", info.formFactor)
	}
	if info.mediaIface != "400GBASE-DR4" {
		t.Errorf("mediaIface = %q, want 400GBASE-DR4", info.mediaIface)
	}
	if info.serial != "SNCFZ8D8S2M12BA1" {
		t.Errorf("serial = %q, want SNCFZ8D8S2M12BA1", info.serial)
	}
	if info.dportCount != 2 {
		t.Errorf("dportCount = %d, want 2", info.dportCount)
	}
	// Straight cable (byte 88 = 0x22, host==media): one far-end module, both
	// datapaths mapping to it.
	if info.remoteCount != 1 {
		t.Errorf("remoteCount = %d, want 1 (straight)", info.remoteCount)
	}
	if info.dportsPerModule != 2 {
		t.Errorf("dportsPerModule = %d, want 2", info.dportsPerModule)
	}
}

// TestProbeModuleBreakout confirms a 1:2 breakout cable (App1 host=4/media=2
// lanes across 4 datapaths) resolves to two far-end modules with two datapaths
// each, so remote event-log / time-sync ops address each far end once.
func TestProbeModuleBreakout(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	f.lower[88] = 0x42 // App1 lane count: host=4, media=2 -> 1:2 breakout
	f.lower[89] = 0x55 // App1 host-lane assignment: 4 set bits = 4 datapaths
	info, err := probeModule(context.Background(), f, 0)
	if err != nil {
		t.Fatalf("probeModule: %v", err)
	}
	if info.dportCount != 4 {
		t.Errorf("dportCount = %d, want 4", info.dportCount)
	}
	if info.remoteCount != 2 {
		t.Errorf("remoteCount = %d, want 2 (1:2 breakout)", info.remoteCount)
	}
	if info.dportsPerModule != 2 {
		t.Errorf("dportsPerModule = %d, want 2", info.dportsPerModule)
	}
}

func TestBreakoutFanout(t *testing.T) {
	cases := []struct {
		name                       string
		dportCount, host, media    int
		wantRemotes, wantPerModule int
	}{
		{"straight-2dp", 2, 2, 2, 1, 2},
		{"straight-equal-lanes", 4, 8, 8, 1, 4},
		{"breakout-1to2", 4, 4, 2, 2, 2},
		{"breakout-1to4", 8, 8, 2, 4, 2},
		{"unknown-lanes-fallback", 2, 0, 0, 1, 2},
		{"remotes-capped-at-dports", 2, 8, 1, 2, 1},
		{"media-gt-host-fallback", 4, 2, 4, 1, 4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			remotes, perModule := breakoutFanout(tc.dportCount, tc.host, tc.media)
			if remotes != tc.wantRemotes || perModule != tc.wantPerModule {
				t.Errorf("breakoutFanout(%d,%d,%d) = (%d,%d), want (%d,%d)",
					tc.dportCount, tc.host, tc.media, remotes, perModule, tc.wantRemotes, tc.wantPerModule)
			}
		})
	}
}

func TestDecodeLaneCounts(t *testing.T) {
	host, media := decodeLaneCounts(0x42)
	if host != 4 || media != 2 {
		t.Errorf("decodeLaneCounts(0x42) = (%d,%d), want (4,2)", host, media)
	}
}

func TestProbeModuleEmptyCage(t *testing.T) {
	f := newFakeTransport() // blank vendor -> empty cage
	info, err := probeModule(context.Background(), f, 0)
	if err != nil {
		t.Fatalf("probeModule: %v", err)
	}
	if info.present || info.isCredo || info.ready() {
		t.Errorf("info = %+v, want empty (not present, not credo)", info)
	}
	if info.state != model.ModuleAbsent {
		t.Errorf("state = %q, want absent", info.state)
	}
}

func TestProbeModuleLowPowerNotReady(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	f.lower[3] = 0x02 // module state bits[3:1]=1 (LowPwr)
	info, err := probeModule(context.Background(), f, 0)
	if err != nil {
		t.Fatalf("probeModule: %v", err)
	}
	if info.state != model.ModuleLowPower {
		t.Errorf("state = %q, want low-power", info.state)
	}
	if info.ready() {
		t.Error("a low-power ZeroFlap module must not be ready")
	}
}
