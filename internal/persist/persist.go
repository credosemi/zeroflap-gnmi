// Package persist is the small on-disk state store: one bbolt file at
// zf-gnmi-data/state.db holding the two pieces of state whose loss on
// restart hurts operators:
//
//   - event-log cursors, so a restart resumes each log where it left off
//     instead of re-reading the module's whole backlog;
//   - operator-set interface modes, so a restart does not drop every interface
//     back to provisioning;
//   - operator-set desired auto-shutdown values, which the collector re-applies
//     to modules that forget them on every reset.
//
// The file is a supervision aid, not a data store: deleting it costs one
// event-log rewind and reverts modes to their defaults. A corrupt or
// unrecognised file is moved aside and replaced with an empty one rather than
// failing startup.
//
// A nil *Store is valid and does nothing, so callers running without a store
// (tests, an unusable zf-gnmi-data/) need no special cases.
package persist

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
	berrors "go.etcd.io/bbolt/errors"

	"github.com/credosemi/zf-gnmi/internal/model"
)

// FileName is the store's name inside zf-gnmi-data/.
const FileName = "state.db"

// schemaVersion is bumped on any incompatible change to the bucket layout or
// value encoding. A file with a different version is moved aside, except the
// versions open migrates (see migrateLocked).
//
// Version 2 keys event-log cursors by module ("iface|target|module") instead of
// by dport ("iface|dport|target").
const schemaVersion = 2

var (
	bucketMeta    = []byte("meta")
	bucketCursors = []byte("event_log_cursors")
	bucketModes   = []byte("operator_state")
	// bucketPortRestores holds SONiC port fields (admin_status, dom_polling) a
	// firmware job changed and must put back, so a restart mid-job
	// restores them. A new bucket needs no schema bump.
	bucketPortRestores = []byte("pending_port_restore")
	// bucketAutoShutdown holds operator-set desired auto-shutdown values per
	// interface ("enabled"/"disabled"). A new bucket needs no schema bump.
	bucketAutoShutdown = []byte("auto_shutdown")
	// bucketOnboarded is the managed-mode onboarding ledger: one record per
	// module serial already onboarded. A new bucket needs no schema bump.
	bucketOnboarded = []byte("onboarded")
	keyVersion      = []byte("schema_version")
)

// openTimeout bounds the wait for bbolt's own file lock. The single-instance
// lock is taken first, so contention here means something else has the file
// open; fail rather than hang.
const openTimeout = 2 * time.Second

// CursorKey identifies an event-log cursor: one per (interface, target,
// module), matching the collector's capture units (one log per module).
type CursorKey struct {
	Iface  string
	Target string
	Module int
}

// Cursor is a persisted event-log position: the last id read and the serial of
// the module it was read from, so a swapped module is detected on load.
// RemoteSerial is the far-end module's serial for a remote-target cursor, or
// empty when it was not known.
type Cursor struct {
	UID          int    `json:"uid"`
	Serial       string `json:"serial"`
	RemoteSerial string `json:"remote_serial,omitempty"`
}

// Store is an open state file. Its methods are safe for concurrent use (bbolt
// serialises writers).
type Store struct {
	db  *bolt.DB
	log *slog.Logger
	// adoptPresent: the store predates the onboarding ledger (an install
	// upgraded from a version without one). See AdoptPresent.
	adoptPresent bool
}

// Open opens (creating if needed) <dir>/state.db. A file whose contents cannot
// be read or that carries an unknown schema version is renamed to
// state.db.corrupt-<unix> and replaced with an empty store. A lock timeout or a
// permission problem is returned as is: the file may be fine, so it is left in
// place.
func Open(dir string, log *slog.Logger) (*Store, error) {
	if log == nil {
		log = slog.Default()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return OpenFile(filepath.Join(dir, FileName), log)
}

// OpenFile opens (creating if needed) the state store at path.
func OpenFile(path string, log *slog.Logger) (*Store, error) {
	if log == nil {
		log = slog.Default()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	s, err := open(path, log)
	if err == nil {
		return s, nil
	}
	if errors.Is(err, berrors.ErrTimeout) || errors.Is(err, os.ErrPermission) {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	aside := fmt.Sprintf("%s.corrupt-%d", path, time.Now().Unix())
	if rerr := os.Rename(path, aside); rerr != nil {
		return nil, fmt.Errorf("open %s: %w (moving it aside failed: %v)", path, err, rerr)
	}
	log.Warn("state store unreadable; moved aside and starting empty", "path", path, "movedTo", aside, "err", err)
	return open(path, log)
}

func open(path string, log *slog.Logger) (*Store, error) {
	db, err := bolt.Open(path, 0o644, &bolt.Options{Timeout: openTimeout})
	if err != nil {
		return nil, err
	}
	var adopt bool
	err = db.Update(func(tx *bolt.Tx) error {
		meta, err := tx.CreateBucketIfNotExists(bucketMeta)
		if err != nil {
			return err
		}
		hadVersion := meta.Get(keyVersion) != nil
		if v := meta.Get(keyVersion); v != nil {
			n, err := strconv.Atoi(string(v))
			if err != nil {
				return fmt.Errorf("schema version %q, want %d", v, schemaVersion)
			}
			if n != schemaVersion {
				if err := migrateLocked(tx, n, log); err != nil {
					return err
				}
				if err := meta.Put(keyVersion, []byte(strconv.Itoa(schemaVersion))); err != nil {
					return err
				}
			}
		} else if err := meta.Put(keyVersion, []byte(strconv.Itoa(schemaVersion))); err != nil {
			return err
		}
		// A store that already has a schema version but no ledger was written by a
		// version without managed mode: its modules are adopted, not onboarded.
		adopt = hadVersion && tx.Bucket(bucketOnboarded) == nil
		for _, b := range [][]byte{bucketCursors, bucketModes, bucketPortRestores, bucketAutoShutdown, bucketOnboarded} {
			if _, err := tx.CreateBucketIfNotExists(b); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db, log: log, adoptPresent: adopt}, nil
}

// migrateLocked upgrades a store at version from to schemaVersion inside tx.
// Any version it does not know returns an error, which moves the file aside.
//
// 1 -> 2: event-log cursors were keyed by dport; version 2 keys them by module.
// The old cursors are dropped (every module's log is read once from its oldest
// entry, which downstream de-duplicates) and operator_state is kept, so
// per-interface operation modes survive the upgrade.
func migrateLocked(tx *bolt.Tx, from int, log *slog.Logger) error {
	switch from {
	case 1:
		if tx.Bucket(bucketCursors) != nil {
			if err := tx.DeleteBucket(bucketCursors); err != nil {
				return err
			}
		}
		log.Info("state store: migrated schema 1 -> 2; event-log cursors re-keyed by module, so every log is re-read once")
		return nil
	default:
		return fmt.Errorf("schema version %d, want %d", from, schemaVersion)
	}
}

// Path is the store's file, or "" for a nil store.
func (s *Store) Path() string {
	if s == nil {
		return ""
	}
	return s.db.Path()
}

// Close closes the file.
func (s *Store) Close() {
	if s == nil {
		return
	}
	if err := s.db.Close(); err != nil {
		s.log.Warn("state store close failed", "err", err)
	}
}

// cursorKey encodes k as "iface|target|module". Interface names and targets
// never contain '|'.
func cursorKey(k CursorKey) []byte {
	return []byte(k.Iface + "|" + k.Target + "|" + strconv.Itoa(k.Module))
}

func parseCursorKey(b []byte) (CursorKey, bool) {
	parts := strings.Split(string(b), "|")
	if len(parts) != 3 {
		return CursorKey{}, false
	}
	module, err := strconv.Atoi(parts[2])
	if err != nil {
		return CursorKey{}, false
	}
	return CursorKey{Iface: parts[0], Target: parts[1], Module: module}, true
}

// Cursors returns every persisted event-log cursor. An entry that does not
// decode is skipped (its log is simply re-read from the oldest entry).
func (s *Store) Cursors() map[CursorKey]Cursor {
	out := map[CursorKey]Cursor{}
	if s == nil {
		return out
	}
	_ = s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketCursors).ForEach(func(k, v []byte) error {
			ck, ok := parseCursorKey(k)
			var c Cursor
			if !ok || json.Unmarshal(v, &c) != nil {
				s.log.Warn("state store: skipping undecodable cursor", "key", string(k))
				return nil
			}
			out[ck] = c
			return nil
		})
	})
	return out
}

// SaveCursors writes cursors in one transaction.
func (s *Store) SaveCursors(cursors map[CursorKey]Cursor) error {
	if s == nil || len(cursors) == 0 {
		return nil
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketCursors)
		for k, c := range cursors {
			v, err := json.Marshal(c)
			if err != nil {
				return err
			}
			if err := b.Put(cursorKey(k), v); err != nil {
				return err
			}
		}
		return nil
	})
}

// DeleteCursor removes one cursor, so its log is next read from the oldest
// entry.
func (s *Store) DeleteCursor(k CursorKey) error {
	if s == nil {
		return nil
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketCursors).Delete(cursorKey(k))
	})
}

// Modes returns every persisted interface mode. An unknown mode value is
// skipped, leaving that interface at its default.
func (s *Store) Modes() map[string]model.OperationMode {
	out := map[string]model.OperationMode{}
	if s == nil {
		return out
	}
	_ = s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketModes).ForEach(func(k, v []byte) error {
			m, ok := model.ParseMode(string(v))
			if !ok {
				s.log.Warn("state store: skipping unknown mode", "interface", string(k), "mode", string(v))
				return nil
			}
			out[string(k)] = m
			return nil
		})
	})
	return out
}

// SetModes writes interface modes in one transaction.
func (s *Store) SetModes(modes map[string]model.OperationMode) error {
	if s == nil || len(modes) == 0 {
		return nil
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketModes)
		for iface, m := range modes {
			if err := b.Put([]byte(iface), []byte(m)); err != nil {
				return err
			}
		}
		return nil
	})
}

// AutoShutdown returns every persisted desired auto-shutdown value. An unknown
// value is skipped, leaving that interface at the configured default.
func (s *Store) AutoShutdown() map[string]model.AutoShutdown {
	out := map[string]model.AutoShutdown{}
	if s == nil {
		return out
	}
	_ = s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketAutoShutdown).ForEach(func(k, v []byte) error {
			a, ok := model.ParseAutoShutdown(string(v))
			if !ok {
				s.log.Warn("state store: skipping unknown auto-shutdown value", "interface", string(k), "value", string(v))
				return nil
			}
			out[string(k)] = a
			return nil
		})
	})
	return out
}

// SetAutoShutdown writes desired auto-shutdown values in one transaction.
func (s *Store) SetAutoShutdown(vals map[string]model.AutoShutdown) error {
	if s == nil || len(vals) == 0 {
		return nil
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketAutoShutdown)
		for iface, v := range vals {
			if err := b.Put([]byte(iface), []byte(v)); err != nil {
				return err
			}
		}
		return nil
	})
}

// PortRestore is a SONiC CONFIG_DB PORT field a firmware job set (SetTo) and
// must put back (Was). Field is empty for admin_status (records written before
// Field existed) or names the field, e.g. dom_polling; an empty Was means the
// field was absent and is deleted on restore. Records are keyed by
// RestoreKey(port, field).
type PortRestore struct {
	Field  string    `json:"field,omitempty"`
	Was    string    `json:"was"`
	SetTo  string    `json:"set_to"`
	Module int       `json:"module"`
	Job    int64     `json:"job"`
	At     time.Time `json:"at"`
}

// RestoreKey is the record key for port's field: the bare port name for
// admin_status, as before Field existed, else "<port>|<field>".
func RestoreKey(port, field string) string {
	if field == "" || field == "admin_status" {
		return port
	}
	return port + "|" + field
}

// SplitRestoreKey is RestoreKey's inverse; field is "admin_status" for a bare
// port name.
func SplitRestoreKey(key string) (port, field string) {
	if p, f, ok := strings.Cut(key, "|"); ok {
		return p, f
	}
	return key, "admin_status"
}

// PortRestores returns the pending port restores, keyed by RestoreKey.
func (s *Store) PortRestores() map[string]PortRestore {
	out := map[string]PortRestore{}
	if s == nil {
		return out
	}
	_ = s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketPortRestores).ForEach(func(k, v []byte) error {
			var r PortRestore
			if err := json.Unmarshal(v, &r); err != nil {
				s.log.Warn("state store: skipping undecodable port restore", "port", string(k), "err", err)
				return nil
			}
			out[string(k)] = r
			return nil
		})
	})
	return out
}

// SetPortRestores records pending port restores in one transaction.
func (s *Store) SetPortRestores(rs map[string]PortRestore) error {
	if s == nil || len(rs) == 0 {
		return nil
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketPortRestores)
		for port, r := range rs {
			v, err := json.Marshal(r)
			if err != nil {
				return err
			}
			if err := b.Put([]byte(port), v); err != nil {
				return err
			}
		}
		return nil
	})
}

// DeletePortRestores clears pending restores once applied.
func (s *Store) DeletePortRestores(ports ...string) error {
	if s == nil || len(ports) == 0 {
		return nil
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketPortRestores)
		for _, p := range ports {
			if err := b.Delete([]byte(p)); err != nil {
				return err
			}
		}
		return nil
	})
}

// Onboarded is one module serial in the onboarding ledger: the interface and
// part number it was onboarded on, when, and when the collector last saw it
// (refreshed while it is present, so a ledger prune drops only serials gone
// for a long time). Canceled marks a serial the operator canceled the onboard
// job for: recorded so it is not onboarded again, though nothing was cleared.
// Adopted marks a serial that was already in place when the install was
// upgraded to a version with the ledger (AdoptPresent): recorded without
// onboarding, so its counters keep their history.
// Failed marks a serial whose onboarding gave up (Reason says why): recorded so
// it is not retried, by a reset or a restart, once the module is being
// collected; an operator onboards it by hand if wanted.
// FarEndsOwed lists the far-end modules onboarding could not reach: each is
// cleared the first time it is seen up.
type Onboarded struct {
	Interface   string    `json:"interface"`
	PartNumber  string    `json:"part_number"`
	At          time.Time `json:"at"`
	LastSeen    time.Time `json:"last_seen"`
	Canceled    bool      `json:"canceled,omitempty"`
	Adopted     bool      `json:"adopted,omitempty"`
	Failed      bool      `json:"failed,omitempty"`
	Reason      string    `json:"reason,omitempty"`
	FarEndsOwed []int     `json:"far_ends_owed,omitempty"`
}

// AdoptPresent reports whether this store predates the onboarding ledger: it
// had a schema version but no ledger when it was opened, so the install was
// upgraded from a version without managed mode. The modules already in place
// then are adopted, entered in the ledger without onboarding, so an upgrade
// does not clear every module's counters at once. It holds for this run only:
// the ledger exists from now on. A new store (or one replaced after it could
// not be read) is a fresh install, and false.
func (s *Store) AdoptPresent() bool {
	return s != nil && s.adoptPresent
}

// Onboarded returns the onboarding ledger, keyed by module serial.
func (s *Store) Onboarded() map[string]Onboarded {
	out := map[string]Onboarded{}
	if s == nil {
		return out
	}
	_ = s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketOnboarded).ForEach(func(k, v []byte) error {
			var o Onboarded
			if err := json.Unmarshal(v, &o); err != nil {
				s.log.Warn("state store: skipping undecodable onboarding record", "serial", string(k), "err", err)
				return nil
			}
			out[string(k)] = o
			return nil
		})
	})
	return out
}

// SetOnboarded records ledger entries, keyed by serial, in one transaction.
func (s *Store) SetOnboarded(recs map[string]Onboarded) error {
	if s == nil || len(recs) == 0 {
		return nil
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketOnboarded)
		for serial, o := range recs {
			v, err := json.Marshal(o)
			if err != nil {
				return err
			}
			if err := b.Put([]byte(serial), v); err != nil {
				return err
			}
		}
		return nil
	})
}

// DeleteOnboarded drops serials from the ledger (a prune).
func (s *Store) DeleteOnboarded(serials ...string) error {
	if s == nil || len(serials) == 0 {
		return nil
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketOnboarded)
		for _, sn := range serials {
			if err := b.Delete([]byte(sn)); err != nil {
				return err
			}
		}
		return nil
	})
}

// Dump returns the store's contents, sorted, for display.
func (s *Store) Dump() model.StateDump {
	d := model.StateDump{Path: s.Path(), Cursors: []model.CursorEntry{}, Modes: []model.ModeEntry{},
		AutoShutdown: []model.AutoShutdownEntry{}, Onboarded: []model.OnboardedEntry{}}
	for serial, o := range s.Onboarded() {
		d.Onboarded = append(d.Onboarded, model.OnboardedEntry{Serial: serial, Interface: o.Interface,
			PartNumber: o.PartNumber, At: o.At, LastSeen: o.LastSeen, Canceled: o.Canceled, Adopted: o.Adopted,
			Failed: o.Failed, Reason: o.Reason})
	}
	sort.Slice(d.Onboarded, func(i, j int) bool { return d.Onboarded[i].Serial < d.Onboarded[j].Serial })
	for iface, v := range s.AutoShutdown() {
		d.AutoShutdown = append(d.AutoShutdown, model.AutoShutdownEntry{Interface: iface, Desired: v})
	}
	sort.Slice(d.AutoShutdown, func(i, j int) bool {
		return ifaceLess(d.AutoShutdown[i].Interface, d.AutoShutdown[j].Interface)
	})
	for k, c := range s.Cursors() {
		d.Cursors = append(d.Cursors, model.CursorEntry{Interface: k.Iface, Target: k.Target, Module: k.Module,
			UID: c.UID, Serial: c.Serial, RemoteSerial: c.RemoteSerial})
	}
	for iface, m := range s.Modes() {
		d.Modes = append(d.Modes, model.ModeEntry{Interface: iface, Mode: m})
	}
	sort.Slice(d.Cursors, func(i, j int) bool {
		a, b := d.Cursors[i], d.Cursors[j]
		if a.Interface != b.Interface {
			return ifaceLess(a.Interface, b.Interface)
		}
		if a.Target != b.Target {
			return a.Target < b.Target
		}
		return a.Module < b.Module
	})
	sort.Slice(d.Modes, func(i, j int) bool { return ifaceLess(d.Modes[i].Interface, d.Modes[j].Interface) })
	return d
}

// ifaceLess orders interface names by their trailing number when they share a
// prefix (swp2 before swp10), falling back to string order.
func ifaceLess(a, b string) bool {
	pa, na := splitNum(a)
	pb, nb := splitNum(b)
	if pa == pb && na >= 0 && nb >= 0 {
		return na < nb
	}
	return a < b
}

func splitNum(s string) (string, int) {
	i := len(s)
	for i > 0 && s[i-1] >= '0' && s[i-1] <= '9' {
		i--
	}
	n, err := strconv.Atoi(s[i:])
	if err != nil {
		return s, -1
	}
	return s[:i], n
}
