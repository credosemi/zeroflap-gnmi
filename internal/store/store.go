// Package store holds the latest telemetry sample per link, safe for
// concurrent access by the collector (writer) and gNMI server (readers).
package store

import (
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/credosemi/zf-gnmi/internal/model"
)

// Sample is re-exported for convenience.
type Sample = model.Sample

type key struct {
	iface        string
	dport        int
	side, target string
}

// elogKey and fwKey identify one module: event logs and firmware are per
// (interface, target, module), with no dport or side dimension.
type elogKey struct {
	iface  string
	target string
	module int
}

type fwKey struct {
	iface  string
	target string
	module int
}

// seqEvent is a buffered event-log entry and the sequence number it was stored at.
type seqEvent struct {
	seq uint64
	e   model.EventLogEntry
}

// seqFirmware is a firmware reading and the sequence number of its last change.
type seqFirmware struct {
	seq uint64
	fw  model.FirmwareSample
}

// Store keeps the most recent Sample per (interface, dport, side, target), a
// bounded ring of recent event-log entries per (interface, target, module) and
// the most recent firmware reading per (interface, target, module).
//
// Every stored event-log entry and every changed firmware reading takes the
// next value of one monotonic sequence, so a reader that remembers the highest
// sequence it has seen can ask for only what is newer (EventsSince,
// FirmwareSince) without tracking the entries themselves. Whenever the
// sequence advances, the channel Changed returned is closed, so ON_CHANGE
// readers wait for new data instead of checking on a timer.
type Store struct {
	mu       sync.RWMutex
	samples  map[key]Sample
	eventCap int
	events   map[elogKey][]seqEvent
	firmware map[fwKey]seqFirmware
	seq      uint64        // last sequence assigned
	changed  chan struct{} // closed and replaced whenever seq advances
}

// New returns an empty Store.
func New() *Store {
	return &Store{
		samples:  make(map[key]Sample),
		eventCap: 64,
		events:   make(map[elogKey][]seqEvent),
		firmware: make(map[fwKey]seqFirmware),
		changed:  make(chan struct{}),
	}
}

// Changed returns a channel that is closed the next time an event-log entry is
// stored or a firmware reading changes. Take it before reading (EventsSince,
// FirmwareSince) so data stored during the read still wakes the caller.
// Closing never blocks the writer, and every goroutine waiting on the channel
// wakes.
func (s *Store) Changed() <-chan struct{} {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.changed
}

// notifyLocked wakes every Changed waiter. The caller holds s.mu for writing
// and has just advanced s.seq.
func (s *Store) notifyLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// Set replaces the entire snapshot with the given samples.
func (s *Store) Set(samples []Sample) {
	m := make(map[key]Sample, len(samples))
	for _, sample := range samples {
		m[keyOf(sample)] = sample
	}
	s.mu.Lock()
	s.samples = m
	s.mu.Unlock()
}

// SetInterface replaces every sample for one interface with the given ones,
// which must all be for iface. The interface's worker calls it after each
// telemetry routine, so a link that is no longer read (a datapath gone, a module
// no longer ready) drops out, and a module with nothing to read is left with
// just its placeholder row.
func (s *Store) SetInterface(iface string, samples []Sample) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.samples {
		if k.iface == iface {
			delete(s.samples, k)
		}
	}
	for _, sample := range samples {
		s.samples[keyOf(sample)] = sample
	}
}

// Upsert merges samples into the current snapshot without dropping existing
// keys.
func (s *Store) Upsert(samples []Sample) {
	if len(samples) == 0 {
		return
	}
	s.mu.Lock()
	for _, sample := range samples {
		s.samples[keyOf(sample)] = sample
	}
	s.mu.Unlock()
}

// Snapshot returns a copy of all current samples.
func (s *Store) Snapshot() []Sample {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Sample, 0, len(s.samples))
	for _, v := range s.samples {
		out = append(out, v)
	}
	return out
}

// RemoteSerial returns the far-end module's serial for a link, from the latest
// remote-target telemetry sample on either side, or "" when no such sample
// carries one (never read, or the link was down).
func (s *Store) RemoteSerial(iface string, dport int) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for k, v := range s.samples {
		if k.iface != iface || k.dport != dport || !strings.EqualFold(k.target, "remote") {
			continue
		}
		if sn := v.Telemetry.SerialNumber; sn != nil {
			if t := strings.TrimSpace(*sn); t != "" {
				return t
			}
		}
	}
	return ""
}

func keyOf(s Sample) key {
	return key{iface: s.Interface, dport: s.Dport, side: s.Side, target: s.Target}
}

// SetEventCap sets how many recent event-log entries are kept per link. A
// non-positive value is ignored.
func (s *Store) SetEventCap(n int) {
	if n <= 0 {
		return
	}
	s.mu.Lock()
	s.eventCap = n
	s.mu.Unlock()
}

// AppendEvents adds entries to their per-link ring buffers, keeping only the
// most recent eventCap entries per link. Each entry takes the next sequence.
func (s *Store) AppendEvents(entries []model.EventLogEntry) {
	if len(entries) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range entries {
		k := elogKey{iface: e.Interface, target: e.Target, module: e.Module}
		s.seq++
		buf := append(s.events[k], seqEvent{seq: s.seq, e: e})
		if len(buf) > s.eventCap {
			buf = append([]seqEvent(nil), buf[len(buf)-s.eventCap:]...)
		}
		s.events[k] = buf
	}
	s.notifyLocked()
}

// DeleteEvents drops the buffered event-log entries for one module's log, so a
// device wipe is reflected in the served snapshot immediately. It does not
// advance the sequence: nothing new is sent for a deletion.
func (s *Store) DeleteEvents(iface, target string, module int) {
	s.mu.Lock()
	delete(s.events, elogKey{iface: iface, target: target, module: module})
	s.mu.Unlock()
}

// DropInterface forgets everything held for one interface -- telemetry
// samples, event-log entries and firmware readings -- because the cable in
// that cage changed or left: what was recorded describes a module that is no
// longer there.
func (s *Store) DropInterface(iface string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.samples {
		if k.iface == iface {
			delete(s.samples, k)
		}
	}
	for k := range s.events {
		if k.iface == iface {
			delete(s.events, k)
		}
	}
	for k := range s.firmware {
		if k.iface == iface {
			delete(s.firmware, k)
		}
	}
}

// EventSnapshot returns a copy of all buffered event-log entries.
func (s *Store) EventSnapshot() []model.EventLogEntry {
	out, _ := s.EventsSince(0)
	return out
}

// EventsSince returns the buffered event-log entries stored after sequence
// since, and the store's current sequence to pass as since next time. Each
// link's buffer is in sequence order, so a link with nothing newer costs one
// comparison.
func (s *Store) EventsSince(since uint64) ([]model.EventLogEntry, uint64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []model.EventLogEntry
	for _, buf := range s.events {
		if len(buf) == 0 || buf[len(buf)-1].seq <= since {
			continue
		}
		i := sort.Search(len(buf), func(i int) bool { return buf[i].seq > since })
		for _, se := range buf[i:] {
			out = append(out, se.e)
		}
	}
	return out, s.seq
}

// UpsertFirmware merges firmware readings into the store, replacing the entry
// for each (interface, target, module) key. Firmware is captured only when a
// module's identity changes, so unaffected links keep their last reading. A
// reading takes the next sequence only when it differs from the stored one
// other than by UpdatedAt.
func (s *Store) UpsertFirmware(samples []model.FirmwareSample) {
	if len(samples) == 0 {
		return
	}
	s.mu.Lock()
	advanced := false
	for _, fw := range samples {
		k := fwKey{iface: fw.Interface, target: fw.Target, module: fw.Module}
		prev, ok := s.firmware[k]
		if !ok || !sameFirmware(prev.fw, fw) {
			s.seq++
			prev.seq = s.seq
			advanced = true
		}
		s.firmware[k] = seqFirmware{seq: prev.seq, fw: fw}
	}
	if advanced {
		s.notifyLocked()
	}
	s.mu.Unlock()
}

// sameFirmware reports whether a and b are the same reading, ignoring when
// each was read.
func sameFirmware(a, b model.FirmwareSample) bool {
	a.UpdatedAt, b.UpdatedAt = time.Time{}, time.Time{}
	return a == b
}

// FirmwareSnapshot returns a copy of the current firmware readings.
func (s *Store) FirmwareSnapshot() []model.FirmwareSample {
	out, _ := s.FirmwareSince(0)
	return out
}

// FirmwareSince returns the firmware readings that changed after sequence
// since, and the store's current sequence to pass as since next time.
func (s *Store) FirmwareSince(since uint64) ([]model.FirmwareSample, uint64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]model.FirmwareSample, 0, len(s.firmware))
	for _, v := range s.firmware {
		if v.seq > since {
			out = append(out, v.fw)
		}
	}
	return out, s.seq
}
