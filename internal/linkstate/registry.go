// Package linkstate is the published per-interface view: operation_mode, the
// module inventory the last check found, and what the interface's worker is
// doing right now (idle, or busy with an operation at a position). Exactly one
// task runs on an interface at a time, so the busy state is simply that task:
// the worker sets it when the task starts and clears it when it ends, and the
// task moves the position as it goes. Callers read an immutable, scoped
// snapshot via Snapshot. The registry's mutex only separates the writer (the
// interface's worker) from readers (gNMI, jobs).
package linkstate

import (
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/credosemi/zf-gnmi/internal/model"
)

// Registry stores the current state of every known interface, keyed by name.
type Registry struct {
	mu    sync.Mutex
	links map[string]*model.LinkState
	modes map[string]model.OperationMode // per-interface operation_mode
	// modeDefault is the mode of an interface nobody has set: ModeDefault, or
	// staging when the collector is managed.
	modeDefault model.OperationMode
	// asd holds operator-set desired auto-shutdown values; an interface absent
	// from it gets asdDefault.
	asd        map[string]model.AutoShutdown
	asdDefault model.AutoShutdown
	now        func() time.Time
}

// New returns an empty registry.
func New() *Registry {
	return &Registry{
		links:       make(map[string]*model.LinkState),
		modes:       make(map[string]model.OperationMode),
		modeDefault: model.ModeDefault,
		asd:         make(map[string]model.AutoShutdown),
		asdDefault:  model.ASDDisabled,
		now:         time.Now,
	}
}

// Ensure records iface in the idle phase if it is not already known, so it
// shows up in the link-state view before any operation has run against it.
func (r *Registry) Ensure(iface string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.links[iface]; !ok {
		r.links[iface] = &model.LinkState{Interface: iface, Phase: model.LinkIdle, Dport: -1, Updated: r.now()}
	}
}

// SetBusy marks iface busy running op, with no position yet. The interface's
// worker calls it as a task or periodic routine starts.
func (r *Registry) SetBusy(iface string, op model.OpKind) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ls := r.linkLocked(iface)
	ls.Phase = model.LinkBusy
	ls.Operation = op
	ls.Dport, ls.Target, ls.Side = -1, "", ""
	ls.Updated = r.now()
}

// SetRoutine records the outcome of iface's last periodic routine of kind op
// (telemetry, event-log capture or time sync).
func (r *Registry) SetRoutine(iface string, op model.OpKind, res model.RoutineResult) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ls := r.linkLocked(iface)
	switch op {
	case model.OpTelemetry:
		ls.Telemetry = res
	case model.OpEventCapture:
		ls.EventLog = res
	case model.OpSyncTime:
		ls.TimeSync = res
	case model.OpAutoShutdown:
		ls.AutoShutdownCheck = res
	}
	ls.Updated = r.now()
}

// SetAt records where within iface the running task currently is.
func (r *Registry) SetAt(iface string, dport int, target, side string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ls := r.linkLocked(iface)
	ls.Dport, ls.Target, ls.Side = dport, target, side
	ls.Updated = r.now()
}

// SetIdle returns iface to idle, clearing operation, type and position
// together. The interface's worker calls it as a task ends.
func (r *Registry) SetIdle(iface string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ls := r.linkLocked(iface)
	ls.Phase = model.LinkIdle
	ls.Operation = ""
	ls.Dport, ls.Target, ls.Side = -1, "", ""
	ls.Updated = r.now()
}

// Get returns a copy of iface's current state.
func (r *Registry) Get(iface string) (model.LinkState, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ls, ok := r.links[iface]
	if !ok {
		return model.LinkState{}, false
	}
	out := *ls
	out.Mode = r.modeLocked(iface)
	out.AutoShutdown = r.asdLocked(iface)
	return out, true
}

// Snapshot returns an immutable copy of every interface matching scope, sorted
// by interface name (natural order, so swp2 < swp10).
func (r *Registry) Snapshot(scope model.OpScope) []model.LinkState {
	r.mu.Lock()
	out := make([]model.LinkState, 0, len(r.links))
	for _, ls := range r.links {
		if !scope.MatchesInterface(ls.Interface) {
			continue
		}
		cp := *ls
		cp.Mode = r.modeLocked(ls.Interface)
		cp.AutoShutdown = r.asdLocked(ls.Interface)
		out = append(out, cp)
	}
	r.mu.Unlock()

	sort.Slice(out, func(i, j int) bool { return lessInterface(out[i].Interface, out[j].Interface) })
	return out
}

// SetMode records the operation_mode for an interface. Subsequent snapshots and
// gating checks use the new mode.
func (r *Registry) SetMode(iface string, mode model.OperationMode) {
	r.mu.Lock()
	r.modes[iface] = mode
	r.mu.Unlock()
}

// SetInventory records the physical module characterization the module check
// found for iface, creating the interface entry if the check is the first to
// touch it (so empty and non-Credo cages still appear in the link-state view).
// It never disturbs the interface's operational phase or position.
func (r *Registry) SetInventory(iface string, inv model.ModuleInventory) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ls := r.linkLocked(iface)
	ls.Inventory = inv
	ls.Updated = r.now()
}

// SetOnboarding records iface's managed-mode onboarding status.
func (r *Registry) SetOnboarding(iface string, o model.Onboarding) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ls := r.linkLocked(iface)
	ls.Onboarding = o
	ls.Updated = r.now()
}

// Mode returns the operation_mode for an interface, defaulting to the
// registry's default mode (SetModeDefault) when it has not been set.
func (r *Registry) Mode(iface string) model.OperationMode {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.modeLocked(iface)
}

func (r *Registry) modeLocked(iface string) model.OperationMode {
	if m, ok := r.modes[iface]; ok {
		return m
	}
	return r.modeDefault
}

// SetModeDefault sets the mode of interfaces nobody has set: staging when the
// collector is managed, ModeDefault otherwise.
func (r *Registry) SetModeDefault(m model.OperationMode) {
	r.mu.Lock()
	r.modeDefault = m
	r.mu.Unlock()
}

// SetAutoShutdownDefault sets the desired auto-shutdown value for interfaces
// the operator has not set (config auto-shutdown-default).
func (r *Registry) SetAutoShutdownDefault(v model.AutoShutdown) {
	r.mu.Lock()
	r.asdDefault = v
	r.mu.Unlock()
}

// SetAutoShutdown records an operator-set desired auto-shutdown value.
func (r *Registry) SetAutoShutdown(iface string, v model.AutoShutdown) {
	r.mu.Lock()
	r.asd[iface] = v
	r.mu.Unlock()
}

// AutoShutdown returns iface's desired auto-shutdown value, the default when
// the operator has not set one.
func (r *Registry) AutoShutdown(iface string) model.AutoShutdown {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.asdLocked(iface)
}

func (r *Registry) asdLocked(iface string) model.AutoShutdown {
	if v, ok := r.asd[iface]; ok {
		return v
	}
	return r.asdDefault
}

// SetAutoShutdownActual records what iface's local module last reported
// (ASDUnknown once it may have reset and has not been read again).
func (r *Registry) SetAutoShutdownActual(iface string, v model.AutoShutdown) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ls := r.linkLocked(iface)
	ls.AutoShutdownActual = v
	ls.Updated = r.now()
}

// linkLocked returns iface's state, creating it on first use. The caller must
// hold r.mu.
func (r *Registry) linkLocked(iface string) *model.LinkState {
	ls := r.links[iface]
	if ls == nil {
		ls = &model.LinkState{Interface: iface, Phase: model.LinkIdle, Dport: -1}
		r.links[iface] = ls
	}
	return ls
}

// lessInterface compares interface names with any trailing number ordered
// numerically (swp2 before swp10).
func lessInterface(a, b string) bool {
	ap, an, aok := splitTrailingNum(a)
	bp, bn, bok := splitTrailingNum(b)
	if aok && bok && ap == bp {
		return an < bn
	}
	return a < b
}

func splitTrailingNum(s string) (prefix string, num int, ok bool) {
	i := len(s)
	for i > 0 && s[i-1] >= '0' && s[i-1] <= '9' {
		i--
	}
	if i == len(s) {
		return s, 0, false
	}
	n := 0
	for _, c := range s[i:] {
		n = n*10 + int(c-'0')
	}
	return strings.ToLower(s[:i]), n, true
}
