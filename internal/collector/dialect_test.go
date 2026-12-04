package collector

import (
	"context"
	"testing"

	"github.com/credosemi/zf-gnmi/internal/model"
)

// versionReadIndex is which read of completeModuleState fetches the telemetry
// version: page 0 bytes 0-3 and 85-89 are read first (readModuleState), then
// page 1 byte 191 (readVersions).
const versionReadIndex = 3

// setVersions writes the telemetry-version and event-log-revision registers the
// way a Credo module exposes them.
func (f *fakeTransport) setVersions(tlm, elog byte) {
	f.up(tlmVersionPage)[tlmVersionReg-128] = tlm
	f.up(elogRevPage)[elogRevReg-128] = elog
}

func TestDialectFromTelemetryVersion(t *testing.T) {
	for _, tc := range []struct {
		version int
		want    int
	}{
		{0, dialectV1}, // modules predating the register; the 1.x tools accept it
		{1, dialectV1},
		{2, dialectV2},
		{3, dialectUnsupported},
		{255, dialectUnsupported},
	} {
		if got := (cableInfo{tlmVersion: tc.version}).dialect(); got != tc.want {
			t.Errorf("dialect(version %d) = %d, want %d", tc.version, got, tc.want)
		}
	}
}

func TestCompleteModuleStateReadsVersions(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	f.setVersions(2, 2)
	id, err := readCableInfo(context.Background(), f, 0)
	if err != nil {
		t.Fatalf("readCableInfo: %v", err)
	}
	info := completeModuleState(context.Background(), f, 0, id, cableInfo{})
	if info.tlmVersion != 2 || info.elogRev != 2 || info.dialect() != dialectV2 || !info.ready() {
		t.Errorf("info = %+v, want telemetry v2, event-log rev 2, ready", info)
	}
}

func TestUnsupportedVersionIsNotReady(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	f.setVersions(3, 1)
	id, _ := readCableInfo(context.Background(), f, 0)
	info := completeModuleState(context.Background(), f, 0, id, cableInfo{})
	if info.ready() {
		t.Fatalf("a telemetry-version-3 module must not be polled: %+v", info)
	}
	if got := invalidReason(info); got != "unsupported-telemetry-version 3" {
		t.Errorf("invalidReason = %q, want unsupported-telemetry-version 3", got)
	}
}

func TestVersionReadFailureLeavesModuleUnknown(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	id, _ := readCableInfo(context.Background(), f, 0)
	// completeModuleState reads page 0 bytes 0-3, then 85-89, then the telemetry
	// version: fail only the version read.
	failing := &failNthRead{fakeTransport: f, n: versionReadIndex}
	info := completeModuleState(context.Background(), failing, 0, id, cableInfo{})
	if info.state != model.ModuleUnknown || info.ready() {
		t.Errorf("info = %+v, want state unknown and not ready after a failed version read", info)
	}
}

// A contended bus (EOS: XcvrAgent's arbiter) fails the page-1 version read on a
// module that is otherwise fully readable. Once the cable has reported its
// versions, a later failure must not sideline it — that flapped shuffle cables
// in and out of the inventory on a 7060X6.
func TestVersionReadFailureReusesVersionsFromTheSameCable(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	f.setVersions(2, 2)
	id, _ := readCableInfo(context.Background(), f, 0)
	prev := completeModuleState(context.Background(), f, 0, id, cableInfo{})
	if !prev.ready() || !prev.versionsKnown {
		t.Fatalf("prev = %+v, want a ready cable with known versions", prev)
	}

	failing := &failNthRead{fakeTransport: f, n: versionReadIndex}
	info := completeModuleState(context.Background(), failing, 0, id, prev)
	if !info.ready() {
		t.Errorf("info = %+v, want still ready: the versions were already read from this cable", info)
	}
	if info.tlmVersion != 2 || info.elogRev != 2 || info.dialect() != dialectV2 {
		t.Errorf("info = %+v, want the v2 versions carried over from prev", info)
	}
}

// Versions are only carried across a failed read for the same cable: a swap
// must be characterized from the wire, not from the module it replaced.
func TestVersionReadFailureIgnoresADifferentCable(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	f.setVersions(2, 2)
	id, _ := readCableInfo(context.Background(), f, 0)
	prev := completeModuleState(context.Background(), f, 0, id, cableInfo{})

	swapped := id
	swapped.serial = "CO8BA00000000"
	failing := &failNthRead{fakeTransport: f, n: versionReadIndex}
	info := completeModuleState(context.Background(), failing, 0, swapped, prev)
	if info.state != model.ModuleUnknown || info.ready() {
		t.Errorf("info = %+v, want state unknown: a different serial must not inherit versions", info)
	}
}

func TestEventLogRevisionReadFailureDefaultsToRev1(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	f.setVersions(2, 2)
	failing := &failNthRead{fakeTransport: f, n: 2} // the event-log revision read
	v, elog, err := readVersions(context.Background(), failing, 0)
	if err != nil || v != 2 || elog != 1 {
		t.Errorf("readVersions = %d, %d, %v; want 2, 1 (default), nil", v, elog, err)
	}
}

// failNthRead fails exactly the n-th read (1-based) and passes the rest through.
type failNthRead struct {
	*fakeTransport
	n, seen int
}

func (f *failNthRead) read(ctx context.Context, module, page, offset, length int) ([]byte, error) {
	f.seen++
	if f.seen == f.n {
		return nil, &transportError{"injected read failure"}
	}
	return f.fakeTransport.read(ctx, module, page, offset, length)
}
