// SONiC transport. Register access follows the contract every SONiC platform
// implements -- sonic_platform's SfpBase.read_eeprom / write_eeprom, the calls
// sfputil itself makes -- but pays for a Python interpreter as rarely as
// possible:
//
//   - Once, at startup, a worker process asks the full platform API for every
//     module's EEPROM device path (the "ports" op, ~1 s). On optoe-based
//     platforms (most Broadcom/Marvell-ASIC vendors) that path is the only
//     platform-specific piece of read_eeprom / write_eeprom.
//   - Every register op on a module with a path is then a direct pread/pwrite
//     from Go on that file (transport_optoe.go): no interpreter, the same
//     kernel driver and per-call mutex xcvrd uses.
//   - A module without a path (a vendor Sfp that is not SfpOptoeBase) falls
//     back to one worker process per op through the full platform API.
//
// Mellanox/NVIDIA SONiC exposes modules through the sx_core sysfs tree
// instead; the collector detects that tree and uses the existing sysfs
// transport (transport_sysfs.go), so this type is never built there.
//
// Interface names come from CONFIG_DB (sonicdb.go), not from here. Like every
// transport, how many ops run at once is bounded by the collector's op slots.
package collector

import (
	"context"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"
)

//go:embed sidecar/credo_sonic_worker.py
var sonicWorkerSource []byte

// sonicWorkerTimeout bounds one worker run: interpreter start and platform
// import, a possible 2 s wait for another tenant's command, a 10 s CDB status
// wait, and the reads, with headroom for a loaded CPU.
const sonicWorkerTimeout = 30 * time.Second

// sonicPathsRetry is how long a failed EEPROM path lookup is held before the
// next op tries again; ops meanwhile take the worker fallback.
const sonicPathsRetry = time.Minute

// sonicTransport implements registerTransport and cdbTransport, dispatching
// each op to direct optoe I/O or to the worker fallback per module.
type sonicTransport struct {
	worker *workerRunner
	optoe  *optoeTransport
	log    *slog.Logger
	// base is the platform's get_sfp index of module 0 (0 or 1), from the
	// CONFIG_DB PORT table (Collector.sonicPortBase).
	base func() int

	pathsMu      sync.Mutex
	paths        map[int]string // get_sfp index -> EEPROM path; nil until resolved
	pathsRetryAt time.Time      // after a failed lookup, no retry before this
	pathsFailed  bool           // a lookup has failed (log the first failure only)
}

// newSonicTransport builds the transport. base returns the platform's get_sfp
// index of module 0; nil means 1.
func newSonicTransport(python string, fs sysfsFS, base func() int, log *slog.Logger) (*sonicTransport, error) {
	r, err := newWorkerRunner("sonic worker", python, "credo_sonic_worker.py", sonicWorkerSource, sonicWorkerTimeout)
	if err != nil {
		return nil, err
	}
	if log == nil {
		log = slog.Default()
	}
	if fs == nil {
		fs = defaultSysfsFS
	}
	if base == nil {
		base = func() int { return 1 }
	}
	return &sonicTransport{
		worker: r,
		optoe:  &optoeTransport{fs: fs},
		log:    log,
		base:   base,
	}, nil
}

// Close stops the worker runner (terminating in-flight workers).
func (t *sonicTransport) Close() { t.worker.Close() }

// path returns the module's EEPROM device path, resolving all paths on first
// use, or "" when the platform exposes none for it. A failed lookup is held for
// sonicPathsRetry, with ops taking the worker fallback meanwhile, so a box
// where it fails does not re-run the full platform import before every op.
func (t *sonicTransport) path(ctx context.Context, module int) string {
	t.pathsMu.Lock()
	defer t.pathsMu.Unlock()
	if t.paths == nil && !time.Now().Before(t.pathsRetryAt) {
		paths, err := t.resolvePaths(ctx)
		if err != nil {
			t.pathsRetryAt = time.Now().Add(sonicPathsRetry)
			if !t.pathsFailed {
				t.log.Warn("sonic: EEPROM path lookup failed; using full platform import per op",
					"err", err, "retry", sonicPathsRetry)
			} else {
				t.log.Debug("sonic: EEPROM path lookup failed again", "err", err)
			}
			t.pathsFailed = true
		}
		t.paths = paths
	}
	return t.paths[t.sfpIndex(module)]
}

// resolvePaths asks the worker for every SFP's EEPROM path, keyed by get_sfp
// index. It runs detached from the op's deadline: one short op must not cut
// the lookup off and cost every module a minute of worker fallback.
func (t *sonicTransport) resolvePaths(ctx context.Context) (map[int]string, error) {
	r, err := t.worker.run(context.WithoutCancel(ctx), "ports")
	if err != nil {
		return nil, err
	}
	var byIndex map[string]*string
	if err := json.Unmarshal(r.Paths, &byIndex); err != nil {
		return nil, fmt.Errorf("bad ports reply: %w", err)
	}
	out := make(map[int]string, len(byIndex))
	for k, v := range byIndex {
		if i, err := strconv.Atoi(k); err == nil && i >= 0 && v != nil && *v != "" {
			out[i] = *v
		}
	}
	t.log.Info("sonic: resolved EEPROM paths", "sfps", len(byIndex), "direct", len(out), "worker", len(byIndex)-len(out))
	return out, nil
}

// sfpIndex is the platform's get_sfp index for a module: the module plus the
// platform's base (CONFIG_DB PORT numbering, which xcvrd also uses).
func (t *sonicTransport) sfpIndex(module int) int { return module + t.base() }

// index is the worker's <sfp> argument for a module without a path.
func (t *sonicTransport) index(module int) string { return strconv.Itoa(t.sfpIndex(module)) }

func (t *sonicTransport) read(ctx context.Context, module, page, offset, length int) ([]byte, error) {
	if p := t.path(ctx, module); p != "" {
		return t.optoe.read(ctx, p, page, offset, length)
	}
	pageArg := "-"
	if offset >= 128 {
		pageArg = strconv.Itoa(page)
	}
	r, err := t.worker.run(ctx, "read", t.index(module), pageArg, strconv.Itoa(offset), strconv.Itoa(length))
	if err != nil {
		return nil, err
	}
	b, err := hex.DecodeString(r.Data)
	if err != nil {
		return nil, &transportError{"sonic worker: bad hex: " + err.Error()}
	}
	if len(b) != length {
		return nil, &transportError{fmt.Sprintf("sonic worker: short read %d/%d", len(b), length)}
	}
	return b, nil
}

// write is deliberately unsupported. Every collection routine and remote CMIS
// access is a CDB conversation (cdbCommand); the only caller of a plain write is
// a local CMIS Set (cdbSession.localAccess), which is refused on SONiC because
// xcvrd's CMIS state machine owns the module's control registers (low power,
// lower page byte 26; datapath and lane control, pages 0x10/0x11) and an
// arbitrary write could fight it. A local CMIS Set therefore fails here with
// this error; local reads and remote writes still work.
func (t *sonicTransport) write(context.Context, int, int, int, []byte) error {
	return &transportError{"sonic: standalone writes are not supported; use a CDB conversation"}
}

// asdV1Write runs the 1.x auto-shutdown write (asdV1Transport): Enter
// Password, then a read-modify-write of bit 0 of lower page byte 65, then the
// byte read back. Byte 65 is a Credo vendor control, not one of the registers
// xcvrd's CMIS state machine owns (byte 26, pages 0x10/0x11), so this narrow
// exception leaves write's refusal intact, as eplCommand does for the EPL
// pages. Direct optoe I/O where the module has an EEPROM path, else the
// worker's asd1 op.
func (t *sonicTransport) asdV1Write(ctx context.Context, module int, pw []byte, enable bool) (byte, error) {
	if p := t.path(ctx, module); p != "" {
		win := cdbWindows{statOff: cdbStatOff, statN: cdbStatN, blkOff: cdbBlkOff, blkN: cdbBlkN}
		st, _, err := t.optoe.cdbCommand(ctx, p, cdbLPLPage, 128, pw, win)
		if err != nil {
			return 0, err
		}
		if err := asdPasswordStatus(int(st[0])); err != nil {
			return 0, err
		}
		cur, err := t.optoe.readAt(p, 0, asdControlReg, 1)
		if err != nil {
			return 0, err
		}
		if next := asdControlByte(cur[0], enable); next != cur[0] {
			if err := t.optoe.writeAt(p, 0, asdControlReg, []byte{next}); err != nil {
				return 0, err
			}
		}
		got, err := t.optoe.readAt(p, 0, asdControlReg, 1)
		if err != nil {
			return 0, err
		}
		return got[0], nil
	}
	en := "0"
	if enable {
		en = "1"
	}
	r, err := t.worker.run(ctx, "asd1", t.index(module), hex.EncodeToString(pw), en)
	return asdV1Reply("sonic worker", r, err)
}

// supportsCDB reports that both backends run a whole CDB conversation.
func (t *sonicTransport) supportsCDB() bool { return true }

// cdbCommand runs one CDB conversation and returns the final status byte and
// the reply block.
func (t *sonicTransport) cdbCommand(ctx context.Context, module, page, offset int, cmd []byte, win cdbWindows) ([]byte, []byte, error) {
	if p := t.path(ctx, module); p != "" {
		return t.optoe.cdbCommand(ctx, p, page, offset, cmd, win)
	}
	r, err := t.worker.run(ctx, "cdb", t.index(module), strconv.Itoa(page), strconv.Itoa(offset), hex.EncodeToString(cmd),
		strconv.Itoa(win.statOff), strconv.Itoa(win.blkOff), strconv.Itoa(win.blkN))
	if err != nil {
		return nil, nil, err
	}
	if r.Status == nil {
		return nil, nil, &transportError{"sonic worker: cdb reply missing status"}
	}
	b, err := hex.DecodeString(r.Data)
	if err != nil {
		return nil, nil, &transportError{"sonic worker: bad hex: " + err.Error()}
	}
	if len(b) != win.blkN {
		return nil, nil, &transportError{fmt.Sprintf("sonic worker: short cdb read %d/%d", len(b), win.blkN)}
	}
	return []byte{byte(*r.Status)}, b, nil
}

// eplCommand runs a firmware Write EPL block: the block's data written to the
// EPL pages, then the command naming it. These pages (0xA0..0xAF, upper half)
// are CDB staging pages, not the xcvrd-owned control registers write refuses to
// touch; they are written only here, as part of a firmware block. Direct optoe
// I/O where the module has an EEPROM path, else the worker's eplcdb op.
func (t *sonicTransport) eplCommand(ctx context.Context, module, eplPage int, epl []byte, page, offset int, cmd []byte, win cdbWindows) ([]byte, []byte, error) {
	if eplPage < eplFirstPage || len(epl) == 0 || eplPage+(len(epl)+eplPageSize-1)/eplPageSize > eplFirstPage+eplMaxPages {
		return nil, nil, &transportError{fmt.Sprintf("sonic: EPL data of %d bytes at page 0x%02x is outside pages 0xA0..0xAF", len(epl), eplPage)}
	}
	if p := t.path(ctx, module); p != "" {
		for i := 0; i < len(epl); i += eplPageSize {
			if err := t.optoe.writeAt(p, eplPage+i/eplPageSize, 128, epl[i:min(i+eplPageSize, len(epl))]); err != nil {
				return nil, nil, err
			}
		}
		return t.optoe.cdbCommand(ctx, p, page, offset, cmd, win)
	}
	r, err := t.worker.run(ctx, "eplcdb", t.index(module), strconv.Itoa(page), strconv.Itoa(offset), hex.EncodeToString(cmd),
		strconv.Itoa(win.statOff), strconv.Itoa(win.blkOff), strconv.Itoa(win.blkN), strconv.Itoa(eplPage), hex.EncodeToString(epl))
	if err != nil {
		return nil, nil, err
	}
	if r.Status == nil {
		return nil, nil, &transportError{"sonic worker: cdb reply missing status"}
	}
	b, err := hex.DecodeString(r.Data)
	if err != nil {
		return nil, nil, &transportError{"sonic worker: bad hex: " + err.Error()}
	}
	if len(b) != win.blkN {
		return nil, nil, &transportError{fmt.Sprintf("sonic worker: short cdb read %d/%d", len(b), win.blkN)}
	}
	return []byte{byte(*r.Status)}, b, nil
}
