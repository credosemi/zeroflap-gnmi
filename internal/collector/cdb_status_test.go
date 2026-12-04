package collector

import (
	"context"
	"testing"
	"time"
)

// latchedFlagBytes is the lower-page range holding CMIS latched module flags
// (clear-on-read): the CDB block-complete flag at byte 8 and the module-level
// flags after it. The CDB status register (37) is outside it.
const latchedFirst, latchedLast = 8, 36

// readLog records every register read a transport serves.
type readLog struct {
	*fakeTransport
	reads [][3]int // page, offset, length
}

func (r *readLog) read(ctx context.Context, module, page, offset, length int) ([]byte, error) {
	r.reads = append(r.reads, [3]int{page, offset, length})
	return r.fakeTransport.read(ctx, module, page, offset, length)
}

// touchedLatchedFlags returns the first read overlapping the latched flag bytes.
func (r *readLog) touchedLatchedFlags() ([3]int, bool) {
	for _, rd := range r.reads {
		off, n := rd[1], rd[2]
		if off < 128 && off <= latchedLast && off+n-1 >= latchedFirst {
			return rd, true
		}
	}
	return [3]int{}, false
}

// No CDB transaction or module characterization may read the latched module
// flags: reading them clears flags the platform monitors, and a flag cleared by
// another reader first must not stall the wait.
func TestNoReadTouchesLatchedFlags(t *testing.T) {
	ctx := context.Background()
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	f.events = []fakeEvent{{uid: 1, epoch: 1_700_000_000, eventID: 0x0100}}
	r := &readLog{fakeTransport: f}
	s := newCDBSession(r, 0)

	steps := []struct {
		name string
		run  func() error
	}{
		{"telemetry", func() error { _, err := s.telemetry(ctx, false, true, 0, 1); return err }},
		{"reset counters", func() error { return s.resetCounter(ctx, false, true, 0, 1) }},
		{"firmware info", func() error { _, err := s.firmwareInfo(ctx, true, 1, 1); return err }},
		{"event log", func() error { _, err := s.eventLog(ctx, false, 0, -1, 3, 1); return err }},
		{"event-log clear", func() error { return s.clearEventLog(ctx, false, 0, 1) }},
		{"event-log sync time", func() error { return s.syncEventLogTime(ctx, false, 0, 1_700_000_000, 1) }},
		{"identity", func() error { _, err := readCableInfo(ctx, r, 0); return err }},
		{"module state", func() error { readModuleState(ctx, r, 0); return nil }},
	}
	for _, st := range steps {
		r.reads = nil
		if err := st.run(); err != nil {
			t.Fatalf("%s: %v", st.name, err)
		}
		if rd, bad := r.touchedLatchedFlags(); bad {
			t.Errorf("%s read page %d offset %d length %d, overlapping the latched flags (bytes %d-%d)",
				st.name, rd[0], rd[1], rd[2], latchedFirst, latchedLast)
		}
	}
}

// busyStatus reports a CDB command in progress (status 0x81) for the first n
// status polls, then the module's real status.
type busyStatus struct {
	*fakeTransport
	n, polls int
}

func (b *busyStatus) read(ctx context.Context, module, page, offset, length int) ([]byte, error) {
	if offset == 37 && length == 1 {
		b.polls++
		if b.polls <= b.n {
			return []byte{0x81}, nil
		}
	}
	return b.fakeTransport.read(ctx, module, page, offset, length)
}

// statusWait keeps polling reg 37 while the command is in progress and returns
// the final status once the in-progress bit clears.
func TestStatusWaitPollsUntilNotInProgress(t *testing.T) {
	f := newFakeTransport()
	b := &busyStatus{fakeTransport: f, n: 2}
	s := newCDBSession(b, 0)
	if err := s.resetCounter(context.Background(), false, true, 0, 1); err != nil {
		t.Fatalf("reset: %v", err)
	}
	if b.polls != 3 {
		t.Errorf("status polls = %d, want 3 (two in progress, then done)", b.polls)
	}
}

// A command that never leaves in-progress is bounded by the timeout and
// reported as a failure, not a hang; a cancelled context ends the wait at once.
func TestStatusWaitCancelled(t *testing.T) {
	f := newFakeTransport()
	b := &busyStatus{fakeTransport: f, n: 1 << 30}
	s := newCDBSession(b, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := s.statusWait(ctx); err == nil {
		t.Fatal("statusWait returned without error on a command stuck in progress")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("cancelled wait took %v", d)
	}
}
