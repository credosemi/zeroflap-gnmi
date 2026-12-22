// The worker's periodic routines over its module: telemetry, event-log capture,
// time sync and auto-shutdown. Each is one function from (ctx, info) to a
// linkTally that the loop runs on its own cadence (moduleWorker.loop) and an
// operator can run on demand as a job (fanOut); the body is the same, only the
// trigger differs. Firmware has a routine body too, but no cadence: the worker
// reads it with a cable's static data, re-reads a far end the telemetry routine
// sees come back (farend.go), and an operator can re-run it on demand.
package collector

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/credosemi/zf-gnmi/internal/model"
)

// routineKinds are the periodic routines, in the order the loop considers them
// when several are due at once.
var routineKinds = []model.OpKind{model.OpTelemetry, model.OpEventCapture, model.OpSyncTime, model.OpAutoShutdown}

// routineInterval is the configured cadence for a routine; zero disables it.
func (c *Collector) routineInterval(op model.OpKind) time.Duration {
	switch op {
	case model.OpTelemetry:
		return c.cfg.PollInterval
	case model.OpEventCapture:
		return c.cfg.EventLogInterval
	case model.OpSyncTime:
		return c.cfg.TimeSyncInterval
	case model.OpAutoShutdown:
		return c.cfg.AutoShutdownInterval
	}
	return 0
}

// routineName is a routine's name as the operator sees it in
// `zfctl schedules`.
func routineName(op model.OpKind) string {
	switch op {
	case model.OpTelemetry:
		return "telemetry"
	case model.OpEventCapture:
		return "event-log"
	case model.OpSyncTime:
		return "time-sync"
	case model.OpAutoShutdown:
		return "auto-shutdown"
	}
	return string(op)
}

// runRoutine runs one routine of kind op on the worker's module, which the
// caller has established is a ready ZeroFlap module (info). record, if non-nil, is
// told each link's outcome (an on-demand job's registry hook); the loop passes
// nil.
func (w *moduleWorker) runRoutine(ctx context.Context, op model.OpKind, info cableInfo, record func(ok bool, reason string)) linkTally {
	switch op {
	case model.OpTelemetry:
		return w.telemetryRoutine(ctx, info, record)
	case model.OpEventCapture:
		return w.eventLogRoutine(ctx, info, record)
	case model.OpSyncTime:
		return w.timeSyncRoutine(ctx, info, record)
	case model.OpFirmware:
		return w.firmwareRoutine(ctx, info, record)
	case model.OpAutoShutdown:
		return w.autoShutdownRoutine(ctx, info, record)
	}
	return linkTally{w: w}
}

// routineLinks is how many links a routine of kind op works on a module.
func (c *Collector) routineLinks(op model.OpKind, info cableInfo) int {
	switch op {
	case model.OpTelemetry:
		return c.telemetryLinksFor(c.modulePorts(info))
	case model.OpEventCapture:
		return c.moduleLinksFor(info)
	case model.OpSyncTime:
		return c.timeSyncLinksFor(info)
	case model.OpFirmware:
		return len(c.firmwareTargets())
	case model.OpAutoShutdown:
		return 1 // the local module only
	}
	return 0
}

// firmwareTargets are the targets firmware is read for: the configured ones, or
// the local module alone.
func (c *Collector) firmwareTargets() []string {
	if len(c.cfg.Targets) == 0 {
		return []string{""}
	}
	return c.cfg.Targets
}

// firmwareRoutine re-reads the module's firmware revisions for every target, as
// captureStatic does when the cable is first seen, and stores them.
func (w *moduleWorker) firmwareRoutine(ctx context.Context, info cableInfo, record func(bool, string)) linkTally {
	c := w.c
	tally := linkTally{w: w}
	for _, target := range c.firmwareTargets() {
		w.at(0, target, "")
		if err := c.captureFirmware(ctx, w, target, info); err != nil {
			reason := fmt.Sprintf("%s (%s firmware): %v", w.iface, firmwareTargetLabel(target), err)
			tally.fail(fmt.Errorf("%s", reason))
			if record != nil {
				record(false, reason)
			}
			continue
		}
		tally.ok++
		if record != nil {
			record(true, "")
		}
	}
	return tally
}

// telemetryRoutine reads every configured link's telemetry and replaces the
// interface's rows in the store with what it read. What the remote reads say
// of each far end then decides whether one came back and is due a firmware
// re-read (settleFarEnds).
func (w *moduleWorker) telemetryRoutine(ctx context.Context, info cableInfo, record func(bool, string)) linkTally {
	c := w.c
	m, iface := w.module, w.iface
	tally := linkTally{w: w}
	var samples []model.Sample
	farPasses := map[int]*farPass{}
	for _, side := range c.cfg.Sides {
		for _, dport := range c.modulePorts(info) {
			for _, target := range c.cfg.Targets {
				w.at(dport, target, side)
				media := strings.EqualFold(side, "media")
				remote := strings.EqualFold(target, "remote")
				var tel *model.Telemetry
				var readAt time.Time
				err := w.tx(ctx, func() error {
					var e error
					tel, e = newModuleSession(w.transport(), m, info).telemetry(ctx, remote, media, dport, c.cfg.Attempts)
					if e == nil {
						readAt = time.Now().UTC()
					}
					return e
				})
				if remote {
					w.observeFarEnd(farPasses, info, dport, side, tel, err)
				}
				if err != nil {
					reason := fmt.Sprintf("dport%d %s/%s: %v", dport, side, target, err)
					tally.fail(fmt.Errorf("%s", reason))
					if record != nil {
						record(false, reason)
					}
					c.log.Debug("telemetry read failed",
						"interface", iface, "module", m, "side", side, "dport", dport, "target", target, "err", err)
					continue
				}
				samples = append(samples, model.Sample{
					Interface: iface,
					Dport:     dport,
					Side:      side,
					Target:    target,
					Module:    moduleOf(info, target, dport),
					Mode:      w.currentMode(),
					UpdatedAt: readAt,
					Telemetry: *tel,
				})
				tally.ok++
				if record != nil {
					record(true, "")
				}
			}
		}
	}
	c.store.SetInterface(iface, samples)
	c.log.Debug("telemetry routine", "interface", iface, "module", m, "samples", len(samples), "failed", tally.failed)
	// A pass cut short says nothing about the far ends.
	if len(farPasses) > 0 && ctx.Err() == nil {
		w.settleFarEnds(ctx, info, farPasses)
	}
	return tally
}

// eventLogRoutine drains every module's new event-log entries into the store:
// the local module's log, and each far-end module's (read through its
// representative dport). A module counts as succeeded when its read
// succeeded, entries or not.
func (w *moduleWorker) eventLogRoutine(ctx context.Context, info cableInfo, record func(bool, string)) linkTally {
	c := w.c
	iface := w.iface
	tally := linkTally{w: w}
	for _, l := range c.moduleLinksMatching(info, model.EventScope{}) {
		w.at(l.dport, l.target, "")
		k := elogKey{iface: iface, target: l.target, module: l.module}
		var remoteSerial string
		if l.remote {
			remoteSerial = c.store.RemoteSerial(iface, l.dport)
		}
		c.restoreEventCursor(w, k, info.serial, remoteSerial)
		entries, cursor, err := c.drainEventLog(ctx, w, info, iface, l, k)
		if err != nil {
			reason := eventLabel(iface, l.target, l.module) + ": " + err.Error()
			tally.fail(fmt.Errorf("%s", reason))
			if record != nil {
				record(false, reason)
			}
		} else {
			tally.ok++
			if record != nil {
				record(true, "")
			}
		}
		if len(entries) > 0 {
			c.store.AppendEvents(entries)
		}
		w.setEventCursor(k, cursor, info.serial, remoteSerial)
	}
	c.flushEventCursors()
	return tally
}

// timeSyncRoutine sets the module's event-log clock(s) to the server's time. A
// 1.0 module takes one SET_MODULE_TIME for the local end and, when remote
// targets are polled, every remote; a 0.8 module one sync per event-log link.
func (w *moduleWorker) timeSyncRoutine(ctx context.Context, info cableInfo, record func(bool, string)) linkTally {
	c := w.c
	iface := w.iface
	tally := linkTally{w: w}
	sess := newModuleSession(w.transport(), w.module, info)
	if sess.v2() {
		target, scope := byte(setTimeLocal), "local"
		if c.pollsRemote() {
			target, scope = setTimeAllRemote, "local + all remotes"
		}
		w.at(0, "Local", "")
		err := w.tx(ctx, func() error { return sess.setModuleTime(ctx, target, time.Now().UnixNano(), c.cfg.Attempts) })
		if err != nil {
			reason := fmt.Sprintf("%s (telemetry 1.0 set module time, %s): %v", iface, scope, err)
			tally.fail(fmt.Errorf("%s", reason))
			if record != nil {
				record(false, reason)
			}
			c.log.Debug("module time-sync failed", "interface", iface, "scope", scope, "err", err)
			return tally
		}
		tally.ok++
		if record != nil {
			record(true, "")
		}
		return tally
	}
	for _, l := range c.moduleLinksMatching(info, model.EventScope{}) {
		w.at(l.dport, l.target, "")
		err := w.tx(ctx, func() error {
			return sess.syncEventLogTime(ctx, l.remote, l.dport, time.Now().UTC().Unix(), c.cfg.Attempts)
		})
		if err != nil {
			reason := eventLabel(iface, l.target, l.module) + ": " + err.Error()
			tally.fail(fmt.Errorf("%s", reason))
			if record != nil {
				record(false, reason)
			}
			c.log.Debug("event-log time-sync failed", "interface", iface, "target", l.target, "far_module", l.module, "err", err)
			continue
		}
		tally.ok++
		if record != nil {
			record(true, "")
		}
	}
	return tally
}

// placeholderSample is the one row an interface shows in telemetry when its
// module has nothing to read: the reason (the module's state, or the mode that
// keeps the worker from collecting) in status. It sits at target local, module
// 0, dport 0, with no side.
func (w *moduleWorker) placeholderSample(status string) model.Sample {
	return model.Sample{Interface: w.iface, Target: "Local", Module: 0, Dport: 0, Mode: w.currentMode(),
		UpdatedAt: time.Now().UTC(), Status: status}
}
