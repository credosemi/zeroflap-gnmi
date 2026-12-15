package persist

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/credosemi/zf-gnmi/internal/model"
)

func openT(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(dir, nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s
}

func TestRoundTripSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	s := openT(t, dir)
	k1 := CursorKey{Iface: "swp1", Target: "Local", Module: 0}
	k2 := CursorKey{Iface: "swp1", Target: "Remote", Module: 1}
	if err := s.SaveCursors(map[CursorKey]Cursor{
		k1: {UID: 271, Serial: "CLA2630000390"},
		k2: {UID: 1996, Serial: "CLA2630000390", RemoteSerial: "CLA2630000411"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetModes(map[string]model.OperationMode{"swp1": model.ModeStaging, "swp2": model.ModeDown}); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s = openT(t, dir)
	defer s.Close()
	c := s.Cursors()
	if c[k1] != (Cursor{UID: 271, Serial: "CLA2630000390"}) {
		t.Errorf("local cursor = %+v", c[k1])
	}
	if c[k2] != (Cursor{UID: 1996, Serial: "CLA2630000390", RemoteSerial: "CLA2630000411"}) {
		t.Errorf("remote cursor = %+v", c[k2])
	}
	m := s.Modes()
	if m["swp1"] != model.ModeStaging || m["swp2"] != model.ModeDown || len(m) != 2 {
		t.Errorf("modes = %v", m)
	}

	if err := s.DeleteCursor(k1); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Cursors()[k1]; ok {
		t.Error("deleted cursor still present")
	}
}

func TestCorruptFileMovedAside(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	if err := os.WriteFile(path, []byte(strings.Repeat("not a bolt file ", 512)), 0o644); err != nil {
		t.Fatal(err)
	}
	s := openT(t, dir)
	defer s.Close()
	if err := s.SetModes(map[string]model.OperationMode{"swp1": model.ModeStaging}); err != nil {
		t.Fatalf("fresh store unusable: %v", err)
	}
	aside, _ := filepath.Glob(path + ".corrupt-*")
	if len(aside) != 1 {
		t.Fatalf("corrupt file not moved aside: %v", aside)
	}
}

func TestUnknownSchemaVersionMovedAside(t *testing.T) {
	dir := t.TempDir()
	db, err := bolt.Open(filepath.Join(dir, FileName), 0o644, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucket(bucketMeta)
		if err != nil {
			return err
		}
		return b.Put(keyVersion, []byte("99"))
	}); err != nil {
		t.Fatal(err)
	}
	db.Close()

	s := openT(t, dir)
	defer s.Close()
	if len(s.Modes()) != 0 || len(s.Cursors()) != 0 {
		t.Error("fresh store not empty")
	}
	if aside, _ := filepath.Glob(filepath.Join(dir, FileName) + ".corrupt-*"); len(aside) != 1 {
		t.Fatalf("version-mismatched file not moved aside: %v", aside)
	}
}

// A version-1 file (cursors keyed by dport) is migrated in place: its cursors
// are dropped, its operator modes kept, and it is rewritten as the current
// version rather than moved aside.
func TestSchemaV1Migrated(t *testing.T) {
	dir := t.TempDir()
	db, err := bolt.Open(filepath.Join(dir, FileName), 0o644, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Update(func(tx *bolt.Tx) error {
		meta, err := tx.CreateBucket(bucketMeta)
		if err != nil {
			return err
		}
		if err := meta.Put(keyVersion, []byte("1")); err != nil {
			return err
		}
		cursors, err := tx.CreateBucket(bucketCursors)
		if err != nil {
			return err
		}
		if err := cursors.Put([]byte("swp1|0|Local"), []byte(`{"uid":9,"serial":"A"}`)); err != nil {
			return err
		}
		modes, err := tx.CreateBucket(bucketModes)
		if err != nil {
			return err
		}
		return modes.Put([]byte("swp1"), []byte(model.ModeStaging))
	}); err != nil {
		t.Fatal(err)
	}
	db.Close()

	s := openT(t, dir)
	if len(s.Cursors()) != 0 {
		t.Errorf("v1 cursors survived the migration: %v", s.Cursors())
	}
	if m := s.Modes(); m["swp1"] != model.ModeStaging || len(m) != 1 {
		t.Errorf("modes after migration = %v, want swp1 staging", m)
	}
	if aside, _ := filepath.Glob(filepath.Join(dir, FileName) + ".corrupt-*"); len(aside) != 0 {
		t.Errorf("v1 file moved aside instead of migrated: %v", aside)
	}
	k := CursorKey{Iface: "swp1", Target: "Remote", Module: 1}
	if err := s.SaveCursors(map[CursorKey]Cursor{k: {UID: 3}}); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s = openT(t, dir)
	defer s.Close()
	if c := s.Cursors(); c[k].UID != 3 || len(c) != 1 {
		t.Errorf("cursors after reopening the migrated file = %v", c)
	}
	if m := s.Modes(); m["swp1"] != model.ModeStaging {
		t.Errorf("modes after reopening the migrated file = %v", m)
	}
}

func TestUndecodableEntriesSkipped(t *testing.T) {
	s := openT(t, t.TempDir())
	defer s.Close()
	if err := s.db.Update(func(tx *bolt.Tx) error {
		if err := tx.Bucket(bucketCursors).Put([]byte("bad-key"), []byte(`{"uid":1}`)); err != nil {
			return err
		}
		if err := tx.Bucket(bucketCursors).Put([]byte("swp1|Local|0"), []byte("{")); err != nil {
			return err
		}
		if err := tx.Bucket(bucketCursors).Put([]byte("swp1|Local|x"), []byte(`{"uid":1}`)); err != nil {
			return err
		}
		return tx.Bucket(bucketModes).Put([]byte("swp1"), []byte("bogus"))
	}); err != nil {
		t.Fatal(err)
	}
	if len(s.Cursors()) != 0 || len(s.Modes()) != 0 {
		t.Errorf("undecodable entries returned: %v %v", s.Cursors(), s.Modes())
	}
}

func TestWritesFailAfterClose(t *testing.T) {
	s := openT(t, t.TempDir())
	s.Close()
	if err := s.SetModes(map[string]model.OperationMode{"swp1": model.ModeStaging}); err == nil {
		t.Error("SetModes on a closed store succeeded")
	}
}

func TestNilStoreIsNoOp(t *testing.T) {
	var s *Store
	if s.Path() != "" || len(s.Cursors()) != 0 || len(s.Modes()) != 0 {
		t.Error("nil store returned data")
	}
	if err := s.SaveCursors(map[CursorKey]Cursor{{Iface: "swp1"}: {UID: 1}}); err != nil {
		t.Error(err)
	}
	if err := s.SetModes(map[string]model.OperationMode{"swp1": model.ModeStaging}); err != nil {
		t.Error(err)
	}
	if err := s.DeleteCursor(CursorKey{Iface: "swp1"}); err != nil {
		t.Error(err)
	}
	if d := s.Dump(); d.Path != "" || len(d.Cursors) != 0 || len(d.Modes) != 0 {
		t.Errorf("nil dump = %+v", d)
	}
	s.Close()
}

func TestDumpSorted(t *testing.T) {
	s := openT(t, t.TempDir())
	defer s.Close()
	_ = s.SetModes(map[string]model.OperationMode{"swp10": model.ModeStaging, "swp2": model.ModeStaging, "swp1": model.ModeDown})
	_ = s.SaveCursors(map[CursorKey]Cursor{
		{Iface: "swp10", Target: "Local"}:           {UID: 3},
		{Iface: "swp2", Target: "Remote", Module: 1}: {UID: 2},
		{Iface: "swp2", Target: "Local"}:            {UID: 1},
	})
	d := s.Dump()
	var modes, cursors []string
	for _, m := range d.Modes {
		modes = append(modes, m.Interface)
	}
	for _, c := range d.Cursors {
		cursors = append(cursors, c.Interface+"/"+c.Target)
	}
	if strings.Join(modes, ",") != "swp1,swp2,swp10" {
		t.Errorf("modes order = %v", modes)
	}
	if strings.Join(cursors, ",") != "swp2/Local,swp2/Remote,swp10/Local" {
		t.Errorf("cursors order = %v", cursors)
	}
	if d.Path == "" {
		t.Error("dump has no path")
	}
}

func TestOnboardedLedger(t *testing.T) {
	dir := t.TempDir()
	s := openT(t, dir)
	if len(s.Onboarded()) != 0 {
		t.Fatal("fresh store has onboarded serials")
	}
	at := time.Now().UTC().Truncate(time.Second)
	if err := s.SetOnboarded(map[string]Onboarded{
		"SN2": {Interface: "swp2", PartNumber: "PN", At: at, LastSeen: at},
		"SN1": {Interface: "swp1", PartNumber: "PN", At: at, LastSeen: at, Canceled: true},
	}); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s = openT(t, dir)
	defer s.Close()
	got := s.Onboarded()
	if len(got) != 2 || got["SN2"].Interface != "swp2" || !got["SN2"].At.Equal(at) || !got["SN1"].Canceled {
		t.Fatalf("after reopen %+v", got)
	}
	if d := s.Dump(); len(d.Onboarded) != 2 || d.Onboarded[0].Serial != "SN1" || !d.Onboarded[0].Canceled {
		t.Fatalf("dump %+v", d.Onboarded)
	}
	if err := s.DeleteOnboarded("SN1"); err != nil {
		t.Fatal(err)
	}
	if got := s.Onboarded(); len(got) != 1 {
		t.Fatalf("after delete %+v", got)
	}
	if err := s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketOnboarded).Put([]byte("BAD"), []byte("{"))
	}); err != nil {
		t.Fatal(err)
	}
	if got := s.Onboarded(); len(got) != 1 {
		t.Fatalf("undecodable record not skipped: %+v", got)
	}
	var nilStore *Store
	if nilStore.Onboarded() == nil || nilStore.SetOnboarded(map[string]Onboarded{"x": {}}) != nil ||
		nilStore.DeleteOnboarded("x") != nil || nilStore.Dump().Onboarded == nil {
		t.Fatal("nil store must be safe")
	}
}

func TestPortRestores(t *testing.T) {
	s, err := Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if len(s.PortRestores()) != 0 {
		t.Fatal("fresh store has restores")
	}
	at := time.Now().UTC().Truncate(time.Second)
	if err := s.SetPortRestores(map[string]PortRestore{
		"Ethernet8":  {Was: "up", SetTo: "down", Module: 1, Job: 7, At: at},
		"Ethernet12": {Was: "up", SetTo: "down", Module: 1, Job: 7, At: at},
	}); err != nil {
		t.Fatal(err)
	}
	got := s.PortRestores()
	if len(got) != 2 || got["Ethernet8"].Was != "up" || got["Ethernet8"].Job != 7 || !got["Ethernet8"].At.Equal(at) {
		t.Fatalf("restores %+v", got)
	}
	if err := s.DeletePortRestores("Ethernet8"); err != nil {
		t.Fatal(err)
	}
	if got := s.PortRestores(); len(got) != 1 {
		t.Fatalf("after delete %+v", got)
	}
	var nilStore *Store
	if nilStore.PortRestores() == nil || nilStore.SetPortRestores(map[string]PortRestore{"x": {}}) != nil {
		t.Fatal("nil store must be safe")
	}
}

// admin_status records keep their bare-port key (records written before Field
// existed still restore); other fields get "<port>|<field>".
func TestRestoreKey(t *testing.T) {
	if RestoreKey("Ethernet0", "") != "Ethernet0" || RestoreKey("Ethernet0", "admin_status") != "Ethernet0" ||
		RestoreKey("Ethernet0", "dom_polling") != "Ethernet0|dom_polling" {
		t.Fatal("RestoreKey")
	}
	if p, f := SplitRestoreKey("Ethernet0"); p != "Ethernet0" || f != "admin_status" {
		t.Fatalf("legacy key: %s %s", p, f)
	}
	if p, f := SplitRestoreKey("Ethernet0|dom_polling"); p != "Ethernet0" || f != "dom_polling" {
		t.Fatalf("field key: %s %s", p, f)
	}
}

// TestAdoptPresent: only a store that predates the onboarding ledger (it has a
// schema version but no ledger bucket) reports AdoptPresent, and only on the
// open that adds the ledger. A new store is a fresh install.
func TestAdoptPresent(t *testing.T) {
	dir := t.TempDir()
	s := openT(t, dir)
	if s.AdoptPresent() {
		t.Error("a new store reports AdoptPresent")
	}
	if err := s.SetModes(map[string]model.OperationMode{"swp1": model.ModeProduction}); err != nil {
		t.Fatal(err)
	}
	s.Close()

	// What a version without managed mode left behind: no ledger bucket.
	db, err := bolt.Open(filepath.Join(dir, FileName), 0o644, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Update(func(tx *bolt.Tx) error { return tx.DeleteBucket(bucketOnboarded) }); err != nil {
		t.Fatal(err)
	}
	db.Close()

	s = openT(t, dir)
	if !s.AdoptPresent() {
		t.Error("a store without the ledger does not report AdoptPresent")
	}
	if got := s.Modes()["swp1"]; got != model.ModeProduction {
		t.Errorf("mode after the upgrade = %q, want production kept", got)
	}
	s.Close()

	s = openT(t, dir)
	defer s.Close()
	if s.AdoptPresent() {
		t.Error("AdoptPresent still set on the open after the ledger was added")
	}
	var nilStore *Store
	if nilStore.AdoptPresent() {
		t.Error("nil store reports AdoptPresent")
	}
}
