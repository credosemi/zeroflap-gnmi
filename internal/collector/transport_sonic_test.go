package collector

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeOptoeFS presents a fakeTransport module as an optoe EEPROM device file:
// one linear image where bytes 0..127 are lower memory and upper page P is at
// P*128 + 128..255, exactly as the driver lays it out.
type fakeOptoeFS struct {
	ft    *fakeTransport
	path  string
	opens int
}

type fakeOptoeFile struct{ fs *fakeOptoeFS }

func (f *fakeOptoeFS) OpenFile(name string, _ int) (sysfsFile, error) {
	if name != f.path {
		return nil, os.ErrNotExist
	}
	f.opens++
	return &fakeOptoeFile{fs: f}, nil
}

func linearToPage(off int64) (page, offset int) {
	if off < 128 {
		return 0, int(off)
	}
	return int(off/128) - 1, 128 + int(off%128)
}

func (f *fakeOptoeFile) ReadAt(p []byte, off int64) (int, error) {
	page, offset := linearToPage(off)
	b, err := f.fs.ft.read(context.Background(), 0, page, offset, len(p))
	if err != nil {
		return 0, err
	}
	return copy(p, b), nil
}

func (f *fakeOptoeFile) WriteAt(p []byte, off int64) (int, error) {
	page, offset := linearToPage(off)
	if err := f.fs.ft.write(context.Background(), 0, page, offset, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (f *fakeOptoeFile) Close() error { return nil }

// newTestSonic builds a sonicTransport whose worker is the argv-logging stub
// and whose module 0 has an optoe path served by a fake module; module 15 has
// no path and takes the worker fallback.
func newTestSonic(t *testing.T) (*sonicTransport, *fakeOptoeFS, string) {
	t.Helper()
	return newTestSonicBase(t, nil)
}

// newTestSonicBase is newTestSonic with the platform's get_sfp base of module 0
// (nil = 1).
func newTestSonicBase(t *testing.T, base func() int) (*sonicTransport, *fakeOptoeFS, string) {
	t.Helper()
	python, logPath := fakeCmisRegPython(t)
	ft := newFakeTransport()
	ft.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	fs := &fakeOptoeFS{ft: ft, path: filepath.Join(t.TempDir(), "41-0050", "eeprom")}
	t.Setenv("OPTOE_PATH", fs.path)
	tr, err := newSonicTransport(python, fs, base, nil)
	if err != nil {
		t.Fatalf("newSonicTransport: %v", err)
	}
	t.Cleanup(tr.Close)
	return tr, fs, logPath
}

var testWin = cdbWindows{statOff: cdbStatOff, statN: cdbStatN, blkOff: cdbBlkOff, blkN: cdbBlkN}

// TestSonicDirectCDB runs a telemetry conversation on a module with an optoe
// path: one "ports" lookup, then no worker at all -- the whole conversation is
// direct file I/O against the fake module, and the reply decodes.
func TestSonicDirectCDB(t *testing.T) {
	tr, fs, logPath := newTestSonic(t)
	s := newCDBSession(tr, 0)
	tel, err := s.telemetry(context.Background(), false, true, 0, 1)
	if err != nil {
		t.Fatalf("telemetry: %v", err)
	}
	if tel == nil {
		t.Fatal("nil telemetry")
	}
	if lines := readLines(t, logPath); len(lines) != 1 || lines[0] != "ports" {
		t.Fatalf("worker argv = %v, want only the one-time ports lookup", lines)
	}
	if fs.opens == 0 {
		t.Fatal("no direct EEPROM file access")
	}
	if fs.ft.writes != 2 {
		t.Errorf("writes = %d, want 2 (payload, then CMDID)", fs.ft.writes)
	}
}

// TestSonicDirectUpperPage0RestoresPage asserts an upper-page-0 read checks
// the page register and is served directly.
func TestSonicDirectRead(t *testing.T) {
	tr, fs, _ := newTestSonic(t)
	info, err := readCableInfo(context.Background(), tr, 0)
	if err != nil {
		t.Fatalf("readCableInfo: %v", err)
	}
	if info.vendor != "CREDO" {
		t.Errorf("vendor = %q", info.vendor)
	}
	if fs.opens < 2 {
		t.Errorf("opens = %d, want page-register check plus the identity read", fs.opens)
	}
}

// TestSonicWorkerFallbackCDB asserts a module without an optoe path runs its
// conversation through one worker process addressed by 1-based SFP index.
func TestSonicWorkerFallbackCDB(t *testing.T) {
	tr, _, logPath := newTestSonic(t)
	cmd := []byte{0x80, 0x00, 0, 0, 3, 0x7b, 0, 0, 0, 0, 0}
	st, blk, err := tr.cdbCommand(context.Background(), 15, cdbLPLPage, 128, cmd, testWin)
	if err != nil {
		t.Fatalf("cdbCommand: %v", err)
	}
	if len(st) != 1 || st[0] != cdbSuccess {
		t.Fatalf("status = %x, want 0x01", st)
	}
	if rlp, err := newCDBSession(tr, 15).validateReply(cmd, blk); err != nil || len(rlp) != 4 {
		t.Fatalf("validateReply: %v (rlp %x)", err, rlp)
	}
	lines := readLines(t, logPath)
	if len(lines) != 2 || lines[0] != "ports" {
		t.Fatalf("want one ports lookup then one worker run, got %v", lines)
	}
	want := "cdb 16 159 128 8000000003" // op, 1-based sfp index, page, offset, cmd prefix
	if !strings.HasPrefix(lines[1], want) || !strings.HasSuffix(lines[1], " 37 128 128") {
		t.Errorf("worker argv = %q, want prefix %q and status/blk window 37 128 128", lines[1], want)
	}
}

// TestSonicWorkerFallbackRead asserts the fallback read passes "-" for a
// lower-page read and the page for an upper one.
func TestSonicWorkerFallbackRead(t *testing.T) {
	tr, _, logPath := newTestSonic(t)
	ctx := context.Background()
	if b, err := tr.read(ctx, 15, 0, 0, 4); err != nil || len(b) != 4 {
		t.Fatalf("lower read: %v (%d bytes)", err, len(b))
	}
	if b, err := tr.read(ctx, 15, 0, 129, 53); err != nil || len(b) != 53 {
		t.Fatalf("upper read: %v (%d bytes)", err, len(b))
	}
	lines := readLines(t, logPath)
	if len(lines) != 3 || lines[0] != "ports" || lines[1] != "read 16 - 0 4" || lines[2] != "read 16 0 129 53" {
		t.Errorf("argv = %v", lines)
	}
}

// TestSonicZeroBasedPlatform: on a platform whose get_sfp (and CONFIG_DB PORT
// index) counts from 0, module m is SFP index m for both the path map and the
// worker fallback, so the two paths address the same cage.
func TestSonicZeroBasedPlatform(t *testing.T) {
	tr, fs, logPath := newTestSonicBase(t, func() int { return 0 })
	ctx := context.Background()
	if _, err := tr.read(ctx, 1, 0, 0, 4); err != nil {
		t.Fatalf("module 1 read: %v", err)
	}
	if fs.opens == 0 {
		t.Error("module 1 (SFP index 1) should use its optoe path")
	}
	if _, err := tr.read(ctx, 15, 0, 0, 4); err != nil {
		t.Fatalf("module 15 read: %v", err)
	}
	if _, err := tr.read(ctx, 0, 0, 0, 4); err != nil {
		t.Fatalf("module 0 read: %v", err)
	}
	lines := readLines(t, logPath)
	if len(lines) != 3 || lines[0] != "ports" || lines[1] != "read 15 - 0 4" || lines[2] != "read 0 - 0 4" {
		t.Errorf("argv = %v, want ports then fallback reads at SFP indexes 15 and 0", lines)
	}
}

// TestSonicPathLookupFailureHeld: a failed EEPROM path lookup is not re-run
// before every op; ops take the worker fallback until the retry time.
func TestSonicPathLookupFailureHeld(t *testing.T) {
	t.Setenv("PORTS_FAIL", "1")
	tr, _, logPath := newTestSonic(t)
	ctx := context.Background()
	for range 3 {
		if _, err := tr.read(ctx, 0, 0, 0, 4); err != nil {
			t.Fatalf("read: %v", err)
		}
	}
	lines := readLines(t, logPath)
	want := []string{"ports", "read 1 - 0 4", "read 1 - 0 4", "read 1 - 0 4"}
	if strings.Join(lines, "|") != strings.Join(want, "|") {
		t.Errorf("argv = %v, want %v", lines, want)
	}
	if !tr.pathsRetryAt.After(time.Now()) {
		t.Error("failed lookup should be held until a later retry time")
	}
}

// TestSonicWorkerErrorIsTransportError asserts a worker-reported error surfaces
// as a retryable transportError carrying the worker's message.
func TestSonicWorkerErrorIsTransportError(t *testing.T) {
	tr, _, _ := newTestSonic(t)
	_, err := tr.worker.run(context.Background(), "busy")
	var te *transportError
	if err == nil || !asTransportError(err, &te) || !strings.Contains(te.msg, "controller busy") {
		t.Fatalf("want transportError with worker message, got %v", err)
	}
}

func TestSonicWriteUnsupported(t *testing.T) {
	tr, _, logPath := newTestSonic(t)
	if err := tr.write(context.Background(), 0, cdbLPLPage, 128, []byte{1}); err == nil {
		t.Fatal("write: want error")
	}
	if _, err := os.Stat(logPath); err == nil {
		t.Error("write must not spawn a worker")
	}
}

// TestWorkerRunnerCloseRefusesNewRuns asserts no worker starts after Close and
// that Close returns promptly when nothing is in flight.
func TestWorkerRunnerCloseRefusesNewRuns(t *testing.T) {
	tr, _, logPath := newTestSonic(t)
	start := time.Now()
	tr.Close()
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("Close with no workers took %v", d)
	}
	if _, err := tr.read(context.Background(), 15, 0, 0, 4); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("read after Close: want closed error, got %v", err)
	}
	if _, err := os.Stat(logPath); err == nil {
		t.Error("no worker may run after Close")
	}
}

// TestOptoeOffset pins the optoe linear layout.
func TestOptoeOffset(t *testing.T) {
	cases := []struct {
		page, offset int
		want         int64
	}{
		{0, 0, 0}, {0, 127, 127}, {0, 128, 128}, {0, 255, 255},
		{1, 128, 256}, {0x9F, 128, 0x9F*128 + 128}, {0x9F, 255, 0x9F*128 + 255},
	}
	for _, c := range cases {
		if got := optoeOffset(c.page, c.offset); got != c.want {
			t.Errorf("optoeOffset(%#x,%d) = %d, want %d", c.page, c.offset, got, c.want)
		}
	}
}

// A firmware EPL block on SONiC writes only the EPL pages, then runs the
// command, over direct optoe I/O; plain writes stay refused.
func TestSonicEPLCommandDirect(t *testing.T) {
	tr, fs, logPath := newTestSonic(t)
	fs.ft.mod.SetFirmware([3]int{0, 5, 15}, [2]int{30, 31})
	s := newCDBSession(tr, 0)
	ctx := context.Background()
	if err := s.fwStart(ctx, fwTarget{}, 2048); err != nil {
		t.Fatalf("start: %v", err)
	}
	block := make([]byte, fwBlockSize)
	for i := range block {
		block[i] = byte(i)
	}
	if err := s.fwWriteEPL(ctx, fwTarget{}, 0, block, 0); err != nil {
		t.Fatalf("EPL block: %v", err)
	}
	if fs.ft.mod.Firmware.Blocks != 1 {
		t.Fatalf("module saw %d blocks", fs.ft.mod.Firmware.Blocks)
	}
	if got := fs.ft.mod.Page(0xAF)[127]; got != block[fwBlockSize-1] {
		t.Fatalf("page 0xAF last byte 0x%02x", got)
	}
	if lines := readLines(t, logPath); len(lines) != 1 {
		t.Fatalf("worker runs %v, want only the ports lookup", lines)
	}
	if err := tr.write(ctx, 0, 0x10, 128, []byte{0}); err == nil {
		t.Fatal("a plain write to a control page was allowed")
	}
	if _, _, err := tr.eplCommand(ctx, 0, cdbLPLPage, []byte{1}, cdbLPLPage, 128, []byte{1, 4, 0, 1, 0, 0}, testWin); err == nil {
		t.Fatal("EPL data outside pages 0xA0..0xAF was written")
	}
}

// Without an EEPROM path the block goes through the worker's eplcdb op.
func TestSonicEPLCommandWorker(t *testing.T) {
	tr, _, logPath := newTestSonic(t)
	s := newCDBSession(tr, 15) // index 16: no optoe path
	if err := s.fwWriteEPL(context.Background(), fwTarget{}, 0x800, make([]byte, 256), 0); err != nil {
		t.Fatalf("EPL block via worker: %v", err)
	}
	lines := readLines(t, logPath)
	last := lines[len(lines)-1]
	if !strings.HasPrefix(last, "eplcdb 16 159 128 01040100") || !strings.HasSuffix(last, " 160 "+strings.Repeat("00", 256)) {
		t.Fatalf("worker argv %q", last)
	}
}
