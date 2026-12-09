package gnmiserver

import (
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/credosemi/zf-gnmi/internal/model"
)

// subReq is one subscription of a SubscriptionList: what its path selects and
// how it asked to be served.
type subReq struct {
	sel       selector
	mode      gpb.SubscriptionMode
	heartbeat time.Duration
}

// subReqsFor pairs each subscription with its (port_id-resolved) path's
// selector. A list with no subscriptions is one TARGET_DEFINED subscription to
// everything.
func subReqsFor(prefix *gpb.Path, sub *gpb.SubscriptionList, paths []*gpb.Path) ([]subReq, error) {
	scs := sub.GetSubscription()
	if len(scs) == 0 {
		s, err := selectorFor(prefix, nil)
		if err != nil {
			return nil, err
		}
		return []subReq{{sel: s, mode: gpb.SubscriptionMode_TARGET_DEFINED}}, nil
	}
	reqs := make([]subReq, 0, len(scs))
	for i, sc := range scs {
		s, err := selectorFor(prefix, paths[i])
		if err != nil {
			return nil, err
		}
		reqs = append(reqs, subReq{sel: s, mode: sc.GetMode(), heartbeat: time.Duration(sc.GetHeartbeatInterval())})
	}
	return reqs, nil
}

// modeSplit is a STREAM request resolved per kind: what is sampled, what is
// sent on change, and which of those asked for a heartbeat.
type modeSplit struct {
	sample, change selection
	// hbChange is the ON_CHANGE part of the subscriptions that set a
	// heartbeat_interval: only these are re-sent on a heartbeat, so a heartbeat
	// on one subscription (say firmware) does not re-send another subscription's
	// data (say the event-log buffer) on the same stream.
	hbChange selection
	// hbSample is whether a sampled subscription set a heartbeat_interval, which
	// releases what suppress_redundant held back.
	hbSample bool
}

// splitModes resolves each subscription's mode per kind into the selection
// served by sampling and the selection served on change:
//
//   - SAMPLE: every kind it selects is sampled.
//   - ON_CHANGE: event-log and firmware only. A path that reaches telemetry
//     (including a path with no kind) is rejected: telemetry values change on
//     nearly every sample, so only SAMPLE is offered.
//   - TARGET_DEFINED: telemetry is sampled, event-log and firmware are sent on
//     change.
func splitModes(reqs []subReq) (modeSplit, error) {
	var m modeSplit
	for _, r := range reqs {
		var sample, change *selector
		switch r.mode {
		case gpb.SubscriptionMode_SAMPLE:
			s := r.sel
			sample = &s
		case gpb.SubscriptionMode_ON_CHANGE:
			if r.sel.kinds&kindTelemetry != 0 {
				return modeSplit{}, status.Error(codes.InvalidArgument,
					"ON_CHANGE is not supported for telemetry: subscribe to telemetry with SAMPLE, "+
						"and use ON_CHANGE on paths ending in event-log or firmware")
			}
			c := r.sel
			change = &c
		default: // TARGET_DEFINED
			if r.sel.kinds&kindTelemetry != 0 {
				t := r.sel
				t.kinds = kindTelemetry
				sample = &t
			}
			if r.sel.kinds&kindModule != 0 {
				c := r.sel
				c.kinds &= kindModule
				change = &c
			}
		}
		if sample != nil {
			m.sample = append(m.sample, *sample)
			m.hbSample = m.hbSample || r.heartbeat > 0
		}
		if change != nil {
			m.change = append(m.change, *change)
			if r.heartbeat > 0 {
				m.hbChange = append(m.hbChange, *change)
			}
		}
	}
	return m, nil
}

// Subscribe streams what the subscription paths select (see selectionFor) to
// the client.
//
// ONCE and POLL send the current snapshot of everything selected, whatever each
// subscription's mode. STREAM serves each subscription by its mode
// (splitModes): SAMPLE data every sample interval, ON_CHANGE data (event-log
// entries, firmware readings) as soon as the collector stores it. updates_only
// skips the initial snapshot in every list mode; sync_response is still sent.
func (s *Server) Subscribe(stream gpb.GNMI_SubscribeServer) error {
	req, err := stream.Recv()
	if err != nil {
		return err
	}
	sub := req.GetSubscribe()
	if sub == nil {
		return status.Error(codes.InvalidArgument, "first message must be a SubscriptionList")
	}
	if t := sub.GetPrefix().GetTarget(); t != "" {
		stream = targetStream{GNMI_SubscribeServer: stream, target: t}
	}
	paths := make([]*gpb.Path, 0, len(sub.GetSubscription()))
	for _, sc := range sub.GetSubscription() {
		paths = append(paths, sc.GetPath())
	}
	prefix, paths, err := s.resolvePaths(sub.GetPrefix(), paths)
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	reqs, err := subReqsFor(prefix, sub, paths)
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	s.log.Debug("subscribe started", "mode", sub.Mode.String(), "subscriptions", len(reqs))

	if sub.Mode == gpb.SubscriptionList_ONCE || sub.Mode == gpb.SubscriptionList_POLL {
		all := make(selection, 0, len(reqs))
		for _, r := range reqs {
			all = append(all, r.sel)
		}
		if !sub.GetUpdatesOnly() {
			if err := s.sendSnapshot(stream, all); err != nil {
				return err
			}
		}
		if err := s.sendSync(stream); err != nil {
			return err
		}
		if sub.Mode == gpb.SubscriptionList_ONCE {
			return nil
		}
		return s.pollLoop(stream, all)
	}
	return s.streamSubscription(stream, sub, reqs)
}

// pollLoop answers each Poll request with a fresh snapshot and a sync until the
// client closes the stream or the server shuts down. Recv blocks, so it runs on
// its own goroutine and hands each request over a channel; gRPC allows one
// receiving and one sending goroutine per stream. After Shutdown the handler
// returns, gRPC cancels the stream, and the pending Recv returns.
func (s *Server) pollLoop(stream gpb.GNMI_SubscribeServer, all selection) error {
	polls := make(chan error)
	go func() {
		for {
			_, err := stream.Recv()
			select {
			case polls <- err:
			case <-stream.Context().Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	for {
		select {
		case <-s.stopping:
			return errShuttingDown
		case err := <-polls:
			if err != nil {
				return err // client closed
			}
			if err := s.sendSnapshot(stream, all); err != nil {
				return err
			}
			if err := s.sendSync(stream); err != nil {
				return err
			}
		}
	}
}

// streamSubscription serves a STREAM list. One loop per stream waits on the
// stream's context, server shutdown (Shutdown), the sample ticker (when
// anything is sampled), the heartbeat ticker (when one was requested) and the
// store's change signal (when anything is ON_CHANGE).
//
// ON_CHANGE data is read from this stream's own position in the store's
// sequence (evSeq, fwSeq): each wake sends exactly what was stored since, so
// every open stream gets each new entry once, however many there are. The
// change channel is taken before the store is read, so data stored during a
// read wakes the loop again.
func (s *Server) streamSubscription(stream gpb.GNMI_SubscribeServer, sub *gpb.SubscriptionList, reqs []subReq) error {
	modes, err := splitModes(reqs)
	if err != nil {
		return err
	}
	sampleSel, changeSel := modes.sample, modes.change
	var f *sampleFilter
	if suppressRedundant(sub) {
		f = newSampleFilter()
	}
	send := streamSender(stream)
	discard := func(*gpb.Notification) error { return nil }

	var wake <-chan struct{}
	if len(changeSel) > 0 {
		wake = s.store.Changed()
	}
	var evSeq, fwSeq uint64
	if sub.GetUpdatesOnly() {
		// Start from the current sequence, and prime suppress_redundant with
		// what is already there, without sending it.
		_, evSeq = s.store.EventsSince(^uint64(0))
		_, fwSeq = s.store.FirmwareSince(^uint64(0))
		if f != nil {
			if err := s.sendSample(sampleSel, f, discard); err != nil {
				return err
			}
		}
	} else {
		if err := s.sendSample(sampleSel, f, send); err != nil {
			return err
		}
		if evSeq, fwSeq, err = s.sendChanges(changeSel, 0, 0, send); err != nil {
			return err
		}
	}
	if err := s.sendSync(stream); err != nil {
		return err
	}

	var sampleTick, heartbeatTick <-chan time.Time
	if len(sampleSel) > 0 {
		t := time.NewTicker(sampleInterval(sub))
		defer t.Stop()
		sampleTick = t.C
	}
	if hb := heartbeatInterval(reqs); hb > 0 {
		t := time.NewTicker(hb)
		defer t.Stop()
		heartbeatTick = t.C
	}
	for {
		select {
		case <-stream.Context().Done():
			return stream.Context().Err()
		case <-s.stopping:
			return errShuttingDown
		case <-sampleTick:
			if err := s.sendSample(sampleSel, f, send); err != nil {
				return err
			}
		case <-heartbeatTick:
			// Re-send current values for the subscriptions that asked for a
			// heartbeat, so a client can tell unchanged from stale: their whole
			// ON_CHANGE snapshot, and (for a sampled one) everything
			// suppress_redundant held back since the last send. Subscriptions
			// without a heartbeat are not re-sent.
			if _, _, err := s.sendChanges(modes.hbChange, 0, 0, send); err != nil {
				return err
			}
			if modes.hbSample && f != nil && len(sampleSel) > 0 {
				f.reset()
				if err := s.sendSample(sampleSel, f, send); err != nil {
					return err
				}
			}
		case <-wake:
			wake = s.store.Changed()
			if evSeq, fwSeq, err = s.sendChanges(changeSel, evSeq, fwSeq, send); err != nil {
				return err
			}
		}
	}
}

// streamSender sends a notification as a SubscribeResponse update.
func streamSender(stream gpb.GNMI_SubscribeServer) func(*gpb.Notification) error {
	return func(n *gpb.Notification) error {
		return stream.Send(&gpb.SubscribeResponse{Response: &gpb.SubscribeResponse_Update{Update: n}})
	}
}

// sendSnapshot streams the selected part of the current telemetry, event-log
// and firmware snapshot (ONCE, POLL).
func (s *Server) sendSnapshot(stream gpb.GNMI_SubscribeServer, sel selection) error {
	return s.sendSample(sel, nil, streamSender(stream))
}

// sendSnapshotFiltered is sendSample to a stream (one SAMPLE tick).
func (s *Server) sendSnapshotFiltered(stream gpb.GNMI_SubscribeServer, f *sampleFilter, sel selection) error {
	return s.sendSample(sel, f, streamSender(stream))
}

// sendSample sends one SAMPLE tick of what sel selects. A store family no path
// selects is not copied at all. A non-nil f applies suppress_redundant:
// unchanged telemetry leaves are dropped and samples with nothing left to report
// are skipped; event-log entries and firmware readings are sent whole, and only
// when stored or changed since the stream's last sample. Without f, every tick
// sends the whole buffer.
func (s *Server) sendSample(sel selection, f *sampleFilter, send func(*gpb.Notification) error) error {
	if len(sel) == 0 {
		return nil
	}
	now := time.Now()
	if sel.wants(kindTelemetry) {
		keep := func(n *gpb.Notification) *gpb.Notification { return n }
		if f != nil {
			keep = f.keep
		}
		if err := s.sendTelemetry(sel, s.store.Snapshot(), now, keep, send); err != nil {
			return err
		}
	}
	if sel.wants(kindEventLog) {
		var events []model.EventLogEntry
		if f != nil {
			events, f.eventSeq = s.store.EventsSince(f.eventSeq)
		} else {
			events = s.store.EventSnapshot()
		}
		if err := s.sendEvents(sel, events, now, send); err != nil {
			return err
		}
	}
	if sel.wants(kindFirmware) {
		var firmware []model.FirmwareSample
		if f != nil {
			firmware, f.firmwareSeq = s.store.FirmwareSince(f.firmwareSeq)
		} else {
			firmware = s.store.FirmwareSnapshot()
		}
		if err := s.sendFirmware(sel, firmware, now, send); err != nil {
			return err
		}
	}
	return nil
}

// sendChanges sends the event-log entries and firmware readings stored after
// sequences evSeq and fwSeq that sel selects, and returns the sequences to
// pass next time. Zero sequences send everything the store holds.
func (s *Server) sendChanges(sel selection, evSeq, fwSeq uint64, send func(*gpb.Notification) error) (uint64, uint64, error) {
	if len(sel) == 0 {
		return evSeq, fwSeq, nil
	}
	now := time.Now()
	if sel.wants(kindEventLog) {
		var events []model.EventLogEntry
		events, evSeq = s.store.EventsSince(evSeq)
		if err := s.sendEvents(sel, events, now, send); err != nil {
			return evSeq, fwSeq, err
		}
	}
	if sel.wants(kindFirmware) {
		var firmware []model.FirmwareSample
		firmware, fwSeq = s.store.FirmwareSince(fwSeq)
		if err := s.sendFirmware(sel, firmware, now, send); err != nil {
			return evSeq, fwSeq, err
		}
	}
	return evSeq, fwSeq, nil
}

// sendTelemetry sends the selected samples, each passed through keep (the
// suppress_redundant filter, or identity) after leaf selection.
func (s *Server) sendTelemetry(sel selection, samples []model.Sample, now time.Time,
	keep func(*gpb.Notification) *gpb.Notification, send func(*gpb.Notification) error) error {
	for _, x := range samples {
		p := sel.pick(sampleRecord(x))
		if !p.ok {
			continue
		}
		n := p.trim(notificationFor(x, sampleTime(x, now)), kindTelemetry)
		if n == nil {
			continue
		}
		if n = keep(n); n == nil {
			continue
		}
		if err := send(s.notifWithPortIDs(n)); err != nil {
			return err
		}
	}
	return nil
}

// sendEvents sends the selected event-log entries.
func (s *Server) sendEvents(sel selection, events []model.EventLogEntry, now time.Time, send func(*gpb.Notification) error) error {
	for _, e := range events {
		p := sel.pick(eventRecord(e))
		if !p.ok {
			continue
		}
		if n := p.trim(eventNotificationFor(e, now), kindEventLog); n != nil {
			if err := send(s.notifWithPortIDs(n)); err != nil {
				return err
			}
		}
	}
	return nil
}

// sendFirmware sends the selected firmware readings.
func (s *Server) sendFirmware(sel selection, firmware []model.FirmwareSample, now time.Time, send func(*gpb.Notification) error) error {
	for _, fw := range firmware {
		p := sel.pick(firmwareRecord(fw))
		if !p.ok {
			continue
		}
		if n := p.trim(firmwareNotificationFor(fw, now), kindFirmware); n != nil {
			if err := send(s.notifWithPortIDs(n)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Server) sendSync(stream gpb.GNMI_SubscribeServer) error {
	return stream.Send(&gpb.SubscribeResponse{
		Response: &gpb.SubscribeResponse_SyncResponse{SyncResponse: true},
	})
}

// sampleInterval returns the smallest positive sample_interval across the
// subscriptions that are sampled (SAMPLE, or TARGET_DEFINED for telemetry),
// defaulting to 10s. ON_CHANGE subscriptions have no interval.
func sampleInterval(sub *gpb.SubscriptionList) time.Duration {
	const def = 10 * time.Second
	best := time.Duration(0)
	for _, sc := range sub.Subscription {
		if sc.GetMode() == gpb.SubscriptionMode_ON_CHANGE {
			continue
		}
		if sc.SampleInterval > 0 {
			d := time.Duration(sc.SampleInterval)
			if best == 0 || d < best {
				best = d
			}
		}
	}
	if best <= 0 {
		return def
	}
	return best
}

// heartbeatInterval returns the smallest positive heartbeat_interval requested,
// or 0 for none. Every subscription with a heartbeat is re-sent at that one
// period; subscriptions without one never are.
func heartbeatInterval(reqs []subReq) time.Duration {
	best := time.Duration(0)
	for _, r := range reqs {
		if r.heartbeat > 0 && (best == 0 || r.heartbeat < best) {
			best = r.heartbeat
		}
	}
	return best
}

// suppressRedundant reports whether any subscription requested
// suppress_redundant. It applies to the whole stream (a known gap: the gNMI
// spec makes it per subscription).
func suppressRedundant(sub *gpb.SubscriptionList) bool {
	for _, sc := range sub.GetSubscription() {
		if sc.GetSuppressRedundant() {
			return true
		}
	}
	return false
}
