package gnmiserver

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	gpb "github.com/openconfig/gnmi/proto/gnmi"

	"github.com/credosemi/zf-gnmi/internal/model"
)

// kind is one of the notification families served under interfaces.
type kind uint8

const (
	kindTelemetry kind = 1 << iota
	kindEventLog
	kindFirmware
	kindModule = kindEventLog | kindFirmware // per-module kinds: no dport or side
	kindAll    = kindTelemetry | kindModule
)

// kindElem is the path element that names each kind; everything after it in a
// notification (prefix tail plus update path) is what leaf selection matches.
var kindElem = map[kind]string{kindTelemetry: "telemetry", kindEventLog: "event-log", kindFirmware: "firmware"}

// selector is one requested path: the notification kinds it reaches, the
// records it narrows them to, and (for a path that continues below the kind)
// the leaves it selects. Empty fields match anything.
type selector struct {
	kinds  kind
	ifaces []string // interface names (a key may list several, comma-separated)
	target string   // lowercase
	module *int
	dport  *int
	side   string // lowercase
	// leaves is the path below the kind element (e.g. [snr], [entry[uid=3]],
	// [fec-histogram[bin=2]]); nil selects the whole record.
	leaves []*gpb.PathElem
}

// selection is the union of a request's paths.
type selection []selector

// pathRank orders the elements a data path may contain. Each appears at most
// once and in this order; dport and side only lead to telemetry, which is the
// only per-datapath kind.
var pathRank = map[string]int{
	"interfaces": 0, "interface": 1, "target": 2, "module": 3, "dport": 4, "side": 5,
	"telemetry": 6, "event-log": 6, "firmware": 6,
}

const pathShape = "interfaces/interface/target/module/{dport/side/telemetry | event-log | firmware}"

// selectionFor builds the selection for paths under prefix, so a Subscribe
// or Get receives only what its paths name:
//
//	credo:/interfaces                                                    everything
//	credo:/interfaces/interface/target/module/dport/side/telemetry       telemetry samples only
//	credo:/interfaces/interface/target/module/event-log                  event-log entries only
//	credo:/interfaces/interface/target/module/firmware                   firmware readings only
//
// Keys narrow the records: interface[name=swp1] (or a comma-separated list),
// target[target=remote], module[module=1], dport[id=0], side[side=media]; a
// missing key or the wildcard "*" matches any. Elements may be left out but not
// reordered; dport and side lead only to telemetry. A path that stops at dport
// or side selects telemetry. A request with no paths selects everything, which
// is what the e2e suite relies on.
//
// A path that continues below the kind (.../telemetry/snr,
// .../event-log/entry[uid=3]/event, .../firmware/image-a) selects only those
// leaves (leaf-level selection). Any other element is rejected, so a mistyped or
// old-shape path fails instead of silently receiving everything.
func selectionFor(prefix *gpb.Path, paths []*gpb.Path) (selection, error) {
	if len(paths) == 0 {
		paths = []*gpb.Path{nil}
	}
	sel := make(selection, 0, len(paths))
	for _, p := range paths {
		s, err := selectorFor(prefix, p)
		if err != nil {
			return nil, err
		}
		sel = append(sel, s)
	}
	return sel, nil
}

func selectorFor(prefix, path *gpb.Path) (selector, error) {
	var elems []*gpb.PathElem
	if prefix != nil {
		elems = append(elems, prefix.Elem...)
	}
	if path != nil {
		elems = append(elems, path.Elem...)
	}
	sel := selector{kinds: kindAll}
	last := -1
	for i, e := range elems {
		rank, ok := pathRank[e.Name]
		if !ok {
			return selector{}, fmt.Errorf("unsupported path element %q (expected %s)", e.Name, pathShape)
		}
		if rank <= last {
			return selector{}, fmt.Errorf("path element %q out of order (expected %s)", e.Name, pathShape)
		}
		last = rank
		switch e.Name {
		case "interface":
			if v := keyValue(e, "name"); v != "" {
				sel.ifaces = splitInterfaces(v)
			}
		case "target":
			sel.target = strings.ToLower(keyValue(e, "target"))
		case "module":
			n, err := intKey(e, "module")
			if err != nil {
				return selector{}, err
			}
			sel.module = n
		case "dport":
			n, err := intKey(e, "id")
			if err != nil {
				return selector{}, err
			}
			sel.dport = n
			sel.kinds = kindTelemetry
		case "side":
			sel.side = strings.ToLower(keyValue(e, "side"))
			sel.kinds = kindTelemetry
		case "telemetry":
			sel.kinds = kindTelemetry
			sel.leaves = elems[i+1:]
			return sel, nil
		case "event-log", "firmware":
			if sel.kinds == kindTelemetry {
				return selector{}, fmt.Errorf("%s is per module: it takes no dport or side (expected %s)", e.Name, pathShape)
			}
			sel.kinds = kindEventLog
			if e.Name == "firmware" {
				sel.kinds = kindFirmware
			}
			sel.leaves = elems[i+1:]
			return sel, nil
		}
	}
	return sel, nil
}

// keyValue returns a path key, treating the gNMI wildcard "*" as absent.
func keyValue(e *gpb.PathElem, k string) string {
	if v := e.GetKey()[k]; v != "*" {
		return v
	}
	return ""
}

// intKey parses a numeric path key; absent or "*" is nil.
func intKey(e *gpb.PathElem, k string) (*int, error) {
	v := keyValue(e, k)
	if v == "" {
		return nil, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return nil, fmt.Errorf("%s %s %q is not a number", e.Name, k, v)
	}
	return &n, nil
}

// wants reports whether any path reaches kind k, so callers can skip copying
// a whole store family nobody asked for.
func (sel selection) wants(k kind) bool {
	for _, s := range sel {
		if s.kinds&k != 0 {
			return true
		}
	}
	return false
}

// record identifies what one notification is about, for matching against a
// selector. Module-level records (event log, firmware) have no dport or side.
type record struct {
	kind   kind
	iface  string
	target string
	module int
	dport  int
	side   string // "" for module-level records and placeholder rows
}

// matches reports whether the selector's keys select r. A placeholder row (no
// side: a not-collected interface) matches any side key.
func (s selector) matches(r record) bool {
	if s.kinds&r.kind == 0 {
		return false
	}
	if len(s.ifaces) > 0 && !slices.Contains(s.ifaces, r.iface) {
		return false
	}
	if s.target != "" && s.target != strings.ToLower(r.target) {
		return false
	}
	if s.module != nil && *s.module != r.module {
		return false
	}
	if r.kind == kindTelemetry {
		if s.dport != nil && *s.dport != r.dport {
			return false
		}
		if s.side != "" && r.side != "" && s.side != strings.ToLower(r.side) {
			return false
		}
	}
	return true
}

// pick is what a selection chose for one record: whether any path selected
// it, and if so the leaf filters to apply (whole = send every leaf).
type pick struct {
	ok, whole bool
	leaves    [][]*gpb.PathElem
}

// pick matches r against every path in the selection.
func (sel selection) pick(r record) pick {
	var p pick
	for _, s := range sel {
		if !s.matches(r) {
			continue
		}
		p.ok = true
		if len(s.leaves) == 0 {
			p.whole = true
		} else {
			p.leaves = append(p.leaves, s.leaves)
		}
	}
	return p
}

// trim returns n with only the updates the pick's leaf filters select, or nil
// when none is left. A whole pick returns n unchanged. An update's path for
// matching is the notification prefix below the kind element followed by the
// update's own path (for an event-log entry, entry[uid=N]/<leaf>).
func (p pick) trim(n *gpb.Notification, k kind) *gpb.Notification {
	if p.whole {
		return n
	}
	var tail []*gpb.PathElem
	elems := n.GetPrefix().GetElem()
	for i, e := range elems {
		if e.GetName() == kindElem[k] {
			tail = elems[i+1:]
			break
		}
	}
	var kept []*gpb.Update
	for _, u := range n.GetUpdate() {
		full := append(slices.Clone(tail), u.GetPath().GetElem()...)
		for _, want := range p.leaves {
			if leafMatch(want, full) {
				kept = append(kept, u)
				break
			}
		}
	}
	if len(kept) == 0 {
		return nil
	}
	return &gpb.Notification{Timestamp: n.Timestamp, Prefix: n.Prefix, Update: kept}
}

// leafMatch reports whether got lies at or below the requested path want:
// element names equal, and every key want gives (other than "*") equal in got.
func leafMatch(want, got []*gpb.PathElem) bool {
	if len(want) > len(got) {
		return false
	}
	for i, w := range want {
		g := got[i]
		if w.GetName() != g.GetName() {
			return false
		}
		for k, v := range w.GetKey() {
			if v != "*" && g.GetKey()[k] != v {
				return false
			}
		}
	}
	return true
}

// sampleRecord, eventRecord and firmwareRecord describe store records for
// matching.
func sampleRecord(x model.Sample) record {
	return record{kind: kindTelemetry, iface: x.Interface, target: x.Target, module: x.Module, dport: x.Dport, side: x.Side}
}

func eventRecord(e model.EventLogEntry) record {
	return record{kind: kindEventLog, iface: e.Interface, target: e.Target, module: e.Module}
}

func firmwareRecord(f model.FirmwareSample) record {
	return record{kind: kindFirmware, iface: f.Interface, target: f.Target, module: f.Module}
}
