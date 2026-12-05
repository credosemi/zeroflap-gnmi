package collector

import (
	"sort"
	"sync"

	"github.com/credosemi/zf-gnmi/internal/config"
	"github.com/credosemi/zf-gnmi/internal/model"
)

// routineSwitch is the runtime enable/disable state of each periodic routine,
// what `zfctl schedules` shows and sets. A routine whose configured interval
// is zero is never enabled. Workers read it before each routine.
type routineSwitch struct {
	mu sync.Mutex
	on map[model.OpKind]bool
}

func newRoutineSwitch(cfg *config.Config) routineSwitch {
	return routineSwitch{on: map[model.OpKind]bool{
		model.OpTelemetry:    cfg.PollInterval > 0,
		model.OpEventCapture: cfg.EventLogInterval > 0,
		model.OpSyncTime:     cfg.TimeSyncInterval > 0,
		model.OpAutoShutdown: cfg.AutoShutdownInterval > 0,
	}}
}

func (p *routineSwitch) enabled(op model.OpKind) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.on[op]
}

// set enables or disables the routine named as the operator knows it. It
// reports false for an unknown name.
func (p *routineSwitch) set(name string, on bool) bool {
	for _, op := range routineKinds {
		if routineName(op) == name {
			p.mu.Lock()
			p.on[op] = on
			p.mu.Unlock()
			return true
		}
	}
	return false
}

// list is the operator view: every routine, its configured cadence and whether
// it is enabled, sorted by name.
func (p *routineSwitch) list(c *Collector) []model.ScheduleInfo {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]model.ScheduleInfo, 0, len(routineKinds))
	for _, op := range routineKinds {
		out = append(out, model.ScheduleInfo{Name: routineName(op), Interval: c.routineInterval(op), Enabled: p.on[op]})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// routineCounters accumulates the workers' routine outcomes between summary
// lines.
type routineCounters struct {
	mu     sync.Mutex
	counts map[model.OpKind]routineCount
}

type routineCount struct{ ok, failed int }

func (p *routineCounters) routine(op model.OpKind, t linkTally) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.counts == nil {
		p.counts = map[model.OpKind]routineCount{}
	}
	c := p.counts[op]
	c.ok += t.ok
	c.failed += t.failed
	p.counts[op] = c
}

// swap returns the counts since the last swap and resets them.
func (p *routineCounters) swap() map[model.OpKind]routineCount {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.counts
	p.counts = map[model.OpKind]routineCount{}
	if out == nil {
		out = map[model.OpKind]routineCount{}
	}
	return out
}
