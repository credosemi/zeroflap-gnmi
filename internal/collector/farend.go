// Far-end firmware re-reads. The local module is characterized: its worker
// reads its identity, sees it leave and come back, and re-reads its firmware
// with its static data. A far end is not: nothing reads its identity, so a far
// end that drops and comes back (its host reset it, it was updated from its own
// host, it was swapped for another) would keep the firmware reading taken when
// the local module was first seen.
//
// The telemetry routine reads every remote link anyway, and each reply says
// enough: whether the link is up, the far end's serial, and link-up-time, which
// restarts when the link comes back. observeFarEnd folds them into one pass per
// far-end module; settleFarEnds marks a far end that came back (a link last
// seen down is up, a link-up-time went backwards between passes so the link
// restarted unseen, or the serial changed) and re-reads its firmware right
// after the pass. There is no firmware schedule: this, the static capture and
// the operator's `firmware read` are the only reads. The same pass clears a far
// end owed its onboarding clear once it is seen up (onboardFarEnd).
package collector

import (
	"context"
	"strings"
	"time"

	"github.com/credosemi/zf-gnmi/internal/model"
)

// farEndRereadGap is the least time between two firmware reads of one far-end
// module (Collector.farEndGap), so a flapping link is not re-read on every
// pass. A change seen inside the gap is kept and read once the gap ends.
const farEndRereadGap = time.Minute

// farLink is one remote link of a far-end module, as the telemetry routine
// reads it.
type farLink struct {
	dport int
	side  string
}

// farEnd is the worker's view of one far-end module. Worker-owned, like cable;
// forgotten when the local module is captured as a new cable (captureStatic).
type farEnd struct {
	seen      bool              // a telemetry pass has looked at it
	up        bool              // the last pass saw one of its links up
	serial    string            // its serial as last seen; "" until seen
	upTime    map[farLink]int64 // link-up-time last seen per link
	needsRead bool              // it changed (or its last read failed) and is due a firmware read
	lastRead  time.Time         // the last firmware read of it, good or bad
	lastClear time.Time         // the last try at its owed onboarding clear (onboardFarEnd)
}

// farPass is what one telemetry pass saw of one far-end module.
type farPass struct {
	up      bool   // one of its links was read and up
	bounced bool   // a link's link-up-time went backwards since the last pass
	serial  string // the serial an up link reported
}

func (w *moduleWorker) farEnd(m int) *farEnd {
	f := w.farEnds[m]
	if f == nil {
		f = &farEnd{upTime: map[farLink]int64{}}
		w.farEnds[m] = f
	}
	return f
}

// observeFarEnd folds one remote telemetry read into pass: tel, or err when the
// read failed. A failed read or a link that is down counts as the far end not
// being there; either way, its coming back is what matters.
func (w *moduleWorker) observeFarEnd(pass map[int]*farPass, info cableInfo, dport int, side string, tel *model.Telemetry, err error) {
	m := moduleOf(info, "Remote", dport)
	p := pass[m]
	if p == nil {
		p = &farPass{}
		pass[m] = p
	}
	if err != nil || tel == nil || !tel.LinkStatus {
		return
	}
	p.up = true
	if tel.SerialNumber != nil {
		if sn := strings.TrimSpace(*tel.SerialNumber); sn != "" {
			p.serial = sn
		}
	}
	if tel.LinkUpTime != nil {
		f := w.farEnd(m)
		k := farLink{dport: dport, side: side}
		if prev, ok := f.upTime[k]; ok && *tel.LinkUpTime < prev {
			p.bounced = true
		}
		f.upTime[k] = *tel.LinkUpTime
	}
}

// settleFarEnds applies one telemetry pass to the far-end state and re-reads the
// firmware of every far end that is up and due. The first pass after a cable is
// captured only records what it sees: the static capture has just read them.
func (w *moduleWorker) settleFarEnds(ctx context.Context, info cableInfo, pass map[int]*farPass) {
	now := time.Now()
	var due []moduleLink
	for _, l := range w.c.moduleLinksAt(info, "Remote") {
		p := pass[l.module]
		if p == nil {
			continue
		}
		f := w.farEnd(l.module)
		if p.up && w.farOwed[l.module] && now.Sub(f.lastClear) >= w.c.farEndGap {
			w.onboardFarEnd(ctx, info, l)
		}
		if p.up {
			back := f.seen && !f.up
			swapped := f.serial != "" && p.serial != "" && p.serial != f.serial
			if back || p.bounced || swapped {
				if !f.needsRead {
					w.c.log.Debug("far end came back; firmware re-read due",
						"interface", w.iface, "module", w.module, "far_module", l.module,
						"back", back, "link_restarted", p.bounced, "serial_changed", swapped)
				}
				f.needsRead = true
			}
			if p.serial != "" {
				f.serial = p.serial
			}
		}
		f.seen, f.up = true, p.up
		if f.needsRead && f.up && now.Sub(f.lastRead) >= w.c.farEndGap {
			due = append(due, l)
		}
	}
	if len(due) == 0 {
		return
	}
	if err := w.c.captureFirmwareLinks(ctx, w, "Remote", info, due); err != nil {
		w.c.log.Debug("far-end firmware re-read failed", "interface", w.iface, "module", w.module, "err", err)
	}
}

// farFirmwareRead records a firmware read of far-end module m, by any path
// (static capture, re-read, the operator's read, after a firmware job): a good
// read settles it, a failed one leaves it due.
func (w *moduleWorker) farFirmwareRead(m int, ok bool, at time.Time) {
	f := w.farEnd(m)
	f.lastRead = at
	f.needsRead = !ok
}
