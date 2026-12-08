package collector

import (
	"context"
	"encoding/binary"
	"testing"
	"time"

	"github.com/credosemi/zf-gnmi/internal/fakemodule"
	"github.com/credosemi/zf-gnmi/internal/model"
)

// farEndSim is a fake 2.x cable whose far end the test can take away and bring
// back between telemetry passes: down answers remote telemetry with the link
// down; upTime and serial are what an up far end reports.
type farEndSim struct {
	f      *fakeTransport
	c      *Collector
	down   bool
	upTime uint32
	serial string
}

func newFarEndSim(t *testing.T) *farEndSim {
	t.Helper()
	s := &farEndSim{f: newFakeTransport(), upTime: 100, serial: "FAREND0000000001"}
	s.f.v2 = true
	s.f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	s.f.setVersions(2, 1)
	s.f.eng.TelemetryV2 = func(_ *fakemodule.Module, _, _ int, remote, _ bool) []byte {
		rlp := buildTestRLPv2()
		if !remote {
			return rlp
		}
		if s.down {
			rlp[0] = 0 // link down: the rest of the reply is not decoded
			return rlp
		}
		copy(rlp[4:20], []byte(s.serial))
		binary.BigEndian.PutUint32(rlp[22:26], s.upTime)
		return rlp
	}
	s.c = asdCollector(t, s.f)
	s.c.farEndGap = 0
	return s
}

// set changes what the far end reports, under the transport's lock (the
// telemetry reply is built while the worker holds it).
func (s *farEndSim) set(fn func()) {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	fn()
}

// remoteFwReads counts the remote Get FW Info commands the module has received.
func (s *farEndSim) remoteFwReads() int {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	n := 0
	for _, id := range s.f.cmds {
		if id == cmdRemoteFwInfoV2 {
			n++
		}
	}
	return n
}

// pass runs one telemetry pass and returns how many remote firmware reads it
// caused.
func (s *farEndSim) pass(t *testing.T) int {
	t.Helper()
	before := s.remoteFwReads()
	if j := s.c.runRoutineNow(context.Background(), model.OpTelemetry); j.State != model.OpCompleted {
		t.Fatalf("telemetry job = %+v, want completed", j)
	}
	return s.remoteFwReads() - before
}

func TestFarEndFirmwareRereadWhenItComesBack(t *testing.T) {
	s := newFarEndSim(t)

	// The static capture reads the far end when the worker first characterizes
	// the module, before the first task; the pass after it only records what it
	// sees.
	if n := s.pass(t); n != 1 {
		t.Fatalf("static capture + first pass: %d far-end firmware reads, want 1 (static only)", n)
	}
	s.set(func() { s.upTime = 115 })
	if n := s.pass(t); n != 0 {
		t.Fatalf("steady far end re-read %d times, want 0", n)
	}

	// Gone: nothing to read.
	s.set(func() { s.down = true })
	if n := s.pass(t); n != 0 {
		t.Fatalf("far end down: %d re-reads, want 0", n)
	}
	// Back: one re-read.
	s.set(func() { s.down, s.upTime = false, 5 })
	if n := s.pass(t); n != 1 {
		t.Fatalf("far end back: %d re-reads, want 1", n)
	}
	s.set(func() { s.upTime = 20 })
	if n := s.pass(t); n != 0 {
		t.Fatalf("steady after coming back: %d re-reads, want 0", n)
	}

	// Reset between two passes (no pass saw it down): link-up-time went
	// backwards.
	s.set(func() { s.upTime = 3 })
	if n := s.pass(t); n != 1 {
		t.Fatalf("link restarted between passes: %d re-reads, want 1", n)
	}

	// Swapped for another far end.
	s.set(func() { s.upTime, s.serial = 30, "FAREND0000000002" })
	if n := s.pass(t); n != 1 {
		t.Fatalf("far end swapped: %d re-reads, want 1", n)
	}
}

// A far end that keeps coming back inside the gap is re-read once per gap, and
// a change seen inside it is not lost: it is read when the gap ends.
func TestFarEndFirmwareRereadGap(t *testing.T) {
	s := newFarEndSim(t)
	s.pass(t)
	s.set(func() { s.upTime = 1 })
	if n := s.pass(t); n != 1 {
		t.Fatalf("first come-back: %d re-reads, want 1", n)
	}

	s.c.farEndGap = time.Hour
	s.set(func() { s.upTime = 0 })
	if n := s.pass(t); n != 0 {
		t.Fatalf("come-back inside the gap: %d re-reads, want 0", n)
	}
	s.c.farEndGap = 0
	s.set(func() { s.upTime = 15 })
	if n := s.pass(t); n != 1 {
		t.Fatalf("after the gap, the held change: %d re-reads, want 1", n)
	}
	if n := s.pass(t); n != 0 {
		t.Fatalf("settled: %d re-reads, want 0", n)
	}
}
