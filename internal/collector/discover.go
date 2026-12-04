package collector

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"math/bits"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/credosemi/zf-gnmi/internal/model"
)

// findMstDev parses `mst status` for the pciconf device (excluding cable nodes).
func findMstDev() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "mst", "status").Output()
	if err != nil {
		return "", fmt.Errorf("could not run `mst status`: %w; set -mst-dev", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "/dev/mst/") && !strings.Contains(line, "cable") {
			dev := strings.Fields(line)[0]
			if strings.Contains(dev, "pciconf") {
				return dev, nil
			}
		}
	}
	return "", fmt.Errorf("no mst pciconf device found; set -mst-dev (is `mst start` run?)")
}

// cableInfo is the physical identity of a module as seen by the module
// check: whether a module is present, whether it is a ZeroFlap module, its CMIS
// identity strings, media/cable type, power state and datapath count. It changes
// only on cable insertion/removal or a power-state transition, so it is cached
// (cableEntry, owned by the module's worker) and re-read only when its identity
// goes stale.
type cableInfo struct {
	present    bool
	isCredo    bool
	vendor     string
	partNumber string
	serial     string
	formFactor string
	cableType  string
	mediaIface string
	state      model.ModuleState
	dportCount int
	// Breakout characterization (ZeroFlap modules only), derived from the CMIS App1
	// lane-count byte: hostLanes/mediaLanes are the byte 88 nibbles, remoteCount is
	// how many distinct far-end modules the cable fans out to, and dportsPerModule
	// is how many datapaths map to each far-end module.
	hostLanes       int
	mediaLanes      int
	remoteCount     int
	dportsPerModule int
	// tlmVersion is the raw Credo telemetry version (page 1 byte 191) and elogRev
	// the raw event-log revision (page 0xF9 byte 240). They pick the CDB dialect
	// spoken to the module (see dialect); remote-target commands use the local
	// module's dialect. versionsKnown says they came from a successful read, so
	// tlmVersion 0 as "predates the register" is told apart from 0 as "never
	// read" — only the former may be trusted as a dialect.
	tlmVersion    int
	elogRev       int
	versionsKnown bool
}

// Telemetry dialects. A module's telemetry version selects one; the Credo 1.x
// tools accept any version below 2, so 0 (unset) is treated as 1.x.
const (
	dialectUnsupported = 0
	dialectV1          = 1
	dialectV2          = 2
)

// dialect maps the module's telemetry version to the CDB command set and reply
// layouts zf-gnmi uses for it, or dialectUnsupported for a version newer than
// it knows.
func (ci cableInfo) dialect() int {
	switch {
	case ci.tlmVersion < 2:
		return dialectV1
	case ci.tlmVersion == 2:
		return dialectV2
	default:
		return dialectUnsupported
	}
}

// ready reports whether the module is a ZeroFlap module powered up enough to serve
// telemetry and speaking a telemetry version zf-gnmi supports. The
// telemetry and event-log routines run only on ready modules.
func (ci cableInfo) ready() bool {
	return ci.present && ci.isCredo && ci.state == model.ModuleReady && ci.dialect() != dialectUnsupported
}

// readCableInfo reads a module's CMIS vendor name (page 0, bytes 129-144) to
// classify the cage, and its part number (bytes 148-163) and serial (bytes
// 166-181) for the inventory view. A read error is returned so callers can avoid
// caching a transient failure as "absent". A successful read with a blank vendor
// is a genuinely empty cage (present=false).
func readCableInfo(ctx context.Context, t registerTransport, module int) (cableInfo, error) {
	// One MCIA read spans vendor name (129-144), part number (148-163) and serial
	// number (166-181); an MCIA read costs the same regardless of length, so this
	// is one device op, not three.
	raw, err := t.read(ctx, module, 0, 129, 53)
	if err != nil {
		return cableInfo{}, err
	}
	vendor := cleanASCII(raw[:16])
	if vendor == "" {
		// A blank vendor with non-zero bytes elsewhere is not an empty cage: it
		// is a read that landed on the wrong page. Log it at debug so the
		// transport can be diagnosed, and report it as a transient error so the
		// module is retried rather than cached as absent.
		if bytes.IndexFunc(raw, func(r rune) bool { return r != 0 }) >= 0 {
			slog.Default().Debug("identity read returned non-page-0 bytes", "module", module, "raw", fmt.Sprintf("% x", raw))
			return cableInfo{}, &transportError{"identity read returned non-page-0 bytes"}
		}
		return cableInfo{present: false}, nil // empty cage
	}
	info := cableInfo{present: true, vendor: vendor}
	if len(raw) >= 53 {
		info.partNumber = cleanASCII(raw[19:35]) // 148-163
		info.serial = cleanASCII(raw[37:53])     // 166-181
	}
	if strings.Contains(strings.ToUpper(vendor), "CREDO") {
		info.isCredo = true
	}
	return info, nil
}

// readModuleState reads CMIS page 0 lower bytes to characterize a present
// module's form factor (byte 0 identifier), power state (byte 3, bits[3:1]),
// media/cable type (byte 85), application-1 media interface (byte 87, which
// encodes speed and reach, e.g. 400GBASE-DR4), datapath count (byte 89, the
// application-1 host-lane assignment bitmap: one set bit per datapath) and the
// App1 host/media lane counts (byte 88 nibbles) used to derive breakout fan-out.
// It is best-effort: on a read error the zero values are returned so a present
// module is still shown even when its state could not be refreshed.
//
// The two ranges are read separately (bytes 0-3, then 85-89) rather than as one
// 0-89 read, because bytes 8+ are latched module flags that clear on read; a
// read spanning them would erase flags the platform's own monitoring relies on.
func readModuleState(ctx context.Context, t registerTransport, module int) (state model.ModuleState, cableType, formFactor, mediaIface string, dports, hostLanes, mediaLanes int) {
	id, err := t.read(ctx, module, 0, 0, 4)
	if err != nil || len(id) < 4 {
		slog.Default().Debug("module state read failed; module stays unknown",
			"module", module, "page", 0, "offset", 0, "len", len(id), "err", err)
		return model.ModuleUnknown, "", "", "", 0, 0, 0
	}
	app, err := t.read(ctx, module, 0, 85, 5)
	if err != nil || len(app) < 5 {
		slog.Default().Debug("module state read failed; module stays unknown",
			"module", module, "page", 0, "offset", 85, "len", len(app), "err", err)
		return model.ModuleUnknown, "", "", "", 0, 0, 0
	}
	host, media := decodeLaneCounts(app[3])
	return decodeModuleState(id[3]), decodeCableType(app[0]), decodeFormFactor(id[0]), decodeMediaInterface(app[0], app[2]), decodeDportCount(app[4]), host, media
}

// decodeLaneCounts splits the CMIS application-1 lane-count byte (page 0 byte 88)
// into its host lane count (bits 7-4) and media lane count (bits 3-0). For a
// ZeroFlap module the media lane count is the number of lanes to a single
// far end, so a breakout reports more host lanes than media lanes (e.g. 8 host /
// 4 media = a 1:2 breakout onto two far-end modules).
func decodeLaneCounts(b byte) (host, media int) {
	return int(b>>4) & 0x0f, int(b) & 0x0f
}

// breakoutFanout derives, from a ZeroFlap module's datapath count and App1 host/media
// lane counts, how many distinct far-end (remote) modules the cable fans out to
// and how many datapaths map to each. remoteCount = hostLanes/mediaLanes (a
// straight cable has host==media -> 1 remote); dportsPerModule = dportCount /
// remoteCount. Both are clamped to at least 1, and remoteCount never exceeds
// dportCount, so an unreadable/degenerate lane byte safely falls back to a single
// far end. This lets remote event-log / time-sync ops address each far-end
// module once instead of once per datapath.
func breakoutFanout(dportCount, hostLanes, mediaLanes int) (remoteCount, dportsPerModule int) {
	remoteCount = 1
	if mediaLanes > 0 && hostLanes >= mediaLanes {
		remoteCount = hostLanes / mediaLanes
	}
	if remoteCount < 1 {
		remoteCount = 1
	}
	if dportCount > 0 && remoteCount > dportCount {
		remoteCount = dportCount
	}
	dportsPerModule = 1
	if remoteCount > 0 {
		dportsPerModule = dportCount / remoteCount
	}
	if dportsPerModule < 1 {
		dportsPerModule = 1
	}
	return remoteCount, dportsPerModule
}

// decodeDportCount derives the datapath count from a CMIS application's host-lane
// assignment options (page 0 byte 89 for application 1): each set bit marks a
// host lane where the application starts, so one set bit corresponds to one
// datapath. Returns 0 when the byte is unreadable/unadvertised so the caller can
// fall back to a single datapath.
func decodeDportCount(hostLaneAssign byte) int {
	return bits.OnesCount8(hostLaneAssign)
}

// decodeFormFactor maps the SFF-8024 identifier (page 0 byte 0) to a short form
// factor label for the inventory view.
func decodeFormFactor(b byte) string {
	switch b {
	case 0x0c, 0x0d, 0x11:
		return "qsfp"
	case 0x18:
		return "qsfp-dd"
	case 0x19:
		return "osfp"
	case 0x1b:
		return "dsfp"
	case 0x03:
		return "sfp"
	default:
		return ""
	}
}

// decodeModuleState maps CMIS page 0 byte 3 to a module power state using
// bits[3:1] (1=LowPwr, 2=PwrUp, 3=Ready, 4=PwrDn, 5=Fault).
func decodeModuleState(b byte) model.ModuleState {
	switch (b >> 1) & 0x7 {
	case 1:
		return model.ModuleLowPower
	case 2:
		return model.ModulePoweringUp
	case 3:
		return model.ModuleReady
	case 4:
		return model.ModulePoweringDown
	case 5:
		return model.ModuleFault
	default:
		return model.ModuleUnknown
	}
}

// decodeCableType maps the CMIS media-type byte (page 0 byte 85) to a short
// human-readable category for the panel display.
func decodeCableType(b byte) string {
	switch b {
	case 1:
		return "optical-mmf"
	case 2:
		return "optical-smf"
	case 3:
		return "passive-copper"
	case 4:
		return "active-copper"
	case 5:
		return "base-t"
	default:
		return ""
	}
}

// decodeMediaInterface maps the CMIS application-1 module media interface code
// (page 0 byte 87) to its SFF-8024 name, which carries both speed and reach
// (e.g. 400GBASE-DR4). The code space is keyed by the media type (byte 85), so
// the same numeric value means different things for SMF vs MMF vs copper.
func decodeMediaInterface(mediaType, code byte) string {
	var table map[byte]string
	switch mediaType {
	case 1:
		table = mmfMediaInterface
	case 2:
		table = smfMediaInterface
	case 3:
		table = passiveCopperMediaInterface
	case 4:
		table = activeCableMediaInterface
	case 5:
		table = baseTMediaInterface
	}
	if name, ok := table[code]; ok {
		return name
	}
	if code == 0 {
		return ""
	}
	return fmt.Sprintf("0x%02x", code)
}

// SFF-8024 module media interface code tables (per media type). Names are the
// short interface designators; only the entries relevant to pluggable optics and
// cables are included.
var smfMediaInterface = map[byte]string{
	0x04: "10GBASE-LR", 0x05: "10GBASE-ER", 0x07: "25GBASE-LR", 0x08: "25GBASE-ER",
	0x09: "40GBASE-LR4", 0x0a: "40GBASE-FR", 0x0b: "50GBASE-FR", 0x0c: "50GBASE-LR",
	0x0d: "100GBASE-LR4", 0x0e: "100GBASE-ER4", 0x14: "100GBASE-DR", 0x15: "100G-FR",
	0x16: "100G-LR", 0x17: "200GBASE-DR4", 0x18: "200GBASE-FR4", 0x19: "200GBASE-LR4",
	0x1a: "400GBASE-FR8", 0x1b: "400GBASE-LR8", 0x1c: "400GBASE-DR4", 0x1d: "400GBASE-FR4",
	0x1e: "400G-LR4-10", 0x40: "50GBASE-ER", 0x41: "200GBASE-ER4", 0x42: "400GBASE-ER8",
	0x43: "400GBASE-LR4-6", 0x4d: "400GBASE-ZR", 0x73: "200GBASE-DR1", 0x75: "400GBASE-DR2",
	0x77: "800GBASE-DR4", 0x7a: "800GBASE-FR4", 0x7b: "800GBASE-LR4",
}

var mmfMediaInterface = map[byte]string{
	0x02: "10GBASE-SR", 0x03: "25GBASE-SR", 0x04: "40GBASE-SR4", 0x07: "50GBASE-SR",
	0x09: "100GBASE-SR4", 0x0c: "100GBASE-SR2", 0x0e: "200GBASE-SR4", 0x10: "400GBASE-SR8",
	0x11: "400G-SR4", 0x12: "800G-SR8", 0x1b: "200G-SR2", 0x1d: "100G-VR1",
	0x1e: "200G-VR2", 0x1f: "400G-VR4", 0x20: "800G-VR8",
}

var passiveCopperMediaInterface = map[byte]string{
	0x01: "copper-cable",
}

var activeCableMediaInterface = map[byte]string{
	0x01: "active-cable BER<1e-12", 0x02: "active-cable BER<5e-5",
	0x03: "active-cable BER<2.6e-4", 0x04: "active-cable BER<1e-6",
}

var baseTMediaInterface = map[byte]string{
	0x01: "1000BASE-T", 0x02: "2.5GBASE-T", 0x03: "5GBASE-T", 0x04: "10GBASE-T",
	0x05: "25GBASE-T", 0x06: "40GBASE-T",
}

// completeModuleState fills the heavier characterization (power state, cable and
// media type, datapath count and breakout fan-out) onto an identity info already
// read by readCableInfo, reading CMIS page 0 lower bytes for a present module and
// leaving an empty cage marked absent. It is split from the identity read so the
// module check can refresh a module's identity while reusing this state from
// cache for an unchanged, already-ready cable.
//
// prev is the module's previous characterization, used only to carry a version
// pair already read from this same cable across a transient version-read
// failure; pass the zero cableInfo when there is none.
func completeModuleState(ctx context.Context, t registerTransport, module int, info, prev cableInfo) cableInfo {
	if !info.present {
		info.state = model.ModuleAbsent
		return info
	}
	var dports, hostLanes, mediaLanes int
	info.state, info.cableType, info.formFactor, info.mediaIface, dports, hostLanes, mediaLanes = readModuleState(ctx, t, module)
	// The datapath count comes from CMIS (App1 host-lane assignment bitmap). It
	// reads back 0 only when the module can't report it (low-power or a transient
	// failure), so a present ZeroFlap module then falls back to a single datapath.
	if info.isCredo {
		info.dportCount = dports
		if dports == 0 {
			info.dportCount = 1
		}
		info.hostLanes, info.mediaLanes = hostLanes, mediaLanes
		info.remoteCount, info.dportsPerModule = breakoutFanout(info.dportCount, hostLanes, mediaLanes)
		// The telemetry version decides which CDB commands are safe to send, so a
		// failed read leaves the module unknown (not ready) rather than guessing.
		// The version lives in the module's page 1, so reading it costs a page
		// select the page-0 reads above do not, and on a contended bus (EOS, where
		// XcvrAgent arbitrates) it is the read that fails first. When the same
		// cable already reported its versions, reuse them instead of sidelining a
		// module we have fully characterized: that is remembering, not guessing.
		v, elog, err := readVersions(ctx, t, module)
		switch {
		case err == nil:
			info.tlmVersion, info.elogRev, info.versionsKnown = v, elog, true
		case prev.versionsKnown && prev.isCredo &&
			prev.partNumber == info.partNumber && prev.serial == info.serial:
			info.tlmVersion, info.elogRev, info.versionsKnown = prev.tlmVersion, prev.elogRev, true
			slog.Default().Debug("telemetry-version read failed; reusing the version last read from this cable",
				"module", module, "serial", info.serial, "tlmVersion", prev.tlmVersion, "err", err)
		default:
			slog.Default().Debug("telemetry-version read failed; module stays unknown",
				"module", module, "serial", info.serial, "err", err)
			info.state = model.ModuleUnknown
			info.tlmVersion, info.elogRev = v, elog
		}
	}
	return info
}

// Version registers, the ones Credo's own tools read: page 1 byte 191
// (telemetry) and page 0xF9 byte 240 (event log).
const (
	tlmVersionPage = 0x01
	tlmVersionReg  = 191
	elogRevPage    = 0xF9
	elogRevReg     = 240
)

// readVersions reads a Credo module's telemetry version and event-log revision.
// A failed telemetry-version read is returned as an error. A failed event-log
// revision read falls back to revision 1, the format zf-gnmi always decoded.
func readVersions(ctx context.Context, t registerTransport, module int) (tlmVersion, elogRev int, err error) {
	b, err := t.read(ctx, module, tlmVersionPage, tlmVersionReg, 1)
	if err != nil || len(b) < 1 {
		if err == nil {
			err = &transportError{"short telemetry-version read"}
		}
		return 0, 1, err
	}
	tlmVersion = int(b[0])
	elogRev = 1
	if e, eerr := t.read(ctx, module, elogRevPage, elogRevReg, 1); eerr == nil && len(e) == 1 {
		elogRev = int(e[0])
	} else {
		slog.Default().Debug("event-log revision read failed; assuming revision 1", "module", module, "err", eerr)
	}
	return tlmVersion, elogRev, nil
}

// readErrHold is how long a failed identity read is held before the module is
// read again. It is short so a transient failure does not sideline a healthy
// module for long, while still letting the jobs that follow a wedged or vanished
// module short-circuit instead of each waiting out its own op timeout.
const readErrHold = 10 * time.Second

// cablePolicy says how long a module's characterization is trusted. Identity
// (presence, part number, serial) is trusted for identityTTL — the bound on how
// long a swap, removal or insertion can go unnoticed. The heavier state (power
// state, datapaths, breakout) of a ready ZeroFlap module is reused for stateTTL
// while its identity still matches. A failed identity read is held for
// readErrHold. A TTL of 0 means always re-read.
type cablePolicy struct {
	identityTTL time.Duration
	stateTTL    time.Duration
	errHold     time.Duration // how long a failed identity read is held; readErrHold unless overridden
	now         func() time.Time
	ident       identitySource // where identity comes from; the module's page 0 when nil
}

func (p cablePolicy) source() identitySource {
	if p.ident != nil {
		return p.ident
	}
	return registerIdentity{}
}

func (p cablePolicy) hold() time.Duration {
	if p.errHold > 0 {
		return p.errHold
	}
	return readErrHold
}

// cableEntry is one module's cached characterization. It is owned by the
// module's worker: only that worker's tasks read or write it, so it needs no
// lock. The zero value is "never checked".
type cableEntry struct {
	info         cableInfo
	identityAt   time.Time // when identity was last read off the wire; zero = never
	stale        bool      // identity must be re-read before it is trusted again (after a transport failure)
	stateExpires time.Time // until when info's heavier state may be reused
	err          error     // last identity read failure, held until errUntil
	errUntil     time.Time
}

// known reports whether the entry holds a usable characterization (checked at
// least once and not a held read error).
func (e cableEntry) known() bool { return !e.identityAt.IsZero() && e.err == nil }

// due says how long until the module's identity should next be read: zero or
// negative when it is due now (never read, marked stale, identity TTL elapsed,
// or a held error's hold has ended).
func (p cablePolicy) due(e cableEntry, now time.Time) time.Duration {
	if e.err != nil {
		return e.errUntil.Sub(now)
	}
	if e.identityAt.IsZero() || e.stale {
		return 0
	}
	return e.identityAt.Add(p.identityTTL).Sub(now)
}

// check returns the module's characterization, reading the wire only when the
// cached identity is stale. On a re-read it re-reads identity and reuses the
// cached heavier state when the module is still the same ready ZeroFlap module
// within stateTTL, reading that state otherwise. read reports that this call
// went to the wire (successfully or not). fresh reports that it characterized a
// ready module from the wire (new, changed, powered up or state expired) — the
// trigger for a static-data capture. err is a live identity-read failure or one
// still being held; a read cut short by ctx is not held. tx runs the wire reads
// as one bus transaction (an op slot); it is not called on a cache hit or a
// held error. When the identity source does not use the bus (EOS inventory),
// identity is read before tx, and tx is entered only if the module's state has
// to be read from its registers: a same-cable re-check or an empty cage takes
// no op slot.
func (p cablePolicy) check(ctx context.Context, t registerTransport, module int, e cableEntry, tx func(context.Context, func() error) error) (next cableEntry, read, fresh bool, err error) {
	now := p.now()
	if e.err != nil && now.Before(e.errUntil) {
		return e, false, false, e.err
	}
	if e.known() && !e.stale && now.Sub(e.identityAt) < p.identityTTL {
		return e, false, false, nil
	}

	src := p.source()
	if !src.usesBus() {
		id, ierr := src.identity(ctx, t, module)
		if ierr != nil {
			return p.failed(ctx, e, now, ierr)
		}
		if reused, ok := p.reuse(e, id, now); ok {
			return reused, true, false, nil
		}
		if !id.present {
			// completeModuleState reads nothing for an empty cage.
			next, fresh = p.characterize(ctx, t, module, e, id, now)
			return next, true, fresh, nil
		}
		err = tx(ctx, func() error {
			next, fresh = p.characterize(ctx, t, module, e, id, now)
			return nil
		})
		if err != nil {
			return p.failed(ctx, e, now, err)
		}
		return next, true, fresh, nil
	}

	err = tx(ctx, func() error {
		id, rerr := src.identity(ctx, t, module)
		if rerr != nil {
			return rerr
		}
		var ok bool
		if next, ok = p.reuse(e, id, now); !ok {
			next, fresh = p.characterize(ctx, t, module, e, id, now)
		}
		return nil
	})
	if err != nil {
		return p.failed(ctx, e, now, err)
	}
	return next, true, fresh, nil
}

// reuse returns e with id's fresh identity overlaid when the module is still the
// same ready ZeroFlap module and its cached state has not expired, so the state is
// not re-read. It reuses state from the last successful read even across a held
// error, so a module that failed one read and recovered unchanged is not
// recaptured as new.
func (p cablePolicy) reuse(e cableEntry, id cableInfo, now time.Time) (cableEntry, bool) {
	if !sameReadyCable(e, id) || !id.present || !id.isCredo || !now.Before(e.stateExpires) {
		return cableEntry{}, false
	}
	// Overlay the fresh identity on the cached state so a later swap is still
	// compared against the current serial.
	next := e
	next.info.present, next.info.isCredo = id.present, id.isCredo
	next.info.vendor, next.info.partNumber, next.info.serial = id.vendor, id.partNumber, id.serial
	next.identityAt = now
	next.stale = false
	next.err, next.errUntil = nil, time.Time{}
	return next, true
}

// characterize reads the module's state for identity id (completeModuleState)
// and returns a fresh entry. fresh reports a ready module that e did not
// already hold ready: a state-TTL refresh of the same ready cable is not fresh,
// since its static data was captured when it first became ready.
func (p cablePolicy) characterize(ctx context.Context, t registerTransport, module int, e cableEntry, id cableInfo, now time.Time) (next cableEntry, fresh bool) {
	next.info = completeModuleState(ctx, t, module, id, e.info)
	next.stateExpires = now.Add(p.stateTTL)
	next.identityAt = now
	return next, next.info.ready() && !sameReadyCable(e, next.info)
}

// failed is check's result for a failed identity read or transaction. A read
// cut short by ctx is not held. Otherwise the failure is held, keeping the last
// good characterization, so a module that recovers with the same identity
// reuses its state instead of being re-read and recaptured as new.
func (p cablePolicy) failed(ctx context.Context, e cableEntry, now time.Time, err error) (cableEntry, bool, bool, error) {
	if ctx.Err() != nil {
		return e, true, false, err
	}
	held := e
	held.err, held.errUntil = err, now.Add(p.hold())
	return held, true, false, err
}

// sameReadyCable reports whether e already held a ready characterization of
// the cable identified by info (same part number and serial).
func sameReadyCable(e cableEntry, info cableInfo) bool {
	return !e.identityAt.IsZero() && e.info.ready() &&
		e.info.partNumber == info.partNumber && e.info.serial == info.serial
}

// cleanASCII maps NULs to spaces and non-ASCII bytes to the replacement rune,
// then trims.
func cleanASCII(b []byte) string {
	var sb strings.Builder
	for _, c := range b {
		switch {
		case c == 0:
			sb.WriteByte(' ')
		case c < 128:
			sb.WriteByte(c)
		default:
			sb.WriteRune('\uFFFD')
		}
	}
	return strings.TrimSpace(sb.String())
}

// parseModuleRange expands "lo-hi" (inclusive) or a single index.
func parseModuleRange(s string) ([]int, error) {
	lo, hi, found := strings.Cut(s, "-")
	if !found {
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil {
			return nil, err
		}
		return []int{n}, nil
	}
	l, err := strconv.Atoi(strings.TrimSpace(lo))
	if err != nil {
		return nil, err
	}
	h, err := strconv.Atoi(strings.TrimSpace(hi))
	if err != nil {
		return nil, err
	}
	if h < l {
		return nil, fmt.Errorf("invalid module range %q: start > end", s)
	}
	out := make([]int, 0, h-l+1)
	for i := l; i <= h; i++ {
		out = append(out, i)
	}
	return out, nil
}
