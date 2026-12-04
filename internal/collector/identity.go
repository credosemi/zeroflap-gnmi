package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/credosemi/zf-gnmi/internal/config"
)

// identitySource answers, for one platform, whether a module is in its cage and
// which cable it is: presence, vendor, part number and serial. It is separate
// from the register transport so a platform that already tracks its cages
// (EOS's inventory, SONiC's STATE_DB) can answer without reading the module.
// The module check calls it on every identity re-read; the heavier state (power
// state, datapaths, telemetry and event-log versions) still comes from the
// module's own registers (completeModuleState), and only when identity changes
// or stateTTL expires.
type identitySource interface {
	identity(ctx context.Context, t registerTransport, module int) (cableInfo, error)
	name() string
	// usesBus reports whether identity reads the module, and so must run inside
	// the module check's bus transaction (an op slot). A source that does not
	// is read before the transaction, which is then entered only when the
	// module's state has to be read.
	usesBus() bool
}

// newIdentitySource picks the platform's identity source: EOS's transceiver
// inventory on EOS (either transport), xcvrd's STATE_DB tables on SONiC (any
// transport), the module's own page 0 on Cumulus. ports is the SONiC port map
// (module -> first logical interface); other platforms ignore it.
func newIdentitySource(cfg *config.Config, ports func() map[int]string) identitySource {
	switch {
	case cfg.IsEOS():
		return newEOSInventoryIdentity(cfg.EosCli, cfg.EosLinecard, max(cfg.ProbeInterval/2, time.Second), cfg.OpTimeout)
	case cfg.IsSONiC():
		sock, db := sonicDBConfig(sonicDBConfigPath, "STATE_DB")
		return newSonicStateDBIdentity(newSonicDB(sock, db), ports, procRoot)
	}
	return registerIdentity{}
}

// registerIdentity reads identity from the module itself with one CMIS page 0
// read (readCableInfo). Cumulus uses it on both register paths: on sysfs that
// read is the kernel's EEPROM image, and the cheap sx_core present flag and
// carrier_changes counter (presence.go) only decide when to read it early.
type registerIdentity struct{}

func (registerIdentity) identity(ctx context.Context, t registerTransport, module int) (cableInfo, error) {
	return readCableInfo(ctx, t, module)
}

func (registerIdentity) name() string { return "register" }

func (registerIdentity) usesBus() bool { return true }

// eosInventoryIdentity reads identity from EOS's own transceiver inventory
// (`show inventory | json`), so the module is not touched at all. One CLI call answers for every cage and costs ~120 ms
// (measured on a 7060X6), so all workers share one result, re-read at most every
// maxAge. Slot N is the cage EthernetN, module N-1. It reads no module, so the
// module check calls it outside its bus transaction.
type eosInventoryIdentity struct {
	run      func(ctx context.Context) ([]byte, error)
	linecard string
	maxAge   time.Duration
	now      func() time.Time

	// mu guards the fields below. It is never held across the CLI call: workers
	// that come due together share the one read in flight and wait on its done
	// channel, so each can still give up when its own context ends.
	mu     sync.Mutex
	flight *inventoryFlight // read in progress; nil = none
	readAt time.Time        // when slots (or err) was read; zero = never
	slots  map[string]eosXcvrSlot
	err    error // last failed read, reused until readErrHold has passed
}

// inventoryFlight is one CLI read shared by every caller that arrives while it
// runs. slots and err are set before done is closed.
type inventoryFlight struct {
	done  chan struct{}
	slots map[string]eosXcvrSlot
	err   error
}

// eosXcvrSlot is one entry of show inventory's xcvrSlots. An empty cage is
// either omitted or listed with mfgName "Not Present" (or blank), depending on
// the slot and EOS release.
type eosXcvrSlot struct {
	MfgName   string `json:"mfgName"`
	ModelName string `json:"modelName"`
	SerialNum string `json:"serialNum"`
}

func newEOSInventoryIdentity(cli, linecard string, maxAge, timeout time.Duration) *eosInventoryIdentity {
	return &eosInventoryIdentity{
		run: func(ctx context.Context) ([]byte, error) {
			ctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			return exec.CommandContext(ctx, cli, "-p", "15", "-c", "show inventory | json").Output()
		},
		linecard: linecard,
		maxAge:   maxAge,
		now:      time.Now,
	}
}

func (s *eosInventoryIdentity) name() string { return "eos-inventory" }

func (s *eosInventoryIdentity) usesBus() bool { return false }

func (s *eosInventoryIdentity) identity(ctx context.Context, _ registerTransport, module int) (cableInfo, error) {
	slots, err := s.inventory(ctx)
	if err != nil {
		return cableInfo{}, err
	}
	slot, ok := slots[s.slotKey(module)]
	vendor := strings.TrimSpace(slot.MfgName)
	if !ok || vendor == "" || strings.EqualFold(vendor, "Not Present") {
		return cableInfo{present: false}, nil // empty cage
	}
	return cableInfo{
		present:    true,
		isCredo:    strings.Contains(strings.ToUpper(vendor), "CREDO"),
		vendor:     vendor,
		partNumber: strings.TrimSpace(slot.ModelName),
		serial:     strings.TrimSpace(slot.SerialNum),
	}, nil
}

// slotKey is the xcvrSlots key for a module: its cage number, prefixed by the
// linecard on a modular system (not yet checked on a chassis).
func (s *eosInventoryIdentity) slotKey(module int) string {
	if s.linecard != "" {
		return fmt.Sprintf("%s/%d", s.linecard, module+1)
	}
	return strconv.Itoa(module + 1)
}

// inventory returns xcvrSlots, re-running the CLI once the last read is older
// than maxAge. A failed read is a transportError (the module check holds it like
// a failed register read) and is reused for readErrHold, so 64 workers coming
// due during an outage don't each run the CLI.
//
// Callers that arrive while a read is running wait for it instead of starting
// their own. The read runs detached from the caller that started it (still
// bounded by the CLI timeout), so cancelling that one caller neither fails the
// read for the others nor leaves it uncached. A waiting caller whose ctx ends
// returns ctx.Err() at once, which the module check treats as cut short.
func (s *eosInventoryIdentity) inventory(ctx context.Context) (map[string]eosXcvrSlot, error) {
	s.mu.Lock()
	now := s.now()
	if !s.readAt.IsZero() {
		if s.err != nil && now.Sub(s.readAt) < readErrHold {
			err := s.err
			s.mu.Unlock()
			return nil, err
		}
		if s.err == nil && now.Sub(s.readAt) < s.maxAge {
			slots := s.slots
			s.mu.Unlock()
			return slots, nil
		}
	}
	f := s.flight
	if f == nil {
		f = &inventoryFlight{done: make(chan struct{})}
		s.flight = f
		go s.fetch(context.WithoutCancel(ctx), f, now)
	}
	s.mu.Unlock()

	select {
	case <-f.done:
		return f.slots, f.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// fetch runs one CLI read for flight f, caches its result as read at at, and
// releases f's waiters.
func (s *eosInventoryIdentity) fetch(ctx context.Context, f *inventoryFlight, at time.Time) {
	slots, err := s.read(ctx)
	s.mu.Lock()
	s.readAt, s.slots, s.err = at, slots, err
	s.flight = nil
	f.slots, f.err = slots, err
	s.mu.Unlock()
	close(f.done)
}

func (s *eosInventoryIdentity) read(ctx context.Context) (map[string]eosXcvrSlot, error) {
	out, err := s.run(ctx)
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(bytes.TrimSpace(ee.Stderr)) > 0 {
			err = fmt.Errorf("%w: %s", err, bytes.TrimSpace(ee.Stderr))
		}
		return nil, &transportError{"eos: show inventory: " + err.Error()}
	}
	var inv struct {
		XcvrSlots map[string]eosXcvrSlot `json:"xcvrSlots"`
	}
	if err := json.Unmarshal(out, &inv); err != nil {
		return nil, &transportError{"eos: show inventory: " + err.Error()}
	}
	if inv.XcvrSlots == nil {
		inv.XcvrSlots = map[string]eosXcvrSlot{}
	}
	return inv.XcvrSlots, nil
}

// procRoot is where the xcvrd process check looks for processes. pmon's
// processes share the host's PID namespace, so xcvrd is visible from the host.
const procRoot = "/proc"

// xcvrdCheckTTL is how long one xcvrd process check is reused, so 64 workers
// coming due together scan /proc once.
const xcvrdCheckTTL = 5 * time.Second

// sonicStateDBIdentity reads identity from what xcvrd has published to STATE_DB
// rather than from the module, so identity checks add no bus traffic. Per
// cage it reads the first logical port's TRANSCEIVER_STATUS_SW status (1 =
// present, 0 = empty) and, when present, TRANSCEIVER_INFO's manufacturer,
// model and serial.
//
// TRANSCEIVER_INFO outlives xcvrd (a stop leaves it, unchanged and
// timestampless), so it is only trusted while xcvrd is running: an xcvrd
// process exists and STATUS_SW, which a clean stop deletes and a start
// restores within seconds, has the port. Otherwise identity fails with a
// transportError, like a failed EOS inventory read; there is no fallback to
// the module's own page 0. A running-but-hung xcvrd is not detected.
type sonicStateDBIdentity struct {
	db    *sonicDB
	ports func() map[int]string // module -> first logical interface (CONFIG_DB PORT)
	proc  string                // process root for the xcvrd check
	now   func() time.Time

	mu        sync.Mutex
	checkedAt time.Time // when running was last determined; zero = never
	running   bool
}

func newSonicStateDBIdentity(db *sonicDB, ports func() map[int]string, proc string) *sonicStateDBIdentity {
	return &sonicStateDBIdentity{db: db, ports: ports, proc: proc, now: time.Now}
}

func (s *sonicStateDBIdentity) name() string { return "sonic-statedb" }

func (s *sonicStateDBIdentity) usesBus() bool { return false }

func (s *sonicStateDBIdentity) identity(ctx context.Context, _ registerTransport, module int) (cableInfo, error) {
	if !s.xcvrdRunning() {
		return cableInfo{}, &transportError{"sonic: xcvrd not running"}
	}
	ports := s.ports()
	if len(ports) == 0 {
		return cableInfo{}, &transportError{"sonic: no CONFIG_DB port map"}
	}
	port, ok := ports[module]
	if !ok {
		return cableInfo{present: false}, nil // CONFIG_DB has no such cage
	}
	status, ok, err := s.db.hget(ctx, "TRANSCEIVER_STATUS_SW|"+port, "status")
	if err != nil {
		return cableInfo{}, &transportError{"sonic: state_db: " + err.Error()}
	}
	if !ok {
		return cableInfo{}, &transportError{"sonic: xcvrd has not published " + port + " yet"}
	}
	switch strings.TrimSpace(status) {
	case "1":
	case "0":
		return cableInfo{present: false}, nil // empty cage
	default:
		// Not a value seen on hardware: don't read INFO, which may describe a
		// cable that is no longer there.
		return cableInfo{}, &transportError{fmt.Sprintf("sonic: unexpected TRANSCEIVER_STATUS_SW status %q for %s", status, port)}
	}
	vals, found, err := s.db.hmget(ctx, "TRANSCEIVER_INFO|"+port, "manufacturer", "model", "serial")
	if err != nil {
		return cableInfo{}, &transportError{"sonic: state_db: " + err.Error()}
	}
	if !found[0] && !found[1] && !found[2] {
		return cableInfo{}, &transportError{"sonic: xcvrd has no TRANSCEIVER_INFO for " + port + " yet"}
	}
	vendor := strings.TrimSpace(vals[0])
	return cableInfo{
		present:    true,
		isCredo:    strings.Contains(strings.ToUpper(vendor), "CREDO"),
		vendor:     vendor,
		partNumber: strings.TrimSpace(vals[1]),
		serial:     strings.TrimSpace(vals[2]),
	}, nil
}

// xcvrdRunning reports whether an xcvrd process exists, reusing the last
// answer for xcvrdCheckTTL.
func (s *sonicStateDBIdentity) xcvrdRunning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if s.checkedAt.IsZero() || now.Sub(s.checkedAt) >= xcvrdCheckTTL {
		s.running, s.checkedAt = xcvrdProcessExists(s.proc), now
	}
	return s.running
}

// xcvrdProcessExists scans root/<pid>/cmdline for a process that runs xcvrd
// (runsXcvrd).
func xcvrdProcessExists(root string) bool {
	ents, err := os.ReadDir(root)
	if err != nil {
		return false
	}
	for _, e := range ents {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join(root, e.Name(), "cmdline"))
		if err != nil || len(b) == 0 {
			continue
		}
		if runsXcvrd(strings.Split(strings.TrimRight(string(b), "\x00"), "\x00")) {
			return true
		}
	}
	return false
}

// runsXcvrd reports whether a command line runs xcvrd: the program itself
// (argv[0] named xcvrd), or a Python interpreter whose script is xcvrd (as pmon
// starts it: python3 /usr/local/bin/xcvrd ..., possibly with interpreter flags
// such as -u first) or whose module is xcvrd (-m xcvrd). Only the interpreter's
// own options are skipped, so a `pgrep xcvrd` or an editor open on the script
// does not count.
func runsXcvrd(args []string) bool {
	if path.Base(args[0]) == "xcvrd" {
		return true
	}
	if !strings.HasPrefix(path.Base(args[0]), "python") {
		return false
	}
	for i := 1; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-m":
			return i+1 < len(args) && args[i+1] == "xcvrd"
		case a == "-c":
			return false // inline code, no script
		case a == "-W" || a == "-X" || a == "-Q":
			i++ // option with a separate value
		case strings.HasPrefix(a, "-"):
			// interpreter flag (-u, -O, -B, -Wignore, ...)
		default:
			return path.Base(a) == "xcvrd" // the script
		}
	}
	return false
}

// Close releases the STATE_DB connection.
func (s *sonicStateDBIdentity) Close() {
	if s.db != nil {
		s.db.Close()
	}
}
