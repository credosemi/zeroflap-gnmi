package fakemodule

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var fixedNow = func() time.Time { return time.Unix(1_700_000_000, 0) }

// send writes a 16-byte CDB header to the command page, as the collector does,
// and returns the posted (status, reply).
func send(t *testing.T, e Engine, m *Module, index int, hdr []byte) (byte, []byte) {
	t.Helper()
	cmd := make([]byte, 18)
	copy(cmd, hdr)
	m.Lower[37] = 0 // clear any previous status
	e.Write(m, index, lplPage, 128, cmd)
	n := int(m.Read(lplPage, 134, 1)[0])
	return m.Lower[37], m.Read(lplPage, 136, n)
}

func TestNewForIdentity(t *testing.T) {
	m := NewFor(1, map[int]string{1: "CFZ4D4S1M12EA1OR"})
	if got := strings.TrimSpace(string(m.Read(0, 148, 16))); got != "CFZ4D4S1M12EA1OR" {
		t.Errorf("part number = %q", got)
	}
	if got := strings.TrimSpace(string(m.Read(0, 166, 16))); got != "SIMSN000000001" {
		t.Errorf("serial = %q", got)
	}
	if m.Lower[0] != 0x19 || m.Lower[3] != 0x07 || m.LinkDown != 2 || len(m.EventLog) != 5 {
		t.Errorf("sim module = lower[0]=%#x lower[3]=%#x linkDown=%d events=%d", m.Lower[0], m.Lower[3], m.LinkDown, len(m.EventLog))
	}
	if b := NewFor(2, map[int]string{1: "X"}); b.Lower[0] != 0 || b.LinkDown != 0 || b.EventLog != nil {
		t.Errorf("unlisted module is not blank: %+v", b)
	}
}

func TestWriteRunsCDBOnlyWhenHeaderCovered(t *testing.T) {
	e := Engine{Now: fixedNow}
	m := NewSim(0, "CFZ8D8S2M12BA1HW")
	m.Store(lplPage, 128, []byte{0x80, 0x00})
	e.Write(m, 0, lplPage, 130, []byte{1, 2}) // after the header: payload only
	e.Write(m, 0, 0, 128, []byte{0x80, 0x00}) // header bytes, wrong page
	if m.Lower[37] != 0 {
		t.Fatalf("CDB ran without a header write on the CDB page")
	}
	e.Write(m, 0, lplPage, 127, []byte{0, 0x80, 0x00}) // straddles byte 128
	if m.Lower[37] != statusSuccess || m.Lower[8] != 0x40 {
		t.Fatalf("header write did not complete the command: status %#x flag %#x", m.Lower[37], m.Lower[8])
	}
}

func TestTelemetry(t *testing.T) {
	e := Engine{Now: fixedNow}
	m := NewSim(3, "CFZ8D8S2M12BA1HW")
	m.PostFec = 9
	status, rlp := send(t, e, m, 3, []byte{0x80, 0x00, 8: 0, 9: 1, 10: 1})
	if status != statusSuccess || len(rlp) != 112 {
		t.Fatalf("status %#x len %d, want success and 112", status, len(rlp))
	}
	if chk := m.Read(lplPage, 135, 1)[0]; chk != CheckCode(rlp) {
		t.Errorf("check-code %#x, want %#x", chk, CheckCode(rlp))
	}
	if rlp[0] != 0x01 || rlp[106] != 1 || rlp[20] != 0 || rlp[21] != 4 || rlp[53] != 9 {
		t.Errorf("link %#x dport %d linkDown %d postFec %d", rlp[0], rlp[106], int(rlp[20])<<8|int(rlp[21]), rlp[53])
	}
	if got := string(rlp[4:16]); got != "CREDOSIM0301" {
		t.Errorf("serial %q", got)
	}
	// Same index, dport and 3s window: identical bytes.
	if again := SimTelemetry(m, 3, 1, fixedNow()); !bytes.Equal(again, rlp) {
		t.Error("SimTelemetry is not deterministic for a fixed time")
	}
}

func TestResetClearsCounters(t *testing.T) {
	m := NewSim(0, "X")
	m.PostFec = 5
	if status, _ := send(t, Engine{}, m, 0, []byte{0x80, 0x01}); status != statusSuccess {
		t.Fatalf("status %#x", status)
	}
	if m.LinkDown != 0 || m.PostFec != 0 {
		t.Errorf("counters after reset: linkDown %d postFec %d", m.LinkDown, m.PostFec)
	}
}

func TestEventLogPagingAndWipe(t *testing.T) {
	m := NewSim(0, "X")
	all := []byte{0x80, 0x10, 8: 0xFF, 9: 0xFF, 10: 0xFF, 11: 0xFF, 12: 2}
	_, rpl := send(t, Engine{}, m, 0, all)
	if rpl[0] != 2 || len(rpl) != 1+2*18 || rpl[1] != 1 || rpl[19] != 2 {
		t.Fatalf("first page = count %d len %d uids %d,%d", rpl[0], len(rpl), rpl[1], rpl[19])
	}
	_, rpl = send(t, Engine{}, m, 0, []byte{0x80, 0x10, 11: 4, 12: 6}) // after uid 4
	if rpl[0] != 1 || rpl[1] != 5 {
		t.Errorf("resume after uid 4 = count %d first uid %d, want 1 and 5", rpl[0], rpl[1])
	}
	send(t, Engine{}, m, 0, []byte{0x80, 0x10, 13: 1}) // wipe
	if _, rpl = send(t, Engine{}, m, 0, all); rpl[0] != 0 {
		t.Errorf("after wipe count = %d, want 0", rpl[0])
	}
}

func TestSyncFirmwareAndUnknown(t *testing.T) {
	m := NewSim(0, "X")
	if status, _ := send(t, Engine{}, m, 0, []byte{0x80, 0x11}); status != statusSuccess {
		t.Errorf("sync-time status %#x", status)
	}
	for _, id := range [][]byte{{0x01, 0x00}, {0x91, 0x00}} { // local, remote dport 1
		if status, rlp := send(t, Engine{}, m, 0, id); status != statusSuccess || !bytes.Equal(rlp, SimFirmware()) {
			t.Errorf("firmware %#x: status %#x len %d", id, status, len(rlp))
		}
	}
	// An unknown command fails, as real firmware reports it, rather than hanging.
	if status, _ := send(t, Engine{}, m, 0, []byte{0x12, 0x34}); status != statusFailed {
		t.Errorf("unknown command status %#x, want %#x", status, statusFailed)
	}
}

func TestParseCable(t *testing.T) {
	for _, tc := range []struct {
		spec       string
		part       string
		tlm, elogR int
	}{
		{"CFZ8D8S2M12BA1HW", "CFZ8D8S2M12BA1HW", 1, 1},
		{"CFZ8D8S2M12BA1HW@v2", "CFZ8D8S2M12BA1HW", 2, 1},
		{"CFZ8D8S2M12BA1HW@v2@elog2", "CFZ8D8S2M12BA1HW", 2, 2},
		{"CFZ8D8S2M12BA1HW@v3", "CFZ8D8S2M12BA1HW", 3, 1},
	} {
		part, tlm, elog := ParseCable(tc.spec)
		if part != tc.part || tlm != tc.tlm || elog != tc.elogR {
			t.Errorf("ParseCable(%q) = %q, %d, %d", tc.spec, part, tlm, elog)
		}
	}
	m := NewSim(0, "CFZ8D8S2M12BA1HW@v2@elog2")
	if m.Read(tlmVersionPage, tlmVersionReg, 1)[0] != 2 || m.Read(elogRevPage, elogRevReg, 1)[0] != 2 {
		t.Error("version registers not written")
	}
	if got := strings.TrimSpace(string(m.Read(0, 148, 16))); got != "CFZ8D8S2M12BA1HW" {
		t.Errorf("part number = %q, want the suffixes stripped", got)
	}
}

// A 2.x module answers the 2.x command set and fails the 1.x-only commands.
func TestV2Dialect(t *testing.T) {
	m := NewSim(0, "X@v2")
	if status, rlp := send(t, Engine{}, m, 0, []byte{0x80, 0x01, 10: 1}); status != statusSuccess || len(rlp) != 120 {
		t.Errorf("2.x telemetry: status %#x len %d, want success and 120", status, len(rlp))
	}
	if status, _ := send(t, Engine{}, m, 0, []byte{0x80, 0x02}); status != statusSuccess || m.LinkDown != 0 {
		t.Errorf("2.x reset: status %#x linkDown %d", status, m.LinkDown)
	}
	set := []byte{0x00, 0x06, 8: 0, 0, 0, 0, 0, 0, 0x10, 0x00, 17: 1}
	if status, _ := send(t, Engine{}, m, 0, set); status != statusSuccess || m.SetTimeCount != 1 || m.SetTimeNs != 0x1000 || m.SetTimeTarget != 1 {
		t.Errorf("set time: status %#x count %d ns %#x target %d", status, m.SetTimeCount, m.SetTimeNs, m.SetTimeTarget)
	}
	if status, rlp := send(t, Engine{}, m, 0, []byte{0x80, 0x30, 8: 1}); status != statusSuccess || !bytes.Equal(rlp, SimFirmware()) {
		t.Errorf("2.x remote fw info: status %#x", status)
	}
	if status, rlp := send(t, Engine{}, m, 0, []byte{0x80, 0x00, 8: 1}); status != statusSuccess || len(rlp) != 2 {
		t.Errorf("capability: status %#x len %d", status, len(rlp))
	}
	for _, id := range [][]byte{{0x80, 0x11}, {0x91, 0x00}} { // 1.x sync time, 1.x remote fw info
		if status, _ := send(t, Engine{}, m, 0, id); status != statusFailed {
			t.Errorf("1.x command %#x on a 2.x module: status %#x, want %#x", id, status, statusFailed)
		}
	}
	v1 := NewSim(0, "X")
	if status, _ := send(t, Engine{}, v1, 0, set); status != statusFailed {
		t.Errorf("2.x set time on a 1.x module: status %#x, want %#x", status, statusFailed)
	}
}

func TestEventLogRevision2(t *testing.T) {
	m := NewSim(0, "X@v2@elog2")
	_, rlp := send(t, Engine{}, m, 0, []byte{0x80, 0x10, 8: 0xFF, 0xFF, 0xFF, 0xFF, 2})
	if len(rlp) != 1+2*32 || rlp[0] != 2 {
		t.Fatalf("rev-2 reply len %d count %d, want 2 records of 32 bytes", len(rlp), rlp[0])
	}
}

func TestFaults(t *testing.T) {
	bad := byte(0x46)
	m := NewSim(0, "X")
	m.Faults = Faults{Status: &bad, CorruptChk: true, ShortLen: 20}
	status, rlp := send(t, Engine{}, m, 0, []byte{0x80, 0x00})
	if status != bad || len(rlp) != 20 {
		t.Errorf("status %#x len %d, want %#x and 20", status, len(rlp), bad)
	}
	if chk := m.Read(lplPage, 135, 1)[0]; chk == CheckCode(rlp) {
		t.Error("check-code was not corrupted")
	}
}

func TestCustomTelemetry(t *testing.T) {
	e := Engine{Telemetry: func(_ *Module, _, dport int, _, _ bool) []byte { return []byte{0xAA, byte(dport)} }}
	if _, rlp := send(t, e, NewBlank(), 0, []byte{0x80, 0x00, 10: 3}); !bytes.Equal(rlp, []byte{0xAA, 3}) {
		t.Errorf("custom telemetry reply = %#x", rlp)
	}
}

func TestFailFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fail")
	fail := FailFile(path)
	if err := fail(1); err != nil {
		t.Fatalf("missing file failed module 1: %v", err)
	}
	if err := os.WriteFile(path, []byte("0, x\n1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := fail(1); err == nil || !strings.Contains(err.Error(), "simulated failure: module 1") {
		t.Errorf("module 1 error = %v", err)
	}
	if err := fail(2); err != nil {
		t.Errorf("unlisted module 2 failed: %v", err)
	}
}

func TestParseModules(t *testing.T) {
	got := ParseModules(" 0:A , 2:B,bad,x:C")
	if len(got) != 2 || got[0] != "A" || got[2] != "B" {
		t.Errorf("ParseModules = %v", got)
	}
}

// The mlxreg-sim state file keeps its JSON layout: upper pages keyed by the
// page number as a string.
func TestStateJSONLayout(t *testing.T) {
	m := NewSim(0, "X")
	m.Store(lplPage, 128, []byte{1})
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"lower":`, `"upper":{"0":`, `"159":`, `"link_down":1`, `"event_log":[`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("JSON missing %s:\n%s", want, b)
		}
	}
	var back Module
	if err := json.Unmarshal(b, &back); err != nil || back.Upper[lplPage][0] != 1 {
		t.Errorf("round trip: err %v page 0x9F byte %v", err, back.Upper[lplPage])
	}
}
