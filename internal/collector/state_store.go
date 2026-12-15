package collector

import (
	"fmt"

	"github.com/credosemi/zf-gnmi/internal/model"
	"github.com/credosemi/zf-gnmi/internal/persist"
)

// SetPersist attaches the on-disk state store (event-log cursors, interface
// modes, desired auto-shutdown and the onboarding ledger). Call it before Run;
// a nil store (the default) runs memory-only.
func (c *Collector) SetPersist(p *persist.Store) {
	c.persist = p
}

// restoreState loads the persistence snapshot before workers start. Cursors
// stay collector-owned until a worker has characterized its module and can
// validate the saved module serial.
func (c *Collector) restoreState() {
	if c.persist == nil {
		return
	}
	cursors := c.persist.Cursors()
	c.persistMu.Lock()
	for k, v := range cursors {
		c.persistCursors[elogKey{iface: k.Iface, target: k.Target, module: k.Module}] =
			elogCursor{uid: v.UID, serial: v.Serial, remoteSerial: v.RemoteSerial}
	}
	onboarded := c.persist.Onboarded()
	for sn, o := range onboarded {
		c.onboarded[sn] = o
	}
	c.persistMu.Unlock()
	c.adoptPresent = c.persist.AdoptPresent()
	if c.adoptPresent {
		c.log.Info("state store predates the onboarding ledger: modules in place are adopted, not onboarded")
	}
	modes := c.persist.Modes()
	for iface, m := range modes {
		c.state.SetMode(iface, m)
	}
	asd := c.persist.AutoShutdown()
	for iface, v := range asd {
		c.state.SetAutoShutdown(iface, v)
	}
	c.mu.Lock()
	workers := make([]*moduleWorker, 0, len(c.workers))
	for _, w := range c.workers {
		workers = append(workers, w)
	}
	c.mu.Unlock()
	for _, w := range workers {
		if mode, ok := modes[w.iface]; ok {
			w.restoreMode(mode)
		}
	}
	c.log.Info("restored state", "path", c.persist.Path(), "cursors", len(cursors), "modes", len(modes),
		"autoShutdown", len(asd), "onboarded", len(onboarded))
}

// persistAutoShutdown writes operator-set desired auto-shutdown values through
// to the state store, reporting a failed write as persistModes does.
func (c *Collector) persistAutoShutdown(vals map[string]model.AutoShutdown) string {
	if err := c.persist.SetAutoShutdown(vals); err != nil {
		c.log.Warn("state store: auto-shutdown write failed; applied but not persisted", "interfaces", len(vals), "err", err)
		return fmt.Sprintf("applied but not persisted: %v", err)
	}
	return ""
}

// persistModes writes operator-set modes through to the state store. The modes
// are already applied; a failed write is reported (logged, and returned as a
// job-detail note) but does not undo them.
func (c *Collector) persistModes(modes map[string]model.OperationMode) string {
	if err := c.persist.SetModes(modes); err != nil {
		c.log.Warn("state store: mode write failed; applied but not persisted", "interfaces", len(modes), "err", err)
		return fmt.Sprintf("applied but not persisted: %v", err)
	}
	return ""
}

// StateDump returns the state store's contents for display, or an empty dump
// when running without one.
func (c *Collector) StateDump() model.StateDump {
	return c.persist.Dump()
}

// restoreEventCursor copies a persisted cursor into its owning worker only
// after the worker knows the current module identity. Unknown serials are
// trusted; a known mismatch invalidates the cursor before it can skip entries.
func (c *Collector) restoreEventCursor(w *moduleWorker, k elogKey, serial, remoteSerial string) {
	if _, loaded := w.cursorLoaded[k]; !loaded {
		w.cursorLoaded[k] = struct{}{}
		c.persistMu.Lock()
		if v, ok := c.persistCursors[k]; ok {
			w.elogCursors[k] = v
		}
		c.persistMu.Unlock()
	}
	v, ok := w.elogCursors[k]
	if !ok {
		return
	}
	switch {
	case serial != "" && v.serial != "" && serial != v.serial:
		c.log.Info("event-log cursor dropped: module changed",
			"interface", k.iface, "target", k.target, "was", v.serial, "now", serial)
	case remoteSerial != "" && v.remoteSerial != "" && remoteSerial != v.remoteSerial:
		c.log.Info("event-log cursor dropped: far-end module changed",
			"interface", k.iface, "far_module", k.module, "was", v.remoteSerial, "now", remoteSerial)
	default:
		if v.serial == "" {
			v.serial = serial
		}
		if remoteSerial != "" {
			v.remoteSerial = remoteSerial
		}
		w.elogCursors[k] = v
		c.saveEventCursor(k, v)
		return
	}
	delete(w.elogCursors, k)
	c.deleteEventCursor(k)
}

// saveEventCursor records a worker's resume point for the next batched bbolt
// write. The worker keeps the live cursor and identity; the collector mirrors
// it only for persistence.
func (c *Collector) saveEventCursor(k elogKey, next elogCursor) {
	if next.uid < 0 {
		return
	}
	c.persistMu.Lock()
	defer c.persistMu.Unlock()
	prev, ok := c.persistCursors[k]
	if ok && prev == next {
		return
	}
	c.persistCursors[k] = next
	c.cursorDirty[k] = struct{}{}
}

// flushEventCursors writes all worker advances since the previous flush in one
// bbolt transaction. A crash before the flush re-reads those entries after
// restart; a failed write leaves them dirty for the next flush.
func (c *Collector) flushEventCursors() {
	if c.persist == nil {
		return
	}
	c.persistMu.Lock()
	defer c.persistMu.Unlock()
	batch := make(map[persist.CursorKey]persist.Cursor, len(c.cursorDirty))
	for k := range c.cursorDirty {
		v, ok := c.persistCursors[k]
		if !ok {
			continue
		}
		batch[persistKey(k)] = persist.Cursor{UID: v.uid, Serial: v.serial, RemoteSerial: v.remoteSerial}
	}
	clear(c.cursorDirty)
	if err := c.persist.SaveCursors(batch); err != nil {
		c.log.Warn("state store: event-log cursor write failed", "cursors", len(batch), "err", err)
		for k := range batch {
			ek := elogKey{iface: k.Iface, target: k.Target, module: k.Module}
			if _, ok := c.persistCursors[ek]; ok {
				c.cursorDirty[ek] = struct{}{}
			}
		}
	}
}

func (c *Collector) deleteEventCursor(k elogKey) {
	c.persistMu.Lock()
	defer c.persistMu.Unlock()
	delete(c.persistCursors, k)
	delete(c.cursorDirty, k)
	if err := c.persist.DeleteCursor(persistKey(k)); err != nil {
		c.log.Warn("state store: event-log cursor delete failed", "interface", k.iface, "far_module", k.module,
			"target", k.target, "err", err)
	}
}

func (c *Collector) deleteInterfaceEventCursors(iface string) {
	c.persistMu.Lock()
	defer c.persistMu.Unlock()
	for k := range c.persistCursors {
		if k.iface == iface {
			delete(c.persistCursors, k)
			delete(c.cursorDirty, k)
			if err := c.persist.DeleteCursor(persistKey(k)); err != nil {
				c.log.Warn("state store: event-log cursor delete failed", "interface", k.iface,
					"target", k.target, "far_module", k.module, "err", err)
			}
		}
	}
}

func persistKey(k elogKey) persist.CursorKey {
	return persist.CursorKey{Iface: k.iface, Target: k.target, Module: k.module}
}
