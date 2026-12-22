package collector

import (
	"context"
	"sync"

	"github.com/credosemi/zf-gnmi/internal/fakemodule"
)

// fakeTransport is an in-process registerTransport over one fake module (the
// shared internal/fakemodule firmware), with knobs to inject faults. It lets the
// CDB state machine and cable discovery be exercised adversarially without
// spawning the mlxreg simulator subprocess. It models a single module: the
// module argument of read/write is ignored.
type fakeTransport struct {
	mu    sync.Mutex
	mod   *fakemodule.Module
	eng   fakemodule.Engine
	lower []byte // alias of mod.Lower, so tests can poke identity/state bytes

	// Fault injection (all guarded by mu).
	readFailsLeft int   // fail this many upcoming read() calls
	readErr       error // error to return while readFailsLeft > 0

	statusOverride *byte // CDB status byte to report instead of success
	corruptChk     bool  // flip the stored RLP check-code so it will mismatch
	shortLen       int   // if > 0, truncate the telemetry RLP to this many bytes
	// remoteStatus, if set, is the CDB status byte for time syncs and counter
	// resets that reach a far end (0.8 sync with the remote flag, 1.0 set time
	// for all remotes, a reset with the remote flag), as when the far end is not
	// there. Set it with setRemoteStatus once the worker runs.
	remoteStatus *byte

	// events is the event-log backlog served by the 0x8010 command. It is
	// re-applied before every write, so a wipe does not clear it.
	events []fakeEvent

	// v2 makes the fake answer the Credo telemetry 1.0 command set (telemetry
	// 0x8001 with the 1.0 layout, reset 0x8002, set time 0x0006, remote fw info
	// 0x8030). lastCmd is the command block (regs 128..145) of the most recent CDB.
	v2      bool
	lastCmd []byte
	cmds    []int    // every CDB CMDID received, in order
	cmdHdrs [][]byte // every CDB command block (regs 128..145), in order

	reads  int
	writes int
}

// reachesFarEnd reports whether a CDB command block is a time sync addressed
// to a far end: 0.8 sync time with the remote flag (reg 142), or 1.0 set
// module time for local + all remotes (reg 145).
func reachesFarEnd(hdr []byte) bool {
	switch int(hdr[0])<<8 | int(hdr[1]) {
	case cmdSyncTimeV1:
		return hdr[14] == 0x01
	case cmdSetTimeV2:
		return hdr[17] == setTimeAllRemote
	}
	return false
}

// toFarEnd is reachesFarEnd plus a counter reset addressed to the remote end
// (cmd[8]), whose command ID depends on the dialect.
func (f *fakeTransport) toFarEnd(hdr []byte) bool {
	reset := cmdResetCounterV1
	if f.v2 {
		reset = cmdResetCounterV2
	}
	return reachesFarEnd(hdr) || (int(hdr[0])<<8|int(hdr[1]) == reset && hdr[8] != 0)
}

func (f *fakeTransport) setRemoteStatus(s *byte) {
	f.mu.Lock()
	f.remoteStatus = s
	f.mu.Unlock()
}

// fakeEvent is one synthetic event-log record the fake transport serves.
type fakeEvent struct {
	uid     uint16
	epoch   uint32
	ms      uint16
	eventID uint16
	detail1 uint32
	detail2 uint32
}

func newFakeTransport() *fakeTransport {
	mod := fakemodule.NewBlank()
	return &fakeTransport{
		mod:   mod,
		lower: mod.Lower,
		eng:   fakemodule.Engine{Telemetry: fixedTelemetry, TelemetryV2: fixedTelemetryV2},
	}
}

// fixedTelemetry answers every telemetry command with the decode tests' golden
// RLP, echoing the requested datapath so per-dport fan-out stays observable.
func fixedTelemetry(_ *fakemodule.Module, _, dport int, _, _ bool) []byte {
	rlp := buildTestRLP()
	rlp[106] = byte(dport)
	return rlp
}

// fixedTelemetryV2 is fixedTelemetry for a 1.0 module: the golden 1.0 reply.
func fixedTelemetryV2(*fakemodule.Module, int, int, bool, bool) []byte {
	return buildTestRLPv2()
}

// up returns page's upper memory, for tests that poke registers directly.
func (f *fakeTransport) up(page int) []byte {
	return f.mod.Page(page)
}

// setCable populates the module's page-0 identity (serial "SN"+pn) so discovery
// classifies it as the given cable; see fakemodule.Module.SetCable.
func (f *fakeTransport) setCable(vendor, pn string) {
	f.mod.SetCable(vendor, pn, "SN"+pn)
}

func (f *fakeTransport) read(ctx context.Context, module, page, offset, length int) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.readFailsLeft > 0 {
		f.readFailsLeft--
		if f.readErr != nil {
			return nil, f.readErr
		}
		return nil, &transportError{"injected read failure"}
	}
	return f.mod.Read(page, offset, length), nil
}

func (f *fakeTransport) write(ctx context.Context, module, page, offset int, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes++
	f.mod.Faults = fakemodule.Faults{Status: f.statusOverride, CorruptChk: f.corruptChk, ShortLen: f.shortLen}
	f.mod.EventLog = f.mod.EventLog[:0]
	for _, e := range f.events {
		f.mod.EventLog = append(f.mod.EventLog, fakemodule.Event{
			UID: e.uid, Epoch: e.epoch, Ms: e.ms, EventID: e.eventID, Detail1: e.detail1, Detail2: e.detail2,
		})
	}
	// The firmware speaks the dialect v2 selects. The version registers are left
	// alone so tests can set them independently (setVersions).
	f.mod.TlmVersion = 1
	if f.v2 {
		f.mod.TlmVersion = 2
	}
	if page == cdbLPLPage && offset <= 128 && 128 < offset+len(data) {
		// A CDB command: record its header before the reply overwrites part of it.
		f.mod.Store(page, offset, data)
		f.lastCmd = f.mod.Read(page, 128, 18)
		f.cmds = append(f.cmds, int(f.lastCmd[0])<<8|int(f.lastCmd[1]))
		f.cmdHdrs = append(f.cmdHdrs, append([]byte(nil), f.lastCmd...))
		if f.remoteStatus != nil && f.toFarEnd(f.lastCmd) {
			f.mod.Faults.Status = f.remoteStatus
		}
		f.eng.RunCDB(f.mod, 0)
		return nil
	}
	f.eng.Write(f.mod, 0, page, offset, data)
	return nil
}
