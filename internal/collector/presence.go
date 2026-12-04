package collector

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// sysfsNetRoot is where the kernel lists network interfaces; carrier_changes
// counts link transitions on one.
const sysfsNetRoot = "/sys/class/net"

// presencePoller watches two cheap Cumulus signals per module and asks the
// module's worker to re-read identity as soon as either changes, instead of at
// the next probe interval. Neither signal touches the module:
//
//   - sx_core's present flag (<root>/asic0/module<m>/present), the SDK's own
//     view of the cage (a read costs ~ms, measured);
//   - the interface's carrier_changes counter (swp<N>s0 for a broken-out cage,
//     else swp<N>), which a reseat bumps.
//
// It only triggers re-reads: it never marks a module absent or clears its data,
// and the identity TTL stays the backstop. Neither signal has been checked
// against a cable pull yet. One goroutine serves every module.
type presencePoller struct {
	interval   time.Duration
	modules    []int
	moduleRoot string // sx_core root, e.g. /sys/module/sx_core
	netRoot    string
	iface      func(module int) string
	invalidate func(module int)
	readFile   func(string) ([]byte, error)
	log        *slog.Logger

	last        map[int]presenceSignals
	dev         map[int]string // per module, the interface whose carrier_changes last answered
	warnedEmpty bool
}

// presenceSignals is one module's readings; "" means the file was unreadable.
type presenceSignals struct {
	present string
	carrier string
}

// startPresencePoller runs the poller for the life of ctx on Cumulus with
// sysfs access, unless presence-interval is 0.
func (c *Collector) startPresencePoller(ctx context.Context) {
	if c.cfg.IsEOS() || !strings.EqualFold(c.cfg.Access, "sysfs") || c.cfg.PresenceInterval <= 0 {
		return
	}
	p := &presencePoller{
		interval:   c.cfg.PresenceInterval,
		modules:    c.modules(),
		moduleRoot: sysfsModuleRoot,
		netRoot:    sysfsNetRoot,
		iface:      c.ifaceName,
		invalidate: func(m int) { c.worker(m).invalidate.Store(true) },
		readFile:   os.ReadFile,
		log:        c.log,
	}
	go p.run(ctx)
}

func (p *presencePoller) run(ctx context.Context) {
	t := time.NewTicker(p.interval)
	defer t.Stop()
	for {
		p.poll()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// poll reads every module's signals once and invalidates the modules whose
// readings changed since the last poll. The first poll only records a baseline.
func (p *presencePoller) poll() {
	first := p.last == nil
	if first {
		p.last = map[int]presenceSignals{}
	}
	readable := false
	for _, m := range p.modules {
		s := p.read(m)
		if s.present != "" || s.carrier != "" {
			readable = true
		}
		prev, seen := p.last[m]
		p.last[m] = s
		if seen && s != prev {
			p.log.Debug("presence signal changed; re-reading identity", "interface", p.iface(m), "module", m,
				"present", s.present, "wasPresent", prev.present, "carrierChanges", s.carrier, "wasCarrierChanges", prev.carrier)
			p.invalidate(m)
		}
	}
	if first && !readable && !p.warnedEmpty {
		p.warnedEmpty = true
		p.log.Warn("presence poller: no sx_core present or carrier_changes files found; identity is re-read on probe-interval only",
			"root", p.moduleRoot)
	}
}

func (p *presencePoller) read(m int) presenceSignals {
	return presenceSignals{
		present: p.value(filepath.Join(p.moduleRoot, "asic0", fmt.Sprintf("module%d", m), "present")),
		carrier: p.carrier(m),
	}
}

// carrier reads module m's carrier_changes from the interface that answered
// last time. With none cached, or once it stops answering (the cage was broken
// out or merged back), it probes swp<N>s0 then swp<N> in the same poll and
// caches whichever answers, so a cage that is not broken out costs one read per
// poll rather than a failed s0 read first.
func (p *presencePoller) carrier(m int) string {
	cached, ok := p.dev[m]
	if ok {
		if v := p.value(filepath.Join(p.netRoot, cached, "carrier_changes")); v != "" {
			return v
		}
		delete(p.dev, m)
	}
	name := p.iface(m)
	for _, dev := range []string{name + "s0", name} {
		if ok && dev == cached {
			continue
		}
		if v := p.value(filepath.Join(p.netRoot, dev, "carrier_changes")); v != "" {
			if p.dev == nil {
				p.dev = map[int]string{}
			}
			p.dev[m] = dev
			return v
		}
	}
	return ""
}

func (p *presencePoller) value(path string) string {
	b, err := p.readFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}
