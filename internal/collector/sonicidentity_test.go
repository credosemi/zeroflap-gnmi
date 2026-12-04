package collector

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeStateDB serves SELECT, HGET and HMGET from a set of hashes, standing in
// for SONiC's STATE_DB. calls counts commands other than SELECT; dropConns
// closes every open connection (a redis restart).
type fakeStateDB struct {
	sock string

	mu     sync.Mutex
	hashes map[string]map[string]string
	conns  []net.Conn
	calls  int
}

func newFakeStateDB(t *testing.T, hashes map[string]map[string]string) *fakeStateDB {
	t.Helper()
	f := &fakeStateDB{sock: filepath.Join(t.TempDir(), "redis.sock"), hashes: hashes}
	ln, err := net.Listen("unix", f.sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close(); f.dropConns() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			f.mu.Lock()
			f.conns = append(f.conns, c)
			f.mu.Unlock()
			go f.serve(c)
		}
	}()
	return f
}

func (f *fakeStateDB) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	for {
		args, err := readCommand(r)
		if err != nil {
			return
		}
		f.mu.Lock()
		cmd := strings.ToUpper(args[0])
		if cmd != "SELECT" {
			f.calls++
		}
		var reply string
		switch cmd {
		case "SELECT":
			reply = "+OK\r\n"
		case "HGET":
			reply = bulk(f.hashes[args[1]], args[2])
		case "HMGET":
			var sb strings.Builder
			fmt.Fprintf(&sb, "*%d\r\n", len(args)-2)
			for _, field := range args[2:] {
				sb.WriteString(bulk(f.hashes[args[1]], field))
			}
			reply = sb.String()
		default:
			reply = "-ERR unknown\r\n"
		}
		f.mu.Unlock()
		fmt.Fprint(c, reply)
	}
}

func bulk(h map[string]string, field string) string {
	v, ok := h[field]
	if !ok {
		return "$-1\r\n"
	}
	return fmt.Sprintf("$%d\r\n%s\r\n", len(v), v)
}

func (f *fakeStateDB) dropConns() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.conns {
		c.Close()
	}
	f.conns = nil
}

func (f *fakeStateDB) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// fakeProc writes a /proc-like tree with one process per cmdline.
func fakeProc(t *testing.T, cmdlines ...[]string) string {
	t.Helper()
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "self"), 0o755) // non-numeric entries are skipped
	for i, args := range cmdlines {
		dir := filepath.Join(root, fmt.Sprint(100+i))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(dir, "cmdline"), []byte(strings.Join(args, "\x00")+"\x00"), 0o644)
	}
	return root
}

var xcvrdCmdline = []string{"python3", "/usr/local/bin/xcvrd", "--enable_sff_mgr", "--dom_temperature_poll_interval", "10"}

// sonicLab is the 7060X6 layout seen on hardware: cage 0 (Ethernet0) holds a
// ZeroFlap module, cage 1 (Ethernet8) is empty, cage 2 (Ethernet16) is inserted but
// xcvrd has not written its INFO yet, cage 3 (Ethernet24) has no STATUS_SW, and
// cage 4 (Ethernet32) has a status value never seen on hardware while a stale
// INFO is still there.
func sonicLab() map[string]map[string]string {
	return map[string]map[string]string{
		"TRANSCEIVER_STATUS_SW|Ethernet0": {"status": "1", "cmis_state": "READY", "error": "N/A"},
		"TRANSCEIVER_INFO|Ethernet0": {
			"manufacturer": "Credo ", "model": "CFZ8D8S2M12AA1HW", "serial": "CO8BA60300855", "vendor_rev": "A1",
		},
		"TRANSCEIVER_STATUS_SW|Ethernet8":  {"status": "0", "error": "N/A"},
		"TRANSCEIVER_STATUS_SW|Ethernet16": {"status": "1"},
		"TRANSCEIVER_STATUS_SW|Ethernet32": {"status": "2"},
		"TRANSCEIVER_INFO|Ethernet32":      {"manufacturer": "Credo", "model": "CFZ8D8S2M12AA1HW", "serial": "OLD"},
	}
}

var sonicLabPorts = map[int]string{0: "Ethernet0", 1: "Ethernet8", 2: "Ethernet16", 3: "Ethernet24", 4: "Ethernet32"}

func newTestSonicIdentity(t *testing.T, f *fakeStateDB, ports map[int]string, proc string) *sonicStateDBIdentity {
	t.Helper()
	db := newSonicDB(f.sock, sonicStateDBID)
	t.Cleanup(db.Close)
	return newSonicStateDBIdentity(db, func() map[int]string { return ports }, proc)
}

func isTransportError(err error) bool {
	var te *transportError
	return errors.As(err, &te)
}

func TestSonicStateDBIdentity(t *testing.T) {
	f := newFakeStateDB(t, sonicLab())
	s := newTestSonicIdentity(t, f, sonicLabPorts, fakeProc(t, []string{"/sbin/init"}, xcvrdCmdline))
	ctx := context.Background()

	got, err := s.identity(ctx, nil, 0)
	if err != nil {
		t.Fatalf("populated cage: %v", err)
	}
	want := cableInfo{present: true, isCredo: true, vendor: "Credo", partNumber: "CFZ8D8S2M12AA1HW", serial: "CO8BA60300855"}
	if got != want {
		t.Fatalf("populated cage: got %+v, want %+v", got, want)
	}

	if got, err := s.identity(ctx, nil, 1); err != nil || got.present {
		t.Fatalf("empty cage (status 0): got %+v err %v, want absent", got, err)
	}
	if _, err := s.identity(ctx, nil, 2); !isTransportError(err) {
		t.Fatalf("status 1 without INFO: err %v, want transportError", err)
	}
	if _, err := s.identity(ctx, nil, 3); !isTransportError(err) {
		t.Fatalf("no STATUS_SW: err %v, want transportError", err)
	}
	if got, err := s.identity(ctx, nil, 4); !isTransportError(err) || got.serial != "" {
		t.Fatalf("unexpected status: got %+v err %v, want transportError and no stale INFO", got, err)
	}
	if got, err := s.identity(ctx, nil, 9); err != nil || got.present {
		t.Fatalf("module not in the port map: got %+v err %v, want absent", got, err)
	}
}

func TestSonicStateDBIdentityNonCredo(t *testing.T) {
	f := newFakeStateDB(t, map[string]map[string]string{
		"TRANSCEIVER_STATUS_SW|Ethernet0": {"status": "1"},
		"TRANSCEIVER_INFO|Ethernet0":      {"manufacturer": "Other Optics", "model": "X", "serial": "S1"},
	})
	s := newTestSonicIdentity(t, f, map[int]string{0: "Ethernet0"}, fakeProc(t, xcvrdCmdline))
	got, err := s.identity(context.Background(), nil, 0)
	if err != nil || !got.present || got.isCredo || got.vendor != "Other Optics" {
		t.Fatalf("got %+v err %v, want a present non-Credo module", got, err)
	}
}

// TestSonicStateDBIdentityNeedsXcvrd: TRANSCEIVER_INFO outlives xcvrd, so
// without an xcvrd process identity fails without asking redis at all.
func TestSonicStateDBIdentityNeedsXcvrd(t *testing.T) {
	f := newFakeStateDB(t, sonicLab())
	s := newTestSonicIdentity(t, f, sonicLabPorts, fakeProc(t, []string{"/sbin/init"}, []string{"pgrep", "-af", "xcvrd"}))
	if _, err := s.identity(context.Background(), nil, 0); !isTransportError(err) {
		t.Fatalf("err %v, want transportError", err)
	}
	if n := f.callCount(); n != 0 {
		t.Fatalf("%d redis calls with xcvrd down, want 0", n)
	}
}

func TestSonicStateDBIdentityNoPortMap(t *testing.T) {
	f := newFakeStateDB(t, sonicLab())
	s := newTestSonicIdentity(t, f, nil, fakeProc(t, xcvrdCmdline))
	if _, err := s.identity(context.Background(), nil, 0); !isTransportError(err) {
		t.Fatalf("err %v, want transportError when CONFIG_DB could not be read", err)
	}
}

// TestSonicStateDBIdentityRedial: a dropped connection fails one call and the
// next one redials.
func TestSonicStateDBIdentityRedial(t *testing.T) {
	f := newFakeStateDB(t, sonicLab())
	s := newTestSonicIdentity(t, f, sonicLabPorts, fakeProc(t, xcvrdCmdline))
	ctx := context.Background()
	if _, err := s.identity(ctx, nil, 0); err != nil {
		t.Fatal(err)
	}
	f.dropConns()
	if _, err := s.identity(ctx, nil, 0); !isTransportError(err) {
		t.Fatalf("after the server dropped the connection: err %v, want transportError", err)
	}
	if got, err := s.identity(ctx, nil, 0); err != nil || got.serial != "CO8BA60300855" {
		t.Fatalf("after redial: got %+v err %v", got, err)
	}
}

func TestSonicStateDBIdentityServerDown(t *testing.T) {
	db := newSonicDB(filepath.Join(t.TempDir(), "none.sock"), sonicStateDBID)
	s := newSonicStateDBIdentity(db, func() map[int]string { return sonicLabPorts }, fakeProc(t, xcvrdCmdline))
	if _, err := s.identity(context.Background(), nil, 0); !isTransportError(err) {
		t.Fatalf("err %v, want transportError", err)
	}
}

// TestSonicDBWaitRespectsContext: a caller queued behind a call that holds the
// connection (a stuck redis) gives up when its own context ends.
func TestSonicDBWaitRespectsContext(t *testing.T) {
	db := newSonicDB(filepath.Join(t.TempDir(), "none.sock"), sonicStateDBID)
	db.slot <- struct{}{} // another call in progress
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, _, err := db.hget(ctx, "k", "f"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err %v, want context.DeadlineExceeded", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("waited %v for the connection, want about 50ms", d)
	}
	<-db.slot
}

// TestSonicStateDBIdentityClose: Close drops the held connection; a later
// call redials.
func TestSonicStateDBIdentityClose(t *testing.T) {
	f := newFakeStateDB(t, sonicLab())
	s := newTestSonicIdentity(t, f, sonicLabPorts, fakeProc(t, xcvrdCmdline))
	if _, err := s.identity(context.Background(), nil, 0); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s.db.c != nil {
		t.Fatal("connection still held after Close")
	}
	if _, err := s.identity(context.Background(), nil, 0); err != nil {
		t.Fatalf("after Close: %v", err)
	}
}

// TestXcvrdCheckCached: the process check is reused for xcvrdCheckTTL, then
// redone.
func TestXcvrdCheckCached(t *testing.T) {
	proc := fakeProc(t, xcvrdCmdline)
	s := newSonicStateDBIdentity(nil, nil, proc)
	now := time.Unix(1000, 0)
	s.now = func() time.Time { return now }
	if !s.xcvrdRunning() {
		t.Fatal("xcvrd not found")
	}
	os.RemoveAll(filepath.Join(proc, "100"))
	if !s.xcvrdRunning() {
		t.Fatal("cached answer not reused within the TTL")
	}
	now = now.Add(xcvrdCheckTTL)
	if s.xcvrdRunning() {
		t.Fatal("still running after the TTL with the process gone")
	}
}

func TestXcvrdProcessExists(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want bool
	}{
		{"python running xcvrd", xcvrdCmdline, true},
		{"xcvrd as the program", []string{"/usr/local/bin/xcvrd"}, true},
		{"interpreter flags first", []string{"/usr/bin/python3", "-u", "-W", "ignore", "/usr/local/bin/xcvrd"}, true},
		{"as a module", []string{"python3", "-m", "xcvrd"}, true},
		{"inline code", []string{"python3", "-c", "xcvrd"}, false},
		{"python running another daemon", []string{"python3", "-u", "/usr/local/bin/psud"}, false},
		{"pgrep naming xcvrd", []string{"pgrep", "-af", "xcvrd"}, false},
		{"editor on the script", []string{"vim", "/usr/local/bin/xcvrd"}, false},
		{"other daemon", []string{"python3", "/usr/local/bin/psud"}, false},
	} {
		if got := xcvrdProcessExists(fakeProc(t, tc.args)); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
	if xcvrdProcessExists(filepath.Join(t.TempDir(), "missing")) {
		t.Error("missing proc root reported xcvrd running")
	}
}

// TestSonicStateDBDrivesCheck: the module check takes identity from STATE_DB
// and, for an empty cage, never enters a bus transaction.
func TestSonicStateDBDrivesCheck(t *testing.T) {
	f := newFakeStateDB(t, sonicLab())
	s := newTestSonicIdentity(t, f, sonicLabPorts, fakeProc(t, xcvrdCmdline))
	p := cablePolicy{now: time.Now, stateTTL: time.Minute, ident: s}

	ft := newFakeTransport()
	ft.setCable("CREDO", "CFZ8D8S2M12AA1HW")
	e, read, _, err := p.check(context.Background(), ft, 0, cableEntry{}, noTx)
	if err != nil || !read {
		t.Fatalf("populated cage: read=%v err=%v", read, err)
	}
	if !e.info.present || !e.info.isCredo || e.info.serial != "CO8BA60300855" {
		t.Fatalf("identity not from STATE_DB: %+v", e.info)
	}

	failTx := func(context.Context, func() error) error {
		t.Fatal("empty cage entered a bus transaction")
		return nil
	}
	e, _, _, err = p.check(context.Background(), ft, 1, cableEntry{}, failTx)
	if err != nil || e.info.present {
		t.Fatalf("empty cage: %+v err %v", e.info, err)
	}
}
