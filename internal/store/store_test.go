package store

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/credosemi/zf-gnmi/internal/model"
)

func mk(iface string, dport int, side, target string) model.Sample {
	return model.Sample{Interface: iface, Dport: dport, Side: side, Target: target}
}

func TestStoreSetSnapshot(t *testing.T) {
	s := New()
	if len(s.Snapshot()) != 0 {
		t.Fatal("a new store should be empty")
	}
	s.Set([]model.Sample{mk("swp1", 0, "Media", "Local"), mk("swp1", 0, "Host", "Local")})
	if got := len(s.Snapshot()); got != 2 {
		t.Errorf("snapshot len = %d, want 2", got)
	}
}

func TestStoreKeyDedupAndDistinct(t *testing.T) {
	s := New()
	a := mk("swp1", 0, "Media", "Local")
	a.Telemetry.LinkStatus = true
	b := mk("swp1", 0, "Media", "Local") // identical key -> overwrites a
	b.Telemetry.LinkStatus = false
	s.Set([]model.Sample{a, b, mk("swp1", 0, "Host", "Local")}) // Host is a distinct key
	snap := s.Snapshot()
	if len(snap) != 2 {
		t.Fatalf("snapshot len = %d, want 2 (identical keys must dedup)", len(snap))
	}
	for _, v := range snap {
		if v.Side == "Media" && v.Telemetry.LinkStatus {
			t.Error("the later sample with an identical key should win (LinkStatus false)")
		}
	}
}

func TestStoreSnapshotIsolation(t *testing.T) {
	s := New()
	s.Set([]model.Sample{mk("swp1", 0, "Media", "Local")})
	snap := s.Snapshot()
	s.Set(nil) // replace with empty
	if len(snap) != 1 {
		t.Error("a previously returned snapshot must not change when the store is updated")
	}
	if len(s.Snapshot()) != 0 {
		t.Error("store should be empty after Set(nil)")
	}
}

func elog(iface string, uid uint32) model.EventLogEntry {
	return model.EventLogEntry{Interface: iface, Target: "Local", UID: uid}
}

func uids(entries []model.EventLogEntry) map[uint32]bool {
	out := map[uint32]bool{}
	for _, e := range entries {
		out[e.UID] = true
	}
	return out
}

func TestStoreEventsSince(t *testing.T) {
	s := New()
	s.AppendEvents([]model.EventLogEntry{elog("swp1", 1), elog("swp2", 1)})
	all, seq := s.EventsSince(0)
	if len(all) != 2 {
		t.Fatalf("EventsSince(0) returned %d entries, want 2", len(all))
	}
	if got, _ := s.EventsSince(seq); len(got) != 0 {
		t.Errorf("EventsSince(current) returned %d entries, want 0", len(got))
	}

	s.AppendEvents([]model.EventLogEntry{elog("swp1", 2), elog("swp1", 3)})
	got, next := s.EventsSince(seq)
	if u := uids(got); len(got) != 2 || !u[2] || !u[3] {
		t.Errorf("EventsSince returned uids %v, want 2 and 3", u)
	}
	if next <= seq {
		t.Errorf("sequence did not advance: %d -> %d", seq, next)
	}
}

func TestStoreEventsSinceAfterWipeAndRollover(t *testing.T) {
	s := New()
	s.SetEventCap(2)
	s.AppendEvents([]model.EventLogEntry{elog("swp1", 1), elog("swp1", 2)})
	_, seq := s.EventsSince(0)

	// A wipe then a re-read of the same uids: they are new to the reader.
	s.DeleteEvents("swp1", "Local", 0)
	s.AppendEvents([]model.EventLogEntry{elog("swp1", 1)})
	got, seq := s.EventsSince(seq)
	if len(got) != 1 || got[0].UID != 1 {
		t.Errorf("after wipe got %v, want uid 1", uids(got))
	}

	// Rollover past the cap drops the oldest; only the unseen entries come back.
	s.AppendEvents([]model.EventLogEntry{elog("swp1", 2), elog("swp1", 3)})
	got, _ = s.EventsSince(seq)
	if u := uids(got); len(got) != 2 || !u[2] || !u[3] {
		t.Errorf("after rollover got uids %v, want 2 and 3", u)
	}
	if n := len(s.EventSnapshot()); n != 2 {
		t.Errorf("snapshot holds %d entries, want cap 2", n)
	}
}

func TestStoreFirmwareSince(t *testing.T) {
	s := New()
	fw := model.FirmwareSample{Interface: "swp1", Target: "Local", Serial: "SN1", UpdatedAt: time.Unix(1, 0)}
	fw.Firmware.ImageA = "1.0"
	s.UpsertFirmware([]model.FirmwareSample{fw})
	got, seq := s.FirmwareSince(0)
	if len(got) != 1 {
		t.Fatalf("FirmwareSince(0) returned %d readings, want 1", len(got))
	}

	// A re-read with identical content only refreshes UpdatedAt: not a change.
	fw.UpdatedAt = time.Unix(2, 0)
	s.UpsertFirmware([]model.FirmwareSample{fw})
	if got, _ := s.FirmwareSince(seq); len(got) != 0 {
		t.Errorf("unchanged re-read returned %d readings, want 0", len(got))
	}
	if snap := s.FirmwareSnapshot(); len(snap) != 1 || !snap[0].UpdatedAt.Equal(time.Unix(2, 0)) {
		t.Error("unchanged re-read should still refresh the stored UpdatedAt")
	}

	fw.Firmware.ImageA = "1.1"
	s.UpsertFirmware([]model.FirmwareSample{fw})
	if got, _ := s.FirmwareSince(seq); len(got) != 1 || got[0].Firmware.ImageA != "1.1" {
		t.Errorf("changed reading not returned: %v", got)
	}
}

// TestStoreConcurrentAccess is meant to be run under `go test -race`.
func TestStoreConcurrentAccess(t *testing.T) {
	s := New()
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				s.Set([]model.Sample{mk(fmt.Sprintf("swp%d", w), i%4, "Media", "Local")})
				_ = s.Snapshot()
			}
		}(w)
	}
	wg.Wait()
}

// closed reports whether ch has been closed, without blocking.
func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// TestStoreChanged: the change channel closes when an event-log entry is stored
// or a firmware reading changes, and is replaced so the next wait blocks; an
// unchanged firmware re-read and a deletion do not signal.
func TestStoreChanged(t *testing.T) {
	s := New()
	ch := s.Changed()
	if closed(ch) {
		t.Fatal("a new store signalled a change")
	}
	s.AppendEvents([]model.EventLogEntry{elog("swp1", 1)})
	if !closed(ch) {
		t.Fatal("AppendEvents did not signal")
	}
	ch = s.Changed()
	if closed(ch) {
		t.Fatal("the replacement channel is already closed")
	}

	fw := model.FirmwareSample{Interface: "swp1", Target: "Local", Serial: "SN1"}
	s.UpsertFirmware([]model.FirmwareSample{fw})
	if !closed(ch) {
		t.Fatal("a new firmware reading did not signal")
	}
	ch = s.Changed()
	fw.UpdatedAt = time.Unix(5, 0)
	s.UpsertFirmware([]model.FirmwareSample{fw})
	if closed(ch) {
		t.Error("an unchanged firmware re-read signalled")
	}
	s.DeleteEvents("swp1", "Local", 0)
	if closed(ch) {
		t.Error("a deletion signalled")
	}
}

// TestStoreEventsPerModule: each far-end module's log is its own buffer, and a
// delete clears only the module it names.
func TestStoreEventsPerModule(t *testing.T) {
	s := New()
	far := func(module int, uid uint32) model.EventLogEntry {
		return model.EventLogEntry{Interface: "swp1", Target: "Remote", Module: module, UID: uid}
	}
	s.AppendEvents([]model.EventLogEntry{far(0, 1), far(1, 1), far(1, 2)})
	if n := len(s.EventSnapshot()); n != 3 {
		t.Fatalf("snapshot holds %d entries, want 3 (same uid on two modules is two entries)", n)
	}
	s.DeleteEvents("swp1", "Remote", 1)
	got := s.EventSnapshot()
	if len(got) != 1 || got[0].Module != 0 {
		t.Errorf("after deleting module 1: %+v, want only module 0's entry", got)
	}
}
