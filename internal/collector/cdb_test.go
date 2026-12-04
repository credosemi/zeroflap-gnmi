package collector

import (
	"context"
	"strings"
	"testing"
)

// The CDB layer drives a fragile register handshake and validates every reply.
// These tests inject each failure mode the state machine is meant to survive.

func TestCDBTelemetrySuccess(t *testing.T) {
	f := newFakeTransport()
	tel, err := newCDBSession(f, 0).telemetry(context.Background(), false, true, 2, 3)
	if err != nil {
		t.Fatalf("telemetry: %v", err)
	}
	if !tel.LinkStatus {
		t.Error("LinkStatus = false, want true")
	}
	if tel.ShuffleDataPathID == nil || *tel.ShuffleDataPathID != 2 {
		t.Errorf("ShuffleDataPathID = %v, want 2 (dport echoed through the command)", tel.ShuffleDataPathID)
	}
}

func TestCDBBadStatus(t *testing.T) {
	bad := byte(0x03)
	f := newFakeTransport()
	f.statusOverride = &bad
	_, err := newCDBSession(f, 0).telemetry(context.Background(), false, true, 0, 1)
	if err == nil || !strings.Contains(err.Error(), "CDB status") {
		t.Fatalf("err = %v, want CDB status error", err)
	}
}

func TestCDBShortRLP(t *testing.T) {
	f := newFakeTransport()
	f.shortLen = 100 // below rlpMinLen (112) but with a matching check-code
	_, err := newCDBSession(f, 0).telemetry(context.Background(), false, true, 0, 1)
	if err == nil || !strings.Contains(err.Error(), "short RLP") {
		t.Fatalf("err = %v, want short RLP error", err)
	}
}

func TestCDBCheckCodeMismatch(t *testing.T) {
	f := newFakeTransport()
	f.corruptChk = true
	_, err := newCDBSession(f, 0).telemetry(context.Background(), false, true, 0, 1)
	if err == nil || !strings.Contains(err.Error(), "check-code") {
		t.Fatalf("err = %v, want check-code mismatch", err)
	}
}

func TestCDBRetryThenSuccess(t *testing.T) {
	f := newFakeTransport()
	f.readFailsLeft = 2 // first two attempts fail on their first read
	tel, err := newCDBSession(f, 0).telemetry(context.Background(), false, true, 0, 3)
	if err != nil {
		t.Fatalf("telemetry should recover within 3 attempts: %v", err)
	}
	if !tel.LinkStatus {
		t.Error("LinkStatus = false, want true after recovery")
	}
}

func TestCDBExhaustsAttempts(t *testing.T) {
	f := newFakeTransport()
	f.readFailsLeft = 100 // always fail
	_, err := newCDBSession(f, 0).telemetry(context.Background(), false, true, 0, 3)
	if err == nil || !strings.Contains(err.Error(), "injected read failure") {
		t.Fatalf("err = %v, want the last read error after exhausting attempts", err)
	}
}

func TestCDBContextCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f := newFakeTransport()
	_, err := newCDBSession(f, 0).telemetry(ctx, false, true, 0, 3)
	if err != context.Canceled {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestCDBResetSuccess(t *testing.T) {
	f := newFakeTransport()
	if err := newCDBSession(f, 0).resetCounter(context.Background(), false, true, 2, 3); err != nil {
		t.Fatalf("resetCounter: %v", err)
	}
}

func TestCDBResetBadStatus(t *testing.T) {
	bad := byte(0x03)
	f := newFakeTransport()
	f.statusOverride = &bad
	err := newCDBSession(f, 0).resetCounter(context.Background(), false, true, 0, 1)
	if err == nil || !strings.Contains(err.Error(), "CDB status") {
		t.Fatalf("err = %v, want CDB status error", err)
	}
}

func TestCDBResetExhaustsAttempts(t *testing.T) {
	f := newFakeTransport()
	f.readFailsLeft = 100 // always fail the status read
	err := newCDBSession(f, 0).resetCounter(context.Background(), false, true, 0, 3)
	if err == nil || !strings.Contains(err.Error(), "injected read failure") {
		t.Fatalf("err = %v, want the last read error after exhausting attempts", err)
	}
}

func TestCDBEventLogSuccess(t *testing.T) {
	f := newFakeTransport()
	f.events = []fakeEvent{
		{uid: 1, epoch: 1_700_000_000, ms: 12, eventID: 0x0200, detail1: 0x01020304},
		{uid: 2, epoch: 1_700_000_100, ms: 500, eventID: 0x0100, detail1: 7},
	}
	entries, err := newCDBSession(f, 0).eventLog(context.Background(), false, 0, -1, 8, 3)
	if err != nil {
		t.Fatalf("eventLog: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("got %d entries, want 2", len(entries))
	}
	if entries[0].UID != 1 || entries[0].EventID != 0x0200 || entries[0].Event != "Firmware Update" {
		t.Errorf("entry0 = %+v, want uid 1 Firmware Update", entries[0])
	}
	if entries[0].Detail1 != 0x01020304 {
		t.Errorf("entry0 detail1 = %#x, want 0x01020304", entries[0].Detail1)
	}
}

func TestCDBEventLogResumeSkipsEmptySlot(t *testing.T) {
	f := newFakeTransport()
	f.events = []fakeEvent{
		{uid: 5, epoch: 1_700_000_000, eventID: 0x0001},
		{uid: 6, epoch: 0xFFFFFFFF, eventID: 0x0002}, // empty slot: decoder skips it
		{uid: 7, epoch: 1_700_000_200, eventID: 0x000A},
	}
	// Resume after uid 5: uid 6 is an empty slot, so only uid 7 comes back.
	entries, err := newCDBSession(f, 0).eventLog(context.Background(), false, 0, 5, 8, 1)
	if err != nil {
		t.Fatalf("eventLog: %v", err)
	}
	if len(entries) != 1 || entries[0].UID != 7 {
		t.Fatalf("entries = %+v, want only uid 7", entries)
	}
}

func TestCDBEventLogBadStatus(t *testing.T) {
	bad := byte(0x03)
	f := newFakeTransport()
	f.statusOverride = &bad
	_, err := newCDBSession(f, 0).eventLog(context.Background(), false, 0, -1, 8, 1)
	if err == nil || !strings.Contains(err.Error(), "CDB status") {
		t.Fatalf("err = %v, want CDB status error", err)
	}
}

func TestCDBEventLogCheckCodeMismatch(t *testing.T) {
	f := newFakeTransport()
	f.corruptChk = true
	f.events = []fakeEvent{{uid: 1, epoch: 1_700_000_000, eventID: 0x0001}}
	_, err := newCDBSession(f, 0).eventLog(context.Background(), false, 0, -1, 8, 1)
	if err == nil || !strings.Contains(err.Error(), "check-code") {
		t.Fatalf("err = %v, want check-code mismatch", err)
	}
}

func TestCDBClearEventLogSuccess(t *testing.T) {
	f := newFakeTransport()
	if err := newCDBSession(f, 0).clearEventLog(context.Background(), true, 1, 3); err != nil {
		t.Fatalf("clearEventLog: %v", err)
	}
}

func TestCDBClearEventLogBadStatus(t *testing.T) {
	bad := byte(0x03)
	f := newFakeTransport()
	f.statusOverride = &bad
	err := newCDBSession(f, 0).clearEventLog(context.Background(), false, 0, 1)
	if err == nil || !strings.Contains(err.Error(), "CDB status") {
		t.Fatalf("err = %v, want CDB status error", err)
	}
}

func TestCDBSyncEventLogTimeSuccess(t *testing.T) {
	f := newFakeTransport()
	if err := newCDBSession(f, 0).syncEventLogTime(context.Background(), false, 2, 1_700_000_000, 3); err != nil {
		t.Fatalf("syncEventLogTime: %v", err)
	}
}

func TestCDBSyncEventLogTimeBadStatus(t *testing.T) {
	bad := byte(0x03)
	f := newFakeTransport()
	f.statusOverride = &bad
	err := newCDBSession(f, 0).syncEventLogTime(context.Background(), true, 0, 1_700_000_000, 1)
	if err == nil || !strings.Contains(err.Error(), "CDB status") {
		t.Fatalf("err = %v, want CDB status error", err)
	}
}

func TestCDBPageSelectByte127(t *testing.T) {
	f := newFakeTransport()
	s := newCDBSession(f, 0)
	data := make([]byte, 10) // covers offsets 120..129; byte 127 is data[7]
	data[7] = cdbLPLPage
	if err := s.write(context.Background(), 120, data); err != nil {
		t.Fatalf("write: %v", err)
	}
	if s.page != cdbLPLPage {
		t.Errorf("page = %#x, want %#x (byte 127 selects the page)", s.page, cdbLPLPage)
	}
	if f.writes != 0 {
		t.Errorf("writes = %d, want 0 (a lower-memory page select must not hit the transport)", f.writes)
	}
}

func TestCDBPageSelectSkippedWhenByte127Absent(t *testing.T) {
	f := newFakeTransport()
	s := newCDBSession(f, 0)
	s.page = 0x11
	if err := s.write(context.Background(), 100, make([]byte, 20)); err != nil { // 100..119, no byte 127
		t.Fatalf("write: %v", err)
	}
	if s.page != 0x11 {
		t.Errorf("page = %#x, want it unchanged at 0x11", s.page)
	}
}
