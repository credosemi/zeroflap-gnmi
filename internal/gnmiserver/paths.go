package gnmiserver

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"

	"github.com/credosemi/zf-gnmi/internal/model"
)

// origin is the gNMI path origin used for all Credo telemetry.
const origin = "credo"

// moduleElems is the keyed path down to one module:
// interfaces/interface[name]/target[target]/module[module].
func moduleElems(iface, target string, module int) []*gpb.PathElem {
	return []*gpb.PathElem{
		{Name: "interfaces"},
		{Name: "interface", Key: map[string]string{"name": iface}},
		{Name: "target", Key: map[string]string{"target": strings.ToLower(target)}},
		{Name: "module", Key: map[string]string{"module": strconv.Itoa(module)}},
	}
}

// notificationFor builds one gNMI Notification for a telemetry sample. The
// link identity becomes a keyed path prefix,
// interfaces/interface/target/module/dport/side/telemetry; each present metric
// becomes a leaf Update under it.
func notificationFor(s model.Sample, ts time.Time) *gpb.Notification {
	prefix := &gpb.Path{
		Origin: origin,
		Elem: append(moduleElems(s.Interface, s.Target, s.Module),
			&gpb.PathElem{Name: "dport", Key: map[string]string{"id": strconv.Itoa(s.Dport)}},
			&gpb.PathElem{Name: "side", Key: map[string]string{"side": strings.ToLower(s.Side)}},
			&gpb.PathElem{Name: "telemetry"},
		),
	}

	t := &s.Telemetry
	b := &updateBuilder{}

	if s.Mode != "" {
		b.add(leaf("operation-mode"), strVal(string(s.Mode)))
	}
	if s.Status != "" {
		// Placeholder (not ready, or skipped by mode): only identity + reason, no metrics.
		b.add(leaf("status"), strVal(s.Status))
		return &gpb.Notification{
			Timestamp: ts.UnixNano(),
			Prefix:    prefix,
			Update:    b.updates,
		}
	}
	b.boolLeaf("link-status", t.LinkStatus)
	if t.TelemetryVersion > 0 {
		b.add(leaf("telemetry-version"), strVal(model.TelemetryVersionName(t.TelemetryVersion)))
	}
	b.intLeaf("rating-score", t.RatingScore)
	b.intLeaf("link-down-counter", t.LinkDownCounter)
	b.intLeaf("link-up-time", t.LinkUpTime)
	b.strLeaf("serial-number", t.SerialNumber)

	b.intLeaf("module-flag", t.ModuleFlag)
	b.intLeaf("optical-power-flag", t.OpticalPowerFlag)
	b.intLeaf("optical-laser-bias-flag", t.OpticalLaserBiasFlag)
	// The registers above, one leaf per condition they carry, so a client reads
	// a flag by name instead of decoding the byte. Clear bits are sent too:
	// a leaf that simply stopped arriving would leave a flag stuck set, since
	// nothing here deletes leaves.
	for _, f := range t.FlagBits {
		b.boolLeaf(strings.ReplaceAll(f.Name, "_", "-"), f.Set)
	}

	b.floatLeaf("mpi", t.MPI)
	b.floatLeaf("snr", t.SNR)
	b.floatLeaf("ltp", t.LTP)
	b.floatLeaf("temperature", t.Temperature)
	b.floatLeaf("voltage", t.Voltage)
	b.floatLeaf("laser-temperature", t.LaserTemperature)

	b.floatLeaf("optical-tx-power-min", t.OpticalTxPowerMin)
	b.floatLeaf("optical-tx-power-max", t.OpticalTxPowerMax)
	b.floatLeaf("optical-rx-power-min", t.OpticalRxPowerMin)
	b.floatLeaf("optical-rx-power-max", t.OpticalRxPowerMax)

	b.floatLeaf("pre-fec-ber", t.PreFecBer)
	b.intLeaf("post-fec-errors", t.PostFecErrors)
	if bin, ok := t.FecBinMax(); ok {
		b.add(leaf("fec-bin-max"), intVal(int64(bin)))
	}

	b.intLeaf("shuffle-data-path-id", t.ShuffleDataPathID)
	b.strLeaf("shuffle-ib-detection-status", t.ShuffleIbDetectionStatus)

	if cat := t.LowestCategory(); cat != "" {
		b.add(leaf("lowest-rating-category"), strVal(cat))
	}

	for i, v := range t.EyeHeight {
		b.add(keyedLeaf("eye-height", "level", i), intVal(v))
	}
	for i, v := range t.FecHistogram {
		b.add(keyedLeaf("fec-histogram", "bin", i), intVal(v))
	}

	return &gpb.Notification{
		Timestamp: ts.UnixNano(),
		Prefix:    prefix,
		Update:    b.updates,
	}
}

// eventNotificationFor builds one gNMI Notification for an event-log entry. The
// module identity (interface, target, module) plus the entry's unique id form a
// keyed path prefix, interfaces/interface/target/module/event-log/entry[uid];
// the decoded fields are leaf Updates.
func eventNotificationFor(e model.EventLogEntry, ts time.Time) *gpb.Notification {
	prefix := &gpb.Path{
		Origin: origin,
		Elem: append(moduleElems(e.Interface, e.Target, e.Module),
			&gpb.PathElem{Name: "event-log"},
			&gpb.PathElem{Name: "entry", Key: map[string]string{"uid": strconv.FormatUint(uint64(e.UID), 10)}},
		),
	}
	b := &updateBuilder{}
	b.add(leaf("timestamp"), strVal(e.Timestamp))
	b.add(leaf("capture-timestamp"), strVal(e.CaptureTimestamp))
	if e.Mode != "" {
		b.add(leaf("operation-mode"), strVal(string(e.Mode)))
	}
	b.add(leaf("event"), strVal(e.Event))
	b.add(leaf("event-id"), intVal(int64(e.EventID)))
	b.add(leaf("detail1"), strVal(fmt.Sprintf("0x%08X", e.Detail1)))
	b.add(leaf("detail2"), strVal(fmt.Sprintf("0x%08X", e.Detail2)))
	if e.Detail1Desc != "" {
		b.add(leaf("detail1-desc"), strVal(e.Detail1Desc))
	}
	if e.Detail2Desc != "" {
		b.add(leaf("detail2-desc"), strVal(e.Detail2Desc))
	}
	// Revision-2 (32-byte) entries carry two more detail words.
	if e.Revision == 2 {
		b.add(leaf("detail3"), strVal(fmt.Sprintf("0x%08X", e.Detail3)))
		b.add(leaf("detail4"), strVal(fmt.Sprintf("0x%08X", e.Detail4)))
		if e.Detail3Desc != "" {
			b.add(leaf("detail3-desc"), strVal(e.Detail3Desc))
		}
		if e.Detail4Desc != "" {
			b.add(leaf("detail4-desc"), strVal(e.Detail4Desc))
		}
	}

	return &gpb.Notification{
		Timestamp: ts.UnixNano(),
		Prefix:    prefix,
		Update:    b.updates,
	}
}

// firmwareNotificationFor builds one gNMI Notification for a firmware reading.
// The module identity (interface, target, module — firmware has no dport or
// side dimension) becomes a keyed path prefix,
// interfaces/interface/target/module/firmware; each present image revision, its
// role and the local module identity it was captured for become leaf Updates.
func firmwareNotificationFor(s model.FirmwareSample, ts time.Time) *gpb.Notification {
	prefix := &gpb.Path{
		Origin: origin,
		Elem: append(moduleElems(s.Interface, s.Target, s.Module),
			&gpb.PathElem{Name: "firmware"},
		),
	}
	b := &updateBuilder{}
	if s.Mode != "" {
		b.add(leaf("operation-mode"), strVal(string(s.Mode)))
	}
	if s.PartNumber != "" {
		b.add(leaf("part-number"), strVal(s.PartNumber))
	}
	if s.Serial != "" {
		b.add(leaf("serial"), strVal(s.Serial))
	}
	fw := s.Firmware
	b.add(leaf("status-flags"), intVal(int64(fw.StatusFlags)))
	if fw.ImageA != "" {
		b.add(leaf("image-a"), strVal(fw.ImageA))
	}
	if fw.ImageB != "" {
		b.add(leaf("image-b"), strVal(fw.ImageB))
	}
	if fw.ImageBoot != "" {
		b.add(leaf("image-boot"), strVal(fw.ImageBoot))
	}
	if fw.Operational != "" {
		b.add(leaf("operational"), strVal(fw.Operational))
	}
	if fw.Administrative != "" {
		b.add(leaf("administrative"), strVal(fw.Administrative))
	}
	// The module runs an image it will not boot next: it falls back on
	// its next reset unless committed. Sent only when known.
	if fw.Operational != "" && fw.Administrative != "" {
		b.add(leaf("uncommitted"), boolVal(fw.Uncommitted()))
	}
	return &gpb.Notification{
		Timestamp: ts.UnixNano(),
		Prefix:    prefix,
		Update:    b.updates,
	}
}

// updateBuilder accumulates leaf updates, skipping nil optionals.
type updateBuilder struct {
	updates []*gpb.Update
}

func (b *updateBuilder) add(path *gpb.Path, val *gpb.TypedValue) {
	b.updates = append(b.updates, &gpb.Update{Path: path, Val: val})
}

func (b *updateBuilder) boolLeaf(name string, v bool) {
	b.add(leaf(name), &gpb.TypedValue{Value: &gpb.TypedValue_BoolVal{BoolVal: v}})
}

func (b *updateBuilder) intLeaf(name string, v *int64) {
	if v != nil {
		b.add(leaf(name), intVal(*v))
	}
}

func (b *updateBuilder) floatLeaf(name string, v *float64) {
	if v != nil {
		b.add(leaf(name), &gpb.TypedValue{Value: &gpb.TypedValue_DoubleVal{DoubleVal: *v}})
	}
}

func (b *updateBuilder) strLeaf(name string, v *string) {
	if v != nil {
		b.add(leaf(name), strVal(*v))
	}
}

func leaf(name string) *gpb.Path {
	return &gpb.Path{Elem: []*gpb.PathElem{{Name: name}}}
}

func keyedLeaf(name, key string, idx int) *gpb.Path {
	return &gpb.Path{Elem: []*gpb.PathElem{{Name: name, Key: map[string]string{key: strconv.Itoa(idx)}}}}
}

// jobIfaceLeaf is a job-relative path to one per-interface result leaf:
// interfaces/interface[name=<iface>]/<name>.
func jobIfaceLeaf(iface, name string) *gpb.Path {
	return &gpb.Path{Elem: []*gpb.PathElem{
		{Name: "interfaces"},
		{Name: "interface", Key: map[string]string{"name": iface}},
		{Name: name},
	}}
}

func intVal(v int64) *gpb.TypedValue {
	return &gpb.TypedValue{Value: &gpb.TypedValue_IntVal{IntVal: v}}
}

func strVal(v string) *gpb.TypedValue {
	return &gpb.TypedValue{Value: &gpb.TypedValue_StringVal{StringVal: v}}
}

func boolVal(v bool) *gpb.TypedValue {
	return &gpb.TypedValue{Value: &gpb.TypedValue_BoolVal{BoolVal: v}}
}

// setKeys are the keys a Set action path carries before its action elements.
type setKeys struct {
	iface      string
	ifaces     []string
	target     string // lowercase
	module     *int
	dport      *int
	side       string // lowercase
	hasDport   bool   // a dport element (keyed or not) is present
	hasSide    bool   // a side element is present
	badNumeric error  // a module or dport key that is not a number
}

// readSetKeys collects the interface/target/module/dport/side keys of a Set
// path. A missing key or "*" leaves that dimension wide (all).
func readSetKeys(elems []*gpb.PathElem) setKeys {
	var k setKeys
	for _, e := range elems {
		switch e.Name {
		case "interface":
			if names := splitInterfaces(keyValue(e, "name")); len(names) == 1 {
				k.iface = names[0]
			} else if len(names) > 1 {
				k.ifaces = names
			}
		case "target":
			k.target = strings.ToLower(keyValue(e, "target"))
		case "module":
			n, err := intKey(e, "module")
			if err != nil && k.badNumeric == nil {
				k.badNumeric = err
			}
			k.module = n
		case "dport":
			k.hasDport = true
			n, err := intKey(e, "id")
			if err != nil && k.badNumeric == nil {
				k.badNumeric = err
			}
			k.dport = n
		case "side":
			k.hasSide = true
			k.side = strings.ToLower(keyValue(e, "side"))
		}
	}
	return k
}

// joinPath is prefix's elements followed by path's.
func joinPath(prefix, path *gpb.Path) []*gpb.PathElem {
	var elems []*gpb.PathElem
	if prefix != nil {
		elems = append(elems, prefix.Elem...)
	}
	if path != nil {
		elems = append(elems, path.Elem...)
	}
	return elems
}

// clearScopeFromPath extracts a ClearScope from a Set path whose final two
// elements are `telemetry/clear-counters`, normally
// interfaces/interface/target/module/dport/side/telemetry/clear-counters. Any
// interface/target/module/dport/side keys narrow the scope; omitted keys leave
// it wide (all). ok is false unless clear-counters is present and immediately
// preceded by telemetry; err reports a malformed key.
func clearScopeFromPath(prefix, path *gpb.Path) (model.ClearScope, bool, error) {
	elems := joinPath(prefix, path)
	isClear := false
	for i, e := range elems {
		if e.Name == "clear-counters" {
			isClear = i > 0 && elems[i-1].Name == "telemetry"
		}
	}
	if !isClear {
		return model.ClearScope{}, false, nil
	}
	k := readSetKeys(elems)
	if k.badNumeric != nil {
		return model.ClearScope{}, true, k.badNumeric
	}
	return model.ClearScope{Interface: k.iface, Interfaces: k.ifaces, Target: k.target, Module: k.module,
		Dport: k.dport, Side: k.side}, true, nil
}

// eventAction identifies which event-log action a Set path requests.
type eventAction int

const (
	eventActionNone eventAction = iota
	eventActionClear
	eventActionSyncTime
)

// eventActionFromPath extracts an event-log action and its scope from a Set path
// whose final two elements are `event-log/clear` or `event-log/sync-time`,
// normally interfaces/interface/target/module/event-log/<action>. Any
// interface/target/module keys narrow the scope; omitted keys leave it wide
// (all). Event logs are per module, so a dport or side element is an error. ok is
// false unless a recognised action element is present and immediately preceded
// by event-log.
func eventActionFromPath(prefix, path *gpb.Path) (model.EventScope, eventAction, bool, error) {
	elems := joinPath(prefix, path)
	action := eventActionNone
	for i, e := range elems {
		if i == 0 || elems[i-1].Name != "event-log" {
			continue
		}
		switch e.Name {
		case "clear":
			action = eventActionClear
		case "sync-time":
			action = eventActionSyncTime
		}
	}
	if action == eventActionNone {
		return model.EventScope{}, action, false, nil
	}
	k := readSetKeys(elems)
	if k.hasDport || k.hasSide {
		return model.EventScope{}, action, true, fmt.Errorf("event logs are per module: select one with module[module=N], not dport or side")
	}
	if k.badNumeric != nil {
		return model.EventScope{}, action, true, k.badNumeric
	}
	return model.EventScope{Interface: k.iface, Interfaces: k.ifaces, Target: k.target, Module: k.module}, action, true, nil
}

// ratingMaskFromPath reports whether path asks to set the rating-score mask
// (interfaces/interface/target/module/dport/rating-score-mask, a bool value) and
// returns its scope. The mask is addressed per (target, dport), with no side:
// the interface/target/module/dport keys narrow it, and a missing key means all.
// A side element is an error.
func ratingMaskFromPath(prefix, path *gpb.Path) (model.ClearScope, bool, error) {
	elems := joinPath(prefix, path)
	if len(elems) == 0 || elems[len(elems)-1].Name != "rating-score-mask" {
		return model.ClearScope{}, false, nil
	}
	k := readSetKeys(elems)
	if k.hasSide {
		return model.ClearScope{}, true, fmt.Errorf("rating-score-mask has no side dimension")
	}
	if k.badNumeric != nil {
		return model.ClearScope{}, true, k.badNumeric
	}
	return model.ClearScope{Interface: k.iface, Interfaces: k.ifaces, Target: k.target, Module: k.module,
		Dport: k.dport}, true, nil
}

// routineRunFromPath extracts an on-demand routine request from a Set path whose
// final two elements are `<routine>/run` with <routine> one of telemetry,
// event-log, time-sync, firmware or auto-shutdown. Any interface keys earlier in the path
// narrow the scope (routines run per interface). ok is false for any other path.
func routineRunFromPath(prefix, path *gpb.Path) (model.OpKind, model.OpScope, bool) {
	var elems []*gpb.PathElem
	if prefix != nil {
		elems = append(elems, prefix.Elem...)
	}
	if path != nil {
		elems = append(elems, path.Elem...)
	}
	var scope model.OpScope
	var op model.OpKind
	for i, e := range elems {
		switch e.Name {
		case "run":
			if i == 0 {
				continue
			}
			switch elems[i-1].Name {
			case "telemetry":
				op = model.OpTelemetry
			case "event-log":
				op = model.OpEventCapture
			case "time-sync":
				op = model.OpSyncTime
			case "firmware":
				op = model.OpFirmware
			case "auto-shutdown":
				op = model.OpAutoShutdown
			}
		case "interface":
			if names := splitInterfaces(e.Key["name"]); len(names) == 1 {
				scope.Interface = names[0]
			} else if len(names) > 1 {
				scope.Interfaces = names
			}
		}
	}
	return op, scope, op != ""
}

// linkStateScopeFromRequest extracts a link-state query and its scope from a Get
// request rooted at a `link-state` path element. Any interface/dport/target/side
// keys narrow the returned scope; omitted keys leave it wide (all links). It
// returns ok=false for any other path, so ordinary telemetry Gets are unaffected.
func linkStateScopeFromRequest(req *gpb.GetRequest) (model.OpScope, bool) {
	for _, p := range req.GetPath() {
		var elems []*gpb.PathElem
		if pre := req.GetPrefix(); pre != nil {
			elems = append(elems, pre.Elem...)
		}
		elems = append(elems, p.Elem...)

		var scope model.OpScope
		found := false
		for _, e := range elems {
			switch e.Name {
			case "link-state":
				found = true
			case "interface":
				if names := splitInterfaces(e.Key["name"]); len(names) == 1 {
					scope.Interface = names[0]
				} else if len(names) > 1 {
					scope.Interfaces = names
				}
			case "dport":
				if v := e.Key["id"]; v != "" {
					if n, err := strconv.Atoi(v); err == nil {
						d := n
						scope.Dport = &d
					}
				}
			case "target":
				scope.Target = strings.ToLower(e.Key["target"])
			case "side":
				scope.Side = strings.ToLower(e.Key["side"])
			}
		}
		if found {
			return scope, true
		}
	}
	return model.OpScope{}, false
}

// linkStateNotifications renders per-interface activity: one notification per
// interface, keyed by name, carrying its phase (idle/busy) and, when busy, the
// running operation and current position (dport/target/side); its module
// inventory; and the outcome of its worker's last periodic routines as
// `<routine>-last-at`, `<routine>-ok`, `<routine>-failed` and
// `<routine>-reason` leaves for telemetry, event-log and time-sync.
func linkStateNotifications(states []model.LinkState) []*gpb.Notification {
	ts := time.Now().UnixNano()
	notifs := make([]*gpb.Notification, 0, len(states))
	for _, ls := range states {
		elem := []*gpb.PathElem{
			{Name: "link-state"},
			{Name: "interface", Key: map[string]string{"name": ls.Interface}},
		}
		b := &updateBuilder{}
		b.add(leaf("state"), strVal(string(ls.Phase)))
		if ls.Operation != "" {
			b.add(leaf("operation"), strVal(string(ls.Operation)))
		}
		if ls.Mode != "" {
			b.add(leaf("mode"), strVal(string(ls.Mode)))
		}
		if inv := ls.Inventory; inv.Probed {
			b.add(leaf("present"), boolVal(inv.Present))
			if inv.Present {
				b.add(leaf("credo"), boolVal(inv.IsCredo))
			}
			if inv.State != "" {
				b.add(leaf("module-state"), strVal(string(inv.State)))
			}
			if inv.FormFactor != "" {
				b.add(leaf("form-factor"), strVal(inv.FormFactor))
			}
			if inv.Vendor != "" {
				b.add(leaf("vendor"), strVal(inv.Vendor))
			}
			if inv.PartNumber != "" {
				b.add(leaf("part-number"), strVal(inv.PartNumber))
			}
			if inv.Serial != "" {
				b.add(leaf("serial"), strVal(inv.Serial))
			}
			if inv.MediaIface != "" {
				b.add(leaf("media-interface"), strVal(inv.MediaIface))
			}
			if inv.CableType != "" {
				b.add(leaf("cable-type"), strVal(inv.CableType))
			}
			if inv.RemoteCount > 0 {
				b.add(leaf("remote-count"), intVal(int64(inv.RemoteCount)))
			}
			if inv.DportsPerModule > 0 {
				b.add(leaf("dports-per-module"), intVal(int64(inv.DportsPerModule)))
			}
			if inv.IsCredo && inv.Present && inv.VersionsKnown {
				b.add(leaf("telemetry-version"), strVal(model.TelemetryVersionName(inv.TelemetryVersion)))
				b.add(leaf("event-log-revision"), intVal(int64(inv.EventLogRevision)))
			}
			if inv.FaultCause != 0 {
				b.add(leaf("fault-cause"), intVal(int64(inv.FaultCause)))
			}
		}
		if ls.AutoShutdown != "" {
			b.add(leaf("auto-shutdown-desired"), strVal(string(ls.AutoShutdown)))
		}
		if ls.AutoShutdownActual != "" {
			b.add(leaf("auto-shutdown-actual"), strVal(string(ls.AutoShutdownActual)))
		}
		if o := ls.Onboarding; o.State != "" {
			b.add(leaf("onboarding-state"), strVal(string(o.State)))
			if !o.At.IsZero() {
				b.add(leaf("onboarding-at"), strVal(o.At.UTC().Format(time.RFC3339Nano)))
			}
			if o.Serial != "" {
				b.add(leaf("onboarding-serial"), strVal(o.Serial))
			}
			if o.Reason != "" {
				b.add(leaf("onboarding-reason"), strVal(o.Reason))
			}
			if o.Job != 0 {
				b.add(leaf("onboarding-job"), strVal(strconv.FormatInt(o.Job, 10)))
			}
		}
		if ls.Dport >= 0 {
			b.add(leaf("dport"), strVal(strconv.Itoa(ls.Dport)))
		}
		if ls.Target != "" {
			b.add(leaf("target"), strVal(strings.ToLower(ls.Target)))
		}
		if ls.Side != "" {
			b.add(leaf("side"), strVal(strings.ToLower(ls.Side)))
		}
		for _, p := range []struct {
			name string
			res  model.RoutineResult
		}{{"telemetry", ls.Telemetry}, {"event-log", ls.EventLog}, {"time-sync", ls.TimeSync},
			{"auto-shutdown", ls.AutoShutdownCheck}} {
			if p.res.At.IsZero() {
				continue
			}
			b.add(leaf(p.name+"-last-at"), strVal(p.res.At.UTC().Format(time.RFC3339Nano)))
			b.add(leaf(p.name+"-ok"), boolVal(p.res.OK))
			b.add(leaf(p.name+"-links"), strVal(strconv.Itoa(p.res.Links)))
			b.add(leaf(p.name+"-failed"), strVal(strconv.Itoa(p.res.Failed)))
			if p.res.Reason != "" {
				b.add(leaf(p.name+"-reason"), strVal(p.res.Reason))
			}
		}
		notifs = append(notifs, &gpb.Notification{
			Timestamp: ts,
			Prefix:    &gpb.Path{Origin: origin, Elem: elem},
			Update:    b.updates,
		})
	}
	return notifs
}

// modeScopeFromPath extracts the interfaces whose operation_mode a Set targets,
// from a path ending in `operation-mode` under an interface key (the key value
// may be a comma-separated list). ok is false unless operation-mode is present.
func modeScopeFromPath(prefix, path *gpb.Path) ([]string, bool) {
	var elems []*gpb.PathElem
	if prefix != nil {
		elems = append(elems, prefix.Elem...)
	}
	if path != nil {
		elems = append(elems, path.Elem...)
	}
	var ifaces []string
	found := false
	for _, e := range elems {
		switch e.Name {
		case "operation-mode":
			found = true
		case "interface":
			ifaces = splitInterfaces(e.Key["name"])
		}
	}
	return ifaces, found
}

// autoShutdownScopeFromPath extracts the interfaces whose desired
// auto-shutdown setting a Set targets, from a path ending in
// `auto-shutdown/desired` under an interface key (the key value may be a
// comma-separated list), the YANG leaf interface/auto-shutdown/desired.
// `auto-shutdown/run` is the on-demand routine, not this. ok is false for any
// other path. The setting is the interface's (its local module's), so a
// target, module, dport or side element is an error rather than a scope
// silently widened to the whole interface.
func autoShutdownScopeFromPath(prefix, path *gpb.Path) ([]string, bool, error) {
	var elems []*gpb.PathElem
	if prefix != nil {
		elems = append(elems, prefix.Elem...)
	}
	if path != nil {
		elems = append(elems, path.Elem...)
	}
	n := len(elems)
	if n < 2 || elems[n-1].Name != "desired" || elems[n-2].Name != "auto-shutdown" {
		return nil, false, nil
	}
	var ifaces []string
	for _, e := range elems {
		switch e.Name {
		case "interface":
			ifaces = splitInterfaces(e.Key["name"])
		case "target", "module", "dport", "side":
			return nil, true, fmt.Errorf("auto-shutdown is set per interface (its local module); a %s key is not accepted", e.Name)
		}
	}
	return ifaces, true, nil
}

// splitInterfaces parses a possibly comma-separated interface key value into a
// clean list, trimming whitespace and dropping empty fields.
func splitInterfaces(v string) []string {
	if v == "" {
		return nil
	}
	var out []string
	for _, p := range strings.Split(v, ",") {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// jobCancelFromPath extracts the job id an operator asks to cancel from a Set
// path ending in `cancel` under a `job[id]` key (rooted at `jobs`). ok is false
// unless a cancel element is present with a parseable id.
func jobCancelFromPath(prefix, path *gpb.Path) (int64, bool) {
	var elems []*gpb.PathElem
	if prefix != nil {
		elems = append(elems, prefix.Elem...)
	}
	if path != nil {
		elems = append(elems, path.Elem...)
	}
	var id int64
	cancel := false
	for _, e := range elems {
		switch e.Name {
		case "cancel":
			cancel = true
		case "job":
			if v, ok := e.Key["id"]; ok {
				if parsed, err := strconv.ParseInt(v, 10, 64); err == nil {
					id = parsed
				}
			}
		}
	}
	return id, cancel && id != 0
}

// jobsRequested reports whether a Get request targets the job view (a path
// rooted at a `jobs` element) and, when a `job[id]` key is present, the specific
// job id requested (0 selects all jobs).
func jobsRequested(req *gpb.GetRequest) (id int64, want bool) {
	for _, p := range req.GetPath() {
		var elems []*gpb.PathElem
		if pre := req.GetPrefix(); pre != nil {
			elems = append(elems, pre.Elem...)
		}
		elems = append(elems, p.Elem...)
		for _, e := range elems {
			if e.Name == "jobs" {
				want = true
			}
			if e.Name == "job" {
				if v, ok := e.Key["id"]; ok {
					if parsed, err := strconv.ParseInt(v, 10, 64); err == nil {
						id = parsed
					}
				}
			}
		}
	}
	return id, want
}

// jobsNotifications renders the job view: one notification per job, keyed by id,
// carrying its type, kind, scope, state, per-result counts, stdout log and (when
// present) detail.
//
// withInterfaces adds each job's per-interface results under
// interfaces/interface[name=...]. Only single-job reads set it, so the list
// view stays small however much history the registry holds.
func jobsNotifications(jobs []model.Job, withInterfaces bool) []*gpb.Notification {
	ts := time.Now().UnixNano()
	notifs := make([]*gpb.Notification, 0, len(jobs))
	for _, j := range jobs {
		elem := []*gpb.PathElem{
			{Name: "jobs"},
			{Name: "job", Key: map[string]string{"id": strconv.FormatInt(j.ID, 10)}},
		}
		b := &updateBuilder{}
		b.add(leaf("kind"), strVal(string(j.Kind)))
		b.add(leaf("scope"), strVal(j.Scope))
		b.add(leaf("state"), strVal(string(j.State)))
		b.add(leaf("disruptive"), boolVal(j.Disruptive))
		jobOrigin := j.Origin
		if jobOrigin == "" {
			jobOrigin = model.OriginOperator
		}
		b.add(leaf("origin"), strVal(string(jobOrigin)))
		b.add(leaf("total"), intVal(int64(j.Counts.Total)))
		b.add(leaf("active"), intVal(int64(j.Counts.Active)))
		b.add(leaf("succeeded"), intVal(int64(j.Counts.Succeeded)))
		b.add(leaf("failed"), intVal(int64(j.Counts.Failed)))
		b.add(leaf("blocked"), intVal(int64(j.Counts.Blocked)))
		b.add(leaf("canceled"), intVal(int64(j.Counts.Canceled)))
		if j.Detail != "" {
			b.add(leaf("detail"), strVal(j.Detail))
		}
		if j.Stdout != "" {
			b.add(leaf("stdout"), strVal(j.Stdout))
		}
		b.add(leaf("started"), strVal(j.Started.UTC().Format(time.RFC3339Nano)))
		b.add(leaf("updated"), strVal(j.Updated.UTC().Format(time.RFC3339Nano)))
		if withInterfaces {
			names := make([]string, 0, len(j.PerInterface))
			for name := range j.PerInterface {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				ir := j.PerInterface[name]
				b.add(jobIfaceLeaf(name, "planned"), intVal(int64(ir.Planned)))
				b.add(jobIfaceLeaf(name, "succeeded"), intVal(int64(ir.Succeeded)))
				b.add(jobIfaceLeaf(name, "failed"), intVal(int64(ir.Failed)))
				b.add(jobIfaceLeaf(name, "blocked"), intVal(int64(ir.Blocked)))
				b.add(jobIfaceLeaf(name, "canceled"), intVal(int64(ir.Canceled)))
				if ir.LastReason != "" {
					b.add(jobIfaceLeaf(name, "last-reason"), strVal(ir.LastReason))
				}
			}
		}
		notifs = append(notifs, &gpb.Notification{
			Timestamp: ts,
			Prefix:    &gpb.Path{Origin: origin, Elem: elem},
			Update:    b.updates,
		})
	}
	return notifs
}

// schedulesRequested reports whether a Get request targets the schedule view (a
// path rooted at a `schedules` element).
func schedulesRequested(req *gpb.GetRequest) bool {
	for _, p := range req.GetPath() {
		var elems []*gpb.PathElem
		if pre := req.GetPrefix(); pre != nil {
			elems = append(elems, pre.Elem...)
		}
		elems = append(elems, p.Elem...)
		for _, e := range elems {
			if e.Name == "schedules" {
				return true
			}
		}
	}
	return false
}

// scheduleSetFromPath extracts the schedule name an operator enables or disables
// from a Set path ending in `enabled` under a `schedule[name]` key (rooted at
// `schedules`). ok is false unless an enabled element is present with a name.
func scheduleSetFromPath(prefix, path *gpb.Path) (string, bool) {
	var elems []*gpb.PathElem
	if prefix != nil {
		elems = append(elems, prefix.Elem...)
	}
	if path != nil {
		elems = append(elems, path.Elem...)
	}
	var name string
	enabled := false
	for _, e := range elems {
		switch e.Name {
		case "enabled":
			enabled = true
		case "schedule":
			if v, ok := e.Key["name"]; ok {
				name = strings.TrimSpace(v)
			}
		}
	}
	return name, enabled && name != ""
}

// schedulesNotifications renders the schedule view: one notification per
// schedule, keyed by name, carrying its interval and enabled flag.
func schedulesNotifications(schedules []model.ScheduleInfo) []*gpb.Notification {
	ts := time.Now().UnixNano()
	notifs := make([]*gpb.Notification, 0, len(schedules))
	for _, s := range schedules {
		elem := []*gpb.PathElem{
			{Name: "schedules"},
			{Name: "schedule", Key: map[string]string{"name": s.Name}},
		}
		b := &updateBuilder{}
		b.add(leaf("name"), strVal(s.Name))
		b.add(leaf("interval"), strVal(s.Interval.String()))
		b.add(leaf("enabled"), boolVal(s.Enabled))
		notifs = append(notifs, &gpb.Notification{
			Timestamp: ts,
			Prefix:    &gpb.Path{Origin: origin, Elem: elem},
			Update:    b.updates,
		})
	}
	return notifs
}
