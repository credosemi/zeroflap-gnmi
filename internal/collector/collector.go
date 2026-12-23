package collector

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/credosemi/zf-gnmi/internal/config"
	"github.com/credosemi/zf-gnmi/internal/fwcache"
	"github.com/credosemi/zf-gnmi/internal/jobs"
	"github.com/credosemi/zf-gnmi/internal/linkstate"
	"github.com/credosemi/zf-gnmi/internal/model"
	"github.com/credosemi/zf-gnmi/internal/persist"
	"github.com/credosemi/zf-gnmi/internal/store"
)

// Collector polls ZeroFlap module telemetry on a schedule and updates the store.
type Collector struct {
	cfg   *config.Config
	store *store.Store
	cable cablePolicy // how long a module's characterization is trusted
	log   *slog.Logger

	// workers owns the modules: one moduleWorker per module index, each the
	// sole goroutine touching its module's registers (moduleworker.go). They
	// are started in Run; mu guards the map for a worker created on demand
	// before Run (tests, a request racing startup).
	mu      sync.Mutex
	workers map[int]*moduleWorker
	// transport is the one register transport for the configured platform,
	// built in Run (or injected by tests via useTransport) and closed on
	// shutdown. Read-only once set.
	transport registerTransport
	ops       chan struct{} // daemon-wide bus-transaction slots (-concurrency); see acquireOp

	state *linkstate.Registry // per-interface link state: mode, busy/idle, routine results, inventory

	persistMu      sync.Mutex
	persist        *persist.Store
	persistCursors map[elogKey]elogCursor
	cursorDirty    map[elogKey]struct{}
	// onboarded is the managed-mode onboarding ledger, by module serial
	// (guarded by persistMu; written through to the state store).
	onboarded map[string]persist.Onboarded
	// adoptPresent: the state store predates the ledger (an upgrade), so each
	// worker adopts the module it finds in place instead of onboarding it
	// (onboard.go, D14). Set by restoreState before the workers start.
	adoptPresent bool
	// onboardGiveUp is how long onboarding retries before it gives up
	// (onboardGiveUpAfter), and onboardBackoff its first retry delay
	// (onboardFirstBackoff); tests shorten both.
	onboardGiveUp  time.Duration
	onboardBackoff time.Duration

	jobsReg *jobs.Registry // active + bounded-history job view (operator and automatic jobs)

	// fwCache is the uploaded firmware image cache (nil: firmware update
	// unavailable); fwSlots bounds how many modules update at once
	// (firmware-concurrency), separately from the op slots.
	fwCache *fwcache.Cache
	fwSlots chan struct{}
	// fwJobs counts running firmware jobs, so shutdown can let them send
	// Abort before the transports close.
	fwJobs sync.WaitGroup
	// fwMu guards sonicPorts below, which firmware jobs open and shutdown
	// closes.
	fwMu sync.Mutex
	// sonicPorts is SONiC's CONFIG_DB/STATE_DB access for the post-Run port
	// toggle, opened on first use; tests inject a fake.
	sonicPorts sonicPortDB

	// sysfsFS is the file access sysfs transports use: the real filesystem,
	// except in simsysfs builds and tests, which put a fake module behind it.
	sysfsFS sysfsFS

	// routines is the runtime enable/disable switch per periodic routine (what
	// `zfctl schedules` controls); workers consult it before each routine.
	routines routineSwitch
	// counters is what the workers' routines add up to, for the periodic
	// collector summary log line.
	counters routineCounters

	// ports maps interface names to port_ids (portMap). It is cached once the
	// names are final (always, except on SONiC before settleSonicNames).
	portsMu sync.Mutex
	ports   *portMap

	// SONiC interface names (sonicNames), read from CONFIG_DB. sonicIfaces maps
	// module -> the physical port's first logical interface (e.g. Ethernet0);
	// nil until read. sonicBase is the PORT index of module 0 (0 or 1; 1 until
	// read). Once sonicSettled, neither changes for the daemon's lifetime.
	sonicMu      sync.Mutex
	sonicIfaces  map[int]string
	sonicBase    int
	sonicSettled bool

	// baseCtx is the collector's run context, captured in Run. Module workers
	// and the goroutines that drive operator jobs run under it so their work
	// stops on shutdown even though the caller returned immediately.
	baseCtx context.Context

	// farEndGap is the least time between two firmware re-reads of one far-end
	// module (farEndRereadGap; tests shorten it).
	farEndGap time.Duration
}

// elogKey identifies a module's event log for resume tracking. Event logs are
// per module: no dport or side dimension.
type elogKey struct {
	iface  string
	target string
	module int
}

type elogCursor struct {
	uid          int
	serial       string
	remoteSerial string
}

// New creates a Collector writing samples into s.
func New(cfg *config.Config, s *store.Store) *Collector {
	conc := max(cfg.Concurrency, 1)
	log := slog.Default().With("component", "collector")
	resolveAccess(cfg, log)
	c := &Collector{
		cfg:            cfg,
		store:          s,
		cable:          cablePolicy{identityTTL: identityTTL(cfg), stateTTL: cfg.StateTTL, now: time.Now},
		log:            log,
		workers:        map[int]*moduleWorker{},
		ops:            make(chan struct{}, conc),
		state:          linkstate.New(),
		persistCursors: map[elogKey]elogCursor{},
		cursorDirty:    map[elogKey]struct{}{},
		onboarded:      map[string]persist.Onboarded{},
		onboardGiveUp:  onboardGiveUpAfter,
		onboardBackoff: onboardFirstBackoff,
		jobsReg:        jobs.New(cfg.JobHistory),
		fwSlots:        make(chan struct{}, max(cfg.FirmwareConcurrency, 1)),
		sysfsFS:        defaultSysfsFS,
		routines:       newRoutineSwitch(cfg),
		baseCtx:        context.Background(),
		farEndGap:      farEndRereadGap,
	}
	c.cable.ident = newIdentitySource(cfg, c.sonicNames)
	log.Info("module identity source", "source", c.cable.ident.name())
	if d, ok := model.ParseAutoShutdown(cfg.AutoShutdownDefault); ok {
		c.state.SetAutoShutdownDefault(d)
	}
	if cfg.Managed {
		// Managed mode collects without an operator: interfaces nobody has set
		// start in staging rather than provisioning.
		c.state.SetModeDefault(model.ModeStaging)
	}
	return c
}

// identityTTL is how long the module check trusts a module's identity before
// re-reading it: -probe-interval.
func identityTTL(cfg *config.Config) time.Duration { return cfg.ProbeInterval }

// acquireOp takes one of the daemon-wide bus-transaction slots that make
// -concurrency a cap on how many modules are on the bus at once, across every
// job and backend. It waits until a slot is free or ctx ends. It is the only
// thing a task waits on while it runs (module serialisation is the worker's
// by construction), so a slot holder can always finish and nothing deadlocks.
func (c *Collector) acquireOp(ctx context.Context) (release func(), err error) {
	select {
	case c.ops <- struct{}{}:
		return func() { <-c.ops }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// ifaceName returns the native interface name for a module: swpN on Cumulus and
// EthernetN on EOS, where N = module + 1; on SONiC the physical port's first
// logical interface from CONFIG_DB's PORT table (lane-based EthernetN, e.g.
// Ethernet0, Ethernet8; looked up, never computed from the module index), or
// portN when the table does not cover the module. It is the single source of
// truth for mapping a Credo module index to the switch's native interface
// identity.
func (c *Collector) ifaceName(module int) string {
	switch {
	case c.cfg.IsEOS():
		return fmt.Sprintf("Ethernet%d", module+1)
	case c.cfg.IsSONiC():
		if name, ok := c.sonicNames()[module]; ok {
			return name
		}
		return fmt.Sprintf("port%d", module+1)
	}
	return fmt.Sprintf("swp%d", module+1)
}

// sonicNames returns module -> SONiC interface name from CONFIG_DB's PORT
// table. Run settles the names before any worker starts (settleSonicNames);
// before that (the gNMI server can map port_ids first) each call makes one
// read attempt, so a read that succeeds early is kept. Names never change once
// read, because operation modes, cursors and port_id maps are keyed by them.
// After settleSonicNames gives up the map stays empty: names fall back to
// portN and the SONiC identity source fails every check.
func (c *Collector) sonicNames() map[int]string {
	c.sonicMu.Lock()
	defer c.sonicMu.Unlock()
	if c.sonicIfaces == nil && !c.sonicSettled {
		sock, db := sonicDBConfig(sonicDBConfigPath, "CONFIG_DB")
		if names, err := sonicPortNames(context.Background(), sock, db); err == nil && len(names) > 0 {
			c.setSonicNamesLocked(names)
		}
	}
	return c.sonicIfaces
}

// sonicPortBase is the CONFIG_DB PORT index of module 0, which is also the
// platform's get_sfp index for it (xcvrd passes the PORT index straight to
// get_sfp). 1 until the PORT table has been read.
func (c *Collector) sonicPortBase() int {
	c.sonicMu.Lock()
	defer c.sonicMu.Unlock()
	if c.sonicIfaces == nil {
		return 1
	}
	return c.sonicBase
}

// settleSonicNames reads CONFIG_DB's PORT table, retrying for up to
// sonicPortsWait (at boot zf-gnmi can start before redis or before
// config-setup has loaded CONFIG_DB), and fixes the names for the daemon's
// lifetime. If the table stays unreadable, interfaces are named portN for this
// run. The wait runs without sonicMu held, so sonicNames callers are not
// blocked behind it.
func (c *Collector) settleSonicNames(ctx context.Context) {
	if c.sonicNames() != nil {
		c.sonicMu.Lock()
		c.sonicSettled = true
		c.sonicMu.Unlock()
		return
	}
	sock, db := sonicDBConfig(sonicDBConfigPath, "CONFIG_DB")
	names, err := waitSonicPortNames(ctx, sock, db, sonicPortsWait, time.Second, c.log)
	c.sonicMu.Lock()
	defer c.sonicMu.Unlock()
	c.sonicSettled = true
	if c.sonicIfaces != nil { // an early sonicNames read won meanwhile
		return
	}
	if err != nil {
		if ctx.Err() == nil {
			c.log.Error("sonic: cannot read PORT table from CONFIG_DB; interfaces will be named portN and no module identity can be read until restart",
				"socket", sock, "db", db, "waited", sonicPortsWait, "err", err)
		}
		return
	}
	c.setSonicNamesLocked(names)
}

// setSonicNamesLocked fixes the names from a PORT table read (PORT index ->
// name), numbering modules from the table's first index. c.sonicMu held.
func (c *Collector) setSonicNamesLocked(names map[int]string) {
	base := sonicIndexBase(names)
	c.sonicIfaces = make(map[int]string, len(names))
	for idx, name := range names {
		if m := idx - base; m >= 0 {
			c.sonicIfaces[m] = name
		}
	}
	c.sonicBase = base
	c.log.Info("sonic: interface names from CONFIG_DB", "physicalPorts", len(names), "firstIndex", base)
}

// PortID returns an interface's port_id: its 0-based module index, the cage
// number the platform's own tooling counts (sx_core module<N>, mlxcables
// cable_<N>; EOS slot N+1). It is the platform-neutral key gNMI clients can use
// in place of the native name. ok is false for a name outside the module range.
func (c *Collector) PortID(iface string) (int, bool) {
	m, ok := c.portMap().byName[iface]
	return m, ok
}

// Interface returns the native interface name for a port_id, or ok false when
// the port_id is outside the module range.
func (c *Collector) Interface(portID int) (string, bool) {
	name, ok := c.portMap().byID[portID]
	return name, ok
}

type portMap struct {
	byName map[string]int
	byID   map[int]string
}

// portMap builds the port_id map once from the module range and ifaceName.
func (c *Collector) portMap() *portMap {
	c.portsMu.Lock()
	defer c.portsMu.Unlock()
	if c.ports != nil {
		return c.ports
	}
	pm := &portMap{byName: map[string]int{}, byID: map[int]string{}}
	for _, m := range c.modules() {
		name := c.ifaceName(m)
		pm.byName[name], pm.byID[m] = m, name
	}
	if c.namesFinal() {
		c.ports = pm
	}
	return pm
}

// namesFinal reports whether ifaceName's answers can no longer change: always,
// except on SONiC before the CONFIG_DB names have been read or given up on.
func (c *Collector) namesFinal() bool {
	if !c.cfg.IsSONiC() {
		return true
	}
	c.sonicMu.Lock()
	defer c.sonicMu.Unlock()
	return c.sonicIfaces != nil || c.sonicSettled
}

// Run drives collection until ctx is cancelled: it builds the transport, starts
// one worker per module (each keeps its module characterized and runs its
// routines on their cadences), the Cumulus presence poller and the
// once-a-minute summary. It blocks until ctx is cancelled.
func (c *Collector) Run(ctx context.Context) {
	c.baseCtx = ctx

	if c.transport == nil {
		t, err := c.buildTransport()
		if err != nil {
			c.log.Error("register transport unavailable; collector idle", "err", err)
			<-ctx.Done()
			return
		}
		c.transport = t
	}
	defer c.closeTransport()

	if c.cfg.IsSONiC() {
		// Interface names key the restored state and the workers' samples, so
		// fix them before either.
		c.settleSonicNames(ctx)
		if ctx.Err() != nil {
			return
		}
		// A firmware job interrupted mid-toggle may have left ports admin down.
		c.applyPendingPortRestores(ctx)
	}
	c.restoreState()
	c.startWorkers()
	c.registerInterfaces()
	c.startPresencePoller(ctx)
	go c.summaryLoop(ctx)
	if c.cfg.Managed {
		go c.pruneOnboardedLoop(ctx)
		if c.persist == nil {
			c.log.Warn("no state store: modules are not onboarded, since without the ledger every restart " +
				"would clear their counters again")
		}
	}

	<-ctx.Done()
	c.waitFirmwareJobs(fwStopWait)
}

// summaryLoop logs, once a minute, what the workers did in the window: how
// many modules are characterized and ready, and each routine's link outcomes.
func (c *Collector) summaryLoop(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			ready := 0
			for _, m := range c.modules() {
				if info, ok := c.worker(m).peek(); ok && info.ready() {
					ready++
				}
			}
			snap := c.counters.swap()
			c.log.Info("collector",
				"readyModules", ready,
				"telemetryOK", snap[model.OpTelemetry].ok, "telemetryFailed", snap[model.OpTelemetry].failed,
				"eventLogOK", snap[model.OpEventCapture].ok, "eventLogFailed", snap[model.OpEventCapture].failed,
				"timeSyncOK", snap[model.OpSyncTime].ok, "timeSyncFailed", snap[model.OpSyncTime].failed,
				"autoShutdownOK", snap[model.OpAutoShutdown].ok, "autoShutdownFailed", snap[model.OpAutoShutdown].failed,
			)
		}
	}
}

// modules is the configured module range, or nil if it does not parse.
func (c *Collector) modules() []int {
	m, _ := parseModuleRange(c.cfg.ModuleRange)
	return m
}

// useTransport installs the register transport before Run, in place of the
// platform's. Tests use it to run jobs against a fake or simulated module.
func (c *Collector) useTransport(t registerTransport) { c.transport = t }

// registerInterfaces makes every interface in the module range visible in the
// link-state view (in ModeDefault) without touching the bus, so an operator can
// list and promote interfaces before any worker has looked at its module.
func (c *Collector) registerInterfaces() {
	modules, err := parseModuleRange(c.cfg.ModuleRange)
	if err != nil {
		c.log.Error("register modules: bad module range", "err", err)
		return
	}
	for _, m := range modules {
		c.state.Ensure(c.ifaceName(m))
	}
}

// finishJob normalizes a fanned-out job's results and finishes it. Any planned
// links left unaccounted — Total minus the terminal tallies, and each
// interface's Planned minus its tallies — are recorded as canceled, which is
// what keeps the remaining count correct when the context is canceled mid-job.
// The terminal state is canceled when the context was canceled (or any task
// was), otherwise completed. detail is the job's human-readable summary.
func (c *Collector) finishJob(ctx context.Context, job int64, detail string) {
	canceled := c.jobsReg.CancelRemaining(job)
	state := model.OpCompleted
	if ctx.Err() != nil || canceled > 0 {
		state = model.OpCanceled
	}
	c.jobsReg.Finish(job, state, detail)
}

// plan adds n links to a job's progress denominator: the interface's Planned and
// the job's Total. Jobs plan each module's links once its check (or the cache)
// knows them, so both grow as the job reaches each module.
func (c *Collector) plan(job int64, iface string, n int) {
	c.jobsReg.Plan(job, iface, n)
	c.jobsReg.Update(job, func(j *model.Job) { j.Counts.Total += n })
}

// inventoryOf maps a module check's result to the interface's inventory. A read
// error means the module could not be characterized; it is recorded absent rather
// than asserting a stale identity.
func inventoryOf(info cableInfo, readErr bool) model.ModuleInventory {
	inv := model.ModuleInventory{
		Probed:           true,
		Present:          info.present,
		IsCredo:          info.isCredo,
		FormFactor:       info.formFactor,
		Vendor:           info.vendor,
		PartNumber:       info.partNumber,
		Serial:           info.serial,
		MediaIface:       info.mediaIface,
		CableType:        info.cableType,
		State:            info.state,
		RemoteCount:      info.remoteCount,
		DportsPerModule:  info.dportsPerModule,
		TelemetryVersion: info.tlmVersion,
		EventLogRevision: info.elogRev,
		VersionsKnown:    info.versionsKnown,
	}
	if readErr {
		inv.Present = false
		inv.State = model.ModuleAbsent
	}
	if inv.State == "" {
		inv.State = model.ModuleAbsent
	}
	return inv
}

// unavailableReason explains, for a job's log, why a checked module cannot be
// worked: its check failed, or it is absent, non-Credo or not ready.
func unavailableReason(info cableInfo, err error) string {
	if err != nil {
		return "module check failed: " + err.Error()
	}
	return "module " + invalidReason(info)
}

// probeLabel renders one module's probe outcome as a short human-readable line
// for the job's stdout log, e.g. "swp1: Credo qsfp-dd CAC... SN ... ready",
// "swp2: present, non-Credo Acme qsfp-dd" or "swp3: absent".
func probeLabel(iface string, inv model.ModuleInventory, readErr bool) string {
	switch {
	case readErr:
		return iface + ": read error"
	case !inv.Present:
		return iface + ": absent"
	case !inv.IsCredo:
		s := iface + ": present, non-Credo"
		if inv.Vendor != "" {
			s += " " + inv.Vendor
		}
		if inv.FormFactor != "" {
			s += " " + inv.FormFactor
		}
		return s
	default:
		parts := []string{iface + ": Credo"}
		if inv.FormFactor != "" {
			parts = append(parts, inv.FormFactor)
		}
		if inv.PartNumber != "" {
			parts = append(parts, inv.PartNumber)
		}
		if inv.Serial != "" {
			parts = append(parts, "SN "+inv.Serial)
		}
		parts = append(parts, string(inv.State))
		if inv.RemoteCount > 1 {
			parts = append(parts, fmt.Sprintf("fanout=%d", inv.RemoteCount))
		}
		return strings.Join(parts, " ")
	}
}

// firmwareTargetLabel names a firmware capture target for the job log; the empty
// target (the local-only default) reads as "local".
func firmwareTargetLabel(target string) string {
	if target == "" {
		return "local"
	}
	return target
}

// captureFirmware reads the firmware image revisions of every module at one
// target end of a cable (the local module, or each far-end module) and writes
// them to the store. Firmware is per module, so each module is read once, at
// its representative dport. The empty target (the local-only default) is the
// local module. A read error is returned if any planned read fails, so the
// target is retried the next time the cache refreshes the module; successful
// reads are still stored.
func (c *Collector) captureFirmware(ctx context.Context, w *moduleWorker, target string, info cableInfo) error {
	if target == "" {
		target = "Local"
	}
	return c.captureFirmwareLinks(ctx, w, target, info, c.moduleLinksAt(info, target))
}

// captureFirmwareLinks is captureFirmware for the listed modules of target's
// end only (settleFarEnds re-reads just the far ends that came back). Each far
// end's outcome is recorded on the worker (farFirmwareRead).
func (c *Collector) captureFirmwareLinks(ctx context.Context, w *moduleWorker, target string, info cableInfo, links []moduleLink) error {
	module, iface := w.module, w.iface
	mode := w.currentMode()
	var (
		samples  []model.FirmwareSample
		firstErr error
	)
	for _, l := range links {
		var fw *model.FirmwareInfo
		err := w.tx(ctx, func() error {
			var e error
			fw, e = newModuleSession(w.transport(), module, info).firmwareInfo(ctx, l.remote, l.dport, c.cfg.Attempts)
			return e
		})
		if l.remote && ctx.Err() == nil {
			w.farFirmwareRead(l.module, err == nil, time.Now())
		}
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			c.log.Debug("firmware read failed",
				"interface", iface, "module", module, "target", target, "far_module", l.module, "dport", l.dport, "err", err)
			continue
		}
		samples = append(samples, model.FirmwareSample{
			Interface:  iface,
			Target:     target,
			Module:     l.module,
			Mode:       mode,
			UpdatedAt:  time.Now().UTC(),
			PartNumber: info.partNumber,
			Serial:     info.serial,
			Firmware:   *fw,
		})
	}
	c.store.UpsertFirmware(samples)
	if firstErr != nil {
		return firstErr
	}
	if len(samples) == 0 {
		return &cdbError{"no firmware captured"}
	}
	return nil
}

// SetModes records the operation_mode for every listed interface as one user
// job and returns its id and the number of interfaces. Each interface's mode is
// set by a user task on that interface's worker, so it takes effect after any
// task already running there and before any task queued behind it: background
// work in flight finishes under the old mode, a user job submitted earlier on
// that interface still runs under it, and anything submitted later sees the
// new one. Interfaces not in the module range are set directly. The job's
// per-interface results say where the mode applied; a task dropped before it
// ran (collector stopping) is recorded as canceled with the reason.
func (c *Collector) SetModes(ifaces []string, mode model.OperationMode) (int64, int) {
	scope := strings.Join(ifaces, ",")
	id := c.jobsReg.Start(model.OpSetMode, scope, model.OpQueued)
	c.jobsReg.Update(id, func(j *model.Job) { j.Counts.Total = len(ifaces) })
	var modules []int
	applied := make(map[string]model.OperationMode, len(ifaces))
	for _, iface := range ifaces {
		w := c.workerFor(iface)
		if w == nil {
			// Not a module we own: record the mode for the view only.
			c.state.SetMode(iface, mode)
			c.log.Info("operation-mode set", "interface", iface, "mode", mode)
			applied[iface] = mode
			c.jobsReg.Plan(id, iface, 1)
			c.jobsReg.Record(id, jobs.Result{Iface: iface, Outcome: model.OutcomeSucceeded})
			continue
		}
		modules = append(modules, w.module)
	}
	go func() {
		ctx := c.baseCtx
		res := fanOut(ctx, c, fanOutSpec{job: id, op: model.OpSetMode, bookkeeping: true}, modules,
			func(_ context.Context, w *moduleWorker, _ cableInfo) struct{} {
				w.setMode(mode)
				c.log.Info("operation-mode set", "interface", w.iface, "mode", mode)
				return struct{}{}
			})
		for _, r := range res {
			c.jobsReg.Plan(id, r.iface, 1)
			if r.dropped {
				c.jobsReg.Record(id, jobs.Result{Iface: r.iface, Outcome: model.OutcomeCanceled, Reason: r.reason})
				continue
			}
			c.jobsReg.Record(id, jobs.Result{Iface: r.iface, Outcome: model.OutcomeSucceeded})
			applied[r.iface] = mode
		}
		detail := "mode=" + string(mode)
		if note := c.persistModes(applied); note != "" {
			detail += "; " + note
		}
		c.finishJob(ctx, id, detail)
	}()
	return id, len(ifaces)
}

// SetAutoShutdown records the desired auto-shutdown setting for each named
// interface as a job, and persists it. Like SetModes it is bookkeeping: it
// runs on each interface's worker, in order with the interface's other tasks,
// whatever the mode. The module itself is written by the auto-shutdown
// routine, which the job asks to run at once, even with its schedule disabled;
// it touches the module only in a
// collecting mode, so an interface in provisioning or down just keeps the
// value until it is promoted. Interfaces outside the module range are
// recorded for the view only.
func (c *Collector) SetAutoShutdown(ifaces []string, v model.AutoShutdown) (int64, int) {
	scope := strings.Join(ifaces, ",")
	id := c.jobsReg.Start(model.OpSetAutoShutdown, scope, model.OpQueued)
	c.jobsReg.Update(id, func(j *model.Job) { j.Counts.Total = len(ifaces) })
	var modules []int
	applied := make(map[string]model.AutoShutdown, len(ifaces))
	for _, iface := range ifaces {
		w := c.workerFor(iface)
		if w == nil {
			c.state.SetAutoShutdown(iface, v)
			c.log.Info("auto-shutdown set", "interface", iface, "desired", v)
			applied[iface] = v
			c.jobsReg.Plan(id, iface, 1)
			c.jobsReg.Record(id, jobs.Result{Iface: iface, Outcome: model.OutcomeSucceeded})
			continue
		}
		modules = append(modules, w.module)
	}
	go func() {
		ctx := c.baseCtx
		res := fanOut(ctx, c, fanOutSpec{job: id, op: model.OpSetAutoShutdown, bookkeeping: true}, modules,
			func(_ context.Context, w *moduleWorker, _ cableInfo) struct{} {
				c.state.SetAutoShutdown(w.iface, v)
				w.asdRunNow()
				c.log.Info("auto-shutdown set", "interface", w.iface, "desired", v)
				return struct{}{}
			})
		for _, r := range res {
			c.jobsReg.Plan(id, r.iface, 1)
			if r.dropped {
				c.jobsReg.Record(id, jobs.Result{Iface: r.iface, Outcome: model.OutcomeCanceled, Reason: r.reason})
				continue
			}
			c.jobsReg.Record(id, jobs.Result{Iface: r.iface, Outcome: model.OutcomeSucceeded})
			applied[r.iface] = v
		}
		detail := "auto-shutdown=" + string(v)
		if note := c.persistAutoShutdown(applied); note != "" {
			detail += "; " + note
		}
		c.finishJob(ctx, id, detail)
	}()
	return id, len(ifaces)
}

// CancelJob asks a running job to stop at its next per-link boundary. It returns
// false if the job is unknown or already finished.
func (c *Collector) CancelJob(id int64) bool {
	return c.jobsReg.RequestCancel(id)
}

// Schedules returns the runtime control state of every periodic routine.
func (c *Collector) Schedules() []model.ScheduleInfo {
	return c.routines.list(c)
}

// SetSchedule enables or disables a named periodic routine at runtime. It returns
// false for an unknown name.
func (c *Collector) SetSchedule(name string, enabled bool) bool {
	return c.routines.set(name, enabled)
}

// routineEnabled reports whether a periodic routine is enabled: configured with a
// positive interval and not disabled at runtime.
func (c *Collector) routineEnabled(op model.OpKind) bool {
	return c.routineInterval(op) > 0 && c.routines.enabled(op)
}

// Jobs returns a snapshot of active and recently-finished jobs.
func (c *Collector) Jobs() []model.Job {
	return c.jobsReg.Snapshot()
}

// telemetryLinksFor is the planned telemetry-link count for one module: every
// side × dport × target. Used for both the progress denominator and the skip
// tally so a mode-blocked interface subtracts exactly what it would have added.
func (c *Collector) telemetryLinksFor(dports []int) int {
	return len(c.cfg.Sides) * len(dports) * len(c.cfg.Targets)
}

// timeSyncLinksFor is the planned link count for one module's background time
// sync: a telemetry 1.0 module takes a single SET_MODULE_TIME for the local and
// all remote ends, a 0.9 module one sync per module link (moduleLinksFor).
func (c *Collector) timeSyncLinksFor(info cableInfo) int {
	if info.dialect() == dialectV2 {
		return 1
	}
	return c.moduleLinksFor(info)
}

// pollsRemote reports whether the Remote target is configured, i.e. whether
// remote ends are in scope for background collection.
func (c *Collector) pollsRemote() bool {
	for _, t := range c.cfg.Targets {
		if strings.EqualFold(t, "remote") {
			return true
		}
	}
	return false
}

// moduleLinksFor is the planned module-link count for one cable (event-log
// capture or 0.9 time sync): one per module at each configured target. Shared by
// the progress denominator and the skip tally to keep Total reconciled with the
// loop.
func (c *Collector) moduleLinksFor(info cableInfo) int {
	return len(c.moduleLinksMatching(info, model.EventScope{}))
}

// moduleOf returns the module at target's end of the cable that dport belongs
// to. The local end is one module (0). At the remote end, a 1:N breakout cable
// reaches N far-end modules of dportsPerModule datapaths each; dport ids are
// cable-wide, so far-end module m holds dports m*dpm .. m*dpm+dpm-1. An unknown
// fan-out (dportsPerModule < 1) treats every dport as its own module.
func moduleOf(info cableInfo, target string, dport int) int {
	if !strings.EqualFold(target, "remote") {
		return 0
	}
	if info.dportsPerModule < 1 {
		return dport
	}
	return dport / info.dportsPerModule
}

// isModuleRep reports whether dport is the representative (first) datapath of
// its module at target's end: the dport module-level CDB commands (event log,
// time sync, firmware, remote CMIS) address that module through. Local: dport 0.
// Remote: the first dport of each far-end module's group.
func isModuleRep(info cableInfo, target string, dport int) bool {
	if !strings.EqualFold(target, "remote") {
		return dport == 0
	}
	if info.dportsPerModule < 1 {
		return true
	}
	return dport%info.dportsPerModule == 0
}

// resolveAccess turns Access=="auto" into a concrete register path by probing
// for the sx_core sysfs tree at startup. On Cumulus the alternative is mlxreg;
// on SONiC it is the sonic transport (Mellanox/NVIDIA SONiC exposes modules
// through the same sx_core tree, every other vendor through sonic_platform).
// It is a no-op on EOS and when an explicit path is already configured.
func resolveAccess(cfg *config.Config, log *slog.Logger) {
	if cfg.IsEOS() || !strings.EqualFold(cfg.Access, "auto") {
		return
	}
	if sysfsAvailable() {
		cfg.Access = "sysfs"
		log.Info("register access auto-detected", "access", "sysfs", "root", sysfsModuleRoot)
		return
	}
	if cfg.IsSONiC() {
		cfg.Access = "sonic"
		log.Info("register access auto-detected", "access", "sonic", "reason", "sx_core sysfs tree not found")
		return
	}
	cfg.Access = "mlxreg"
	log.Info("register access auto-detected", "access", "mlxreg", "reason", "sx_core sysfs tree not found")
}

// closeTransport releases the transport (the cmisReg or sonic worker script
// and any in-flight workers) and the identity source's own resources (the
// SONiC STATE_DB connection) on shutdown.
func (c *Collector) closeTransport() {
	if cl, ok := c.transport.(interface{ Close() }); ok {
		cl.Close()
	}
	c.fwMu.Lock()
	ports := c.sonicPorts
	c.fwMu.Unlock()
	if cl, ok := ports.(interface{ Close() }); ok {
		cl.Close()
	}
	if cl, ok := c.cable.ident.(interface{ Close() }); ok {
		cl.Close()
	}
}

// buildTransport constructs the register transport for the platform: the
// CmisSmbus (cmisReg) worker transport on EOS; sx_core sysfs where that tree
// exists (Cumulus, Mellanox/NVIDIA SONiC); the sonic transport (direct optoe
// I/O with a sonic_platform worker fallback) elsewhere on SONiC; mlxreg (MCIA)
// elsewhere on Cumulus.
//
// EOS has no native transport for now. EOS 4.37.x is expected to support CDB
// commands natively; a native EOS transport will be built on that once it is
// released.
func (c *Collector) buildTransport() (registerTransport, error) {
	if c.cfg.IsEOS() {
		t, err := newCmisRegTransport(c.cfg.CmisRegPython, c.cfg.EosLinecard, c.cfg.OpTimeout)
		if err != nil {
			return nil, err
		}
		c.log.Info("started EOS cmisReg transport (one CmisSmbus worker process per op)", "python", c.cfg.CmisRegPython)
		return t, nil
	}
	if strings.EqualFold(c.cfg.Access, "sysfs") {
		return newSysfsTransport(0, sysfsModuleRoot, c.sysfsFS), nil
	}
	if c.cfg.IsSONiC() || strings.EqualFold(c.cfg.Access, "sonic") {
		t, err := newSonicTransport(c.cfg.SonicPython, c.sysfsFS, c.sonicPortBase, c.log)
		if err != nil {
			return nil, err
		}
		c.log.Info("started SONiC transport (direct optoe I/O; sonic_platform worker fallback)", "python", c.cfg.SonicPython)
		return t, nil
	}
	mstDev := c.cfg.MstDev
	if mstDev == "" {
		dev, err := findMstDev()
		if err != nil {
			return nil, err
		}
		mstDev = dev
		c.log.Debug("detected mst device", "dev", dev)
	}
	return &mlxregTransport{
		bin:     c.cfg.MlxregBin,
		mstDev:  mstDev,
		i2cAddr: mciaI2CAddr,
		// 128 = one CMIS page; MCIA reads cost the same for 16..128 bytes, so a
		// full RLP is read in a single mlxreg call instead of four 32-byte ones.
		chunk:     128,
		slotIndex: 0,
		opTimeout: c.cfg.OpTimeout,
	}, nil
}

// invalidReason explains why a candidate module is not a pollable Credo link:
// "absent" (nothing in the cage), "non-credo", or the module power state (low-power,
// powering-up, fault, unknown) for a present Credo module that is not Ready.
func invalidReason(info cableInfo) string {
	switch {
	case !info.present:
		return string(model.ModuleAbsent)
	case !info.isCredo:
		return "non-credo"
	case info.state == model.ModuleReady && info.dialect() == dialectUnsupported:
		return fmt.Sprintf("unsupported-telemetry-version %d", info.tlmVersion)
	case info.state == "":
		return string(model.ModuleUnknown)
	default:
		return string(info.state)
	}
}

// Clear issues the Credo reset-telemetry-counter CDB command (0x8001) for every
// link matching scope, returning the number of links successfully cleared. If no
// link is cleared and at least one attempt errored, the first error is returned.
// It is an operator job: one task per matched module, each running on its
// module's worker behind whatever is in flight there and ahead of any routine
// due. Modules clear in parallel; jobs on disjoint interfaces do not wait for
// each other.
func (c *Collector) Clear(ctx context.Context, scope model.ClearScope) (int, error) {
	id := c.jobsReg.Start(model.OpClearCounters, clearScopeSummary(scope), model.OpQueued)
	cleared, blocked, err := c.clearRun(ctx, id, scope)
	state, detail := model.OpCompleted, fmt.Sprintf("%d links", cleared)
	switch {
	case err != nil:
		state, detail = model.OpFailed, err.Error()
	case cleared == 0 && blocked > 0:
		state, detail = model.OpBlocked, "all matched interfaces block user jobs"
	}
	c.jobsReg.Finish(id, state, detail)
	return cleared, err
}

// clearLink is one clear-counters target on a module: (side, dport, target).
type clearLink struct {
	side          string
	dport         int
	target        string
	remote, media bool
}

// resetCounterLink resets one link's telemetry counters (CDB reset counter) as
// one bus transaction. It runs on the worker.
func (w *moduleWorker) resetCounterLink(ctx context.Context, info cableInfo, l clearLink) error {
	return w.tx(ctx, func() error {
		return newModuleSession(w.transport(), w.module, info).resetCounter(ctx, l.remote, l.media, l.dport, w.c.cfg.Attempts)
	})
}

// clearLinksMatching lists a ready module's links matching scope. A module key
// selects the dports belonging to that module at each target's end.
func (c *Collector) clearLinksMatching(info cableInfo, scope model.ClearScope) []clearLink {
	var ls []clearLink
	for _, side := range c.cfg.Sides {
		if scope.Side != "" && !strings.EqualFold(scope.Side, side) {
			continue
		}
		for _, dport := range c.modulePorts(info) {
			if scope.Dport != nil && *scope.Dport != dport {
				continue
			}
			for _, target := range c.cfg.Targets {
				if scope.Target != "" && !strings.EqualFold(scope.Target, target) {
					continue
				}
				if scope.Module != nil && *scope.Module != moduleOf(info, target, dport) {
					continue
				}
				ls = append(ls, clearLink{side: side, dport: dport, target: target,
					remote: strings.EqualFold(target, "remote"), media: strings.EqualFold(side, "media")})
			}
		}
	}
	return ls
}

// matchingModules lists the modules in range whose interface matches. Mode is
// not consulted here: the module's worker enforces operation_mode when it
// dequeues the job's task (moduleWorker.exec), and a task dropped for mode
// comes back as a blocked outcome.
func (c *Collector) matchingModules(matches func(iface string) bool) []int {
	all, err := parseModuleRange(c.cfg.ModuleRange)
	if err != nil {
		return nil
	}
	var modules []int
	for _, m := range all {
		if matches(c.ifaceName(m)) {
			modules = append(modules, m)
		}
	}
	return modules
}

// recordBlocked plans and records n of a dropped user task's links as blocked
// for reason. Callers pass the module's link count as last known when it was
// ready, else one link so the block shows up at all. It returns n.
func (c *Collector) recordBlocked(id int64, n int, iface, reason string) int {
	if id == 0 {
		return 0
	}
	c.plan(id, iface, n)
	c.jobsReg.Record(id, jobs.Result{Iface: iface, Outcome: model.OutcomeBlocked, N: n, Reason: reason,
		Stdout: iface + ": blocked: " + reason})
	return n
}

// recordUnavailable records a named interface's module as one failed link when
// its worker dropped the task because the module is absent, non-Credo, not
// ready or unreadable (reason); an unscoped job passes over such modules
// silently (named false). It returns the error the job reports.
func (c *Collector) recordUnavailable(id int64, named bool, iface, reason string) error {
	if !named {
		return nil
	}
	if id != 0 {
		c.plan(id, iface, 1)
		c.jobsReg.Record(id, jobs.Result{Iface: iface, Outcome: model.OutcomeFailed, Reason: reason,
			Stdout: iface + ": failed: " + reason})
	}
	return fmt.Errorf("%s: %s", iface, reason)
}

// linkTally is a task's per-link outcome count plus the first error it saw.
// fail also tells the worker, which expires the module's identity on a
// transport-level failure (moduleWorker.taskFailed).
type linkTally struct {
	w          *moduleWorker
	ok, failed int
	err        error
}

func (t *linkTally) fail(err error) {
	t.failed++
	if t.err == nil {
		t.err = err
	}
	if t.w != nil {
		t.w.taskFailed(err)
	}
}

func (c *Collector) clearRun(ctx context.Context, id int64, scope model.ClearScope) (int, int, error) {
	named := scope.Interface != "" || len(scope.Interfaces) > 0
	linksFor := func(info cableInfo) int { return len(c.clearLinksMatching(info, scope)) }
	modules := c.matchingModules(scope.MatchesInterface)

	res := fanOut(ctx, c, fanOutSpec{job: id, op: model.OpClearCounters, links: linksFor}, modules,
		func(ctx context.Context, w *moduleWorker, info cableInfo) linkTally {
			m, iface := w.module, w.iface
			tally := linkTally{w: w}
			for _, l := range c.clearLinksMatching(info, scope) {
				w.at(l.dport, l.target, l.side)
				label := clearLabel(iface, l.side, l.dport, l.target)
				if err := w.resetCounterLink(ctx, info, l); err != nil {
					tally.fail(err)
					c.jobsReg.Record(id, jobs.Result{Iface: iface, Outcome: model.OutcomeFailed,
						Reason: label + ": " + err.Error(), Stdout: label + ": failed: " + err.Error()})
					c.log.Debug("clear counters failed",
						"interface", iface, "module", m, "side", l.side, "dport", l.dport, "target", l.target, "err", err)
					continue
				}
				tally.ok++
				c.jobsReg.Record(id, jobs.Result{Iface: iface, Outcome: model.OutcomeSucceeded, Stdout: label + ": cleared"})
			}
			return tally
		})

	cleared, blocked := 0, 0
	var firstErr error
	for _, r := range res {
		switch {
		case r.dropped && r.unavailable:
			if err := c.recordUnavailable(id, named, r.iface, r.reason); err != nil && firstErr == nil {
				firstErr = err
			}
		case r.dropped:
			blocked += c.recordBlocked(id, max(r.dropCount(linksFor, 1), 1), r.iface, r.reason)
		default:
			cleared += r.result.ok
			if firstErr == nil {
				firstErr = r.result.err
			}
		}
	}
	c.log.Info("clear counters complete",
		"links", cleared, "interface", scope.Interface, "side", scope.Side, "target", scope.Target)
	if cleared == 0 && firstErr != nil {
		return 0, blocked, firstErr
	}
	return cleared, blocked, nil
}

// moduleLink is one module at one target end of a cable, addressed on the wire
// through dport: its representative dport for module-level commands (event log,
// time sync, firmware), or the exact dport for per-datapath ones (rating mask).
type moduleLink struct {
	target string
	module int
	dport  int
	remote bool
}

// moduleLinksAt lists the modules at target's end of a ready cable, each at its
// representative dport: the local module (0, at dport 0), or one per far-end
// module. A representative dport outside modulePorts (a dport override) leaves
// its module out.
func (c *Collector) moduleLinksAt(info cableInfo, target string) []moduleLink {
	remote := strings.EqualFold(target, "remote")
	var links []moduleLink
	for _, dport := range c.modulePorts(info) {
		if !isModuleRep(info, target, dport) {
			continue
		}
		links = append(links, moduleLink{target: target, module: moduleOf(info, target, dport), dport: dport, remote: remote})
	}
	return links
}

// moduleLinksMatching lists a ready cable's module links matching scope: one per
// module at each configured target (local: module 0; remote: each far-end
// module), narrowed by the scope's target and module.
func (c *Collector) moduleLinksMatching(info cableInfo, scope model.EventScope) []moduleLink {
	var links []moduleLink
	for _, target := range c.cfg.Targets {
		if scope.Target != "" && !strings.EqualFold(scope.Target, target) {
			continue
		}
		for _, l := range c.moduleLinksAt(info, target) {
			if scope.Module != nil && *scope.Module != l.module {
				continue
			}
			links = append(links, l)
		}
	}
	return links
}

// dportLinksMatching lists a ready cable's per-datapath links matching scope,
// without the side dimension: every dport at each configured target, narrowed by
// target, module and dport. Used by the rating-score mask, which is addressed per
// (target, dport).
func (c *Collector) dportLinksMatching(info cableInfo, scope model.ClearScope) []moduleLink {
	var links []moduleLink
	for _, dport := range c.modulePorts(info) {
		if scope.Dport != nil && *scope.Dport != dport {
			continue
		}
		for _, target := range c.cfg.Targets {
			if scope.Target != "" && !strings.EqualFold(scope.Target, target) {
				continue
			}
			m := moduleOf(info, target, dport)
			if scope.Module != nil && *scope.Module != m {
				continue
			}
			links = append(links, moduleLink{target: target, module: m, dport: dport, remote: strings.EqualFold(target, "remote")})
		}
	}
	return links
}

// forEachEventModule runs fn once per module in range matching scope, as a
// user task on that module's worker: the module is checked first, then fn gets
// a session and the module's matching event-log links and returns its per-link
// tally. Modules run in parallel. An interface the operator named that is
// absent, non-Credo, not ready or unreadable is recorded as failed on job id;
// an unscoped run passes over such modules silently. It returns the total handled and the first error seen. id is the
// user job it runs for (0 when unregistered).
func (c *Collector) forEachEventModule(ctx context.Context, id int64, op model.OpKind, scope model.EventScope,
	fn func(w *moduleWorker, sess *cdbSession, links []moduleLink) linkTally) (int, error) {
	named := scope.Interface != "" || len(scope.Interfaces) > 0
	return c.forEachModule(ctx, id, op, named, scope.MatchesInterface,
		func(info cableInfo) []moduleLink { return c.moduleLinksMatching(info, scope) }, fn)
}

// forEachModule is forEachEventModule with the interface match and the link
// planner given directly, so per-datapath actions (the rating-score mask) share
// the same fan-out and failure accounting.
func (c *Collector) forEachModule(ctx context.Context, id int64, op model.OpKind, named bool, matches func(string) bool,
	linksOf func(cableInfo) []moduleLink, fn func(w *moduleWorker, sess *cdbSession, links []moduleLink) linkTally) (int, error) {
	modules := c.matchingModules(matches)

	// A down interface's task is dropped by its worker and its links skipped
	// silently: these entry points report links handled, not a job view.
	res := fanOut(ctx, c, fanOutSpec{job: id, op: op}, modules,
		func(ctx context.Context, w *moduleWorker, info cableInfo) linkTally {
			return fn(w, newModuleSession(w.transport(), w.module, info), linksOf(info))
		})

	done := 0
	var firstErr error
	for _, r := range res {
		if r.dropped {
			if r.unavailable {
				if err := c.recordUnavailable(id, named, r.iface, r.reason); err != nil && firstErr == nil {
					firstErr = err
				}
			}
			continue
		}
		done += r.result.ok
		if firstErr == nil {
			firstErr = r.result.err
		}
	}
	if done == 0 && firstErr != nil {
		return 0, firstErr
	}
	return done, nil
}

// ClearEventLogs issues the Credo event-log wipe CDB command (0x8010 option 1)
// for every module matching scope and resets that module's resume cursor so the
// next capture re-reads from the oldest surviving entry. It returns the number
// of module logs wiped.
func (c *Collector) ClearEventLogs(ctx context.Context, scope model.EventScope) (int, error) {
	n, err := c.forEachEventModule(ctx, 0, model.OpClearEventLogs, scope, func(w *moduleWorker, sess *cdbSession, links []moduleLink) linkTally {
		tally := linkTally{w: w}
		for _, l := range links {
			e := w.tx(ctx, func() error { return sess.clearEventLog(ctx, l.remote, l.dport, c.cfg.Attempts) })
			if e != nil {
				c.log.Debug("event-log clear failed", "interface", w.iface, "target", l.target, "far_module", l.module, "err", e)
				tally.fail(e)
				continue
			}
			w.resetEventCursor(elogKey{iface: w.iface, target: l.target, module: l.module})
			c.store.DeleteEvents(w.iface, l.target, l.module)
			tally.ok++
		}
		return tally
	})
	c.log.Info("event-log clear complete", "links", n, "interface", scope.Interface, "target", scope.Target)
	return n, err
}

// SetRatingMask writes the rating-score mask (the telemetry counter-mask CDB
// command) on every link matching scope: enabled counts the FEC bin and
// link-down counters in the rating score, disabled leaves them out. The command
// is addressed per (target, dport), with no side, so links are every dport at
// each target, narrowed by the scope's module and dport (the side is ignored).
// It runs as a user job and returns the number of links set.
func (c *Collector) SetRatingMask(ctx context.Context, scope model.ClearScope, enabled bool) (int, error) {
	id := c.jobsReg.Start(model.OpRatingMask, clearScopeSummary(scope), model.OpQueued)
	mask, state := byte(ratingMaskDisabled), "disabled"
	if enabled {
		mask, state = ratingMaskEnabled, "enabled"
	}
	named := scope.Interface != "" || len(scope.Interfaces) > 0
	linksOf := func(info cableInfo) []moduleLink { return c.dportLinksMatching(info, scope) }
	n, err := c.forEachModule(ctx, id, model.OpRatingMask, named, scope.MatchesInterface, linksOf, func(w *moduleWorker, sess *cdbSession, links []moduleLink) linkTally {
		tally := linkTally{w: w}
		for _, l := range links {
			label := dportLabel(w.iface, l.target, l.module, l.dport)
			c.jobsReg.Plan(id, w.iface, 1)
			w.at(l.dport, l.target, "")
			e := w.tx(ctx, func() error { return sess.counterMask(ctx, l.remote, l.dport, mask, c.cfg.Attempts) })
			if e != nil {
				tally.fail(e)
				c.jobsReg.Record(id, jobs.Result{Iface: w.iface, Outcome: model.OutcomeFailed,
					Reason: label + ": " + e.Error(), Stdout: label + ": failed: " + e.Error()})
				c.log.Debug("rating-score mask failed", "interface", w.iface, "target", l.target, "far_module", l.module, "dport", l.dport, "err", e)
				continue
			}
			tally.ok++
			c.jobsReg.Record(id, jobs.Result{Iface: w.iface, Outcome: model.OutcomeSucceeded, Stdout: label + ": mask " + state})
		}
		return tally
	})
	jobState, detail := model.OpCompleted, ""
	if err != nil {
		jobState, detail = model.OpFailed, err.Error()
	}
	c.jobsReg.Finish(id, jobState, detail)
	c.log.Info("rating-score mask set", "links", n, "enabled", enabled, "interface", scope.Interface, "target", scope.Target)
	return n, err
}

// SyncEventLogTime issues the Credo event-log sync-time CDB command (0x8011) for
// every link matching scope, setting the module clock to the server's current
// UTC time so future event timestamps are wall-clock accurate. It runs as a
// user job and returns the number of links synced.
func (c *Collector) SyncEventLogTime(ctx context.Context, scope model.EventScope) (int, error) {
	id := c.jobsReg.Start(model.OpSyncTime, eventScopeSummary(scope), model.OpQueued)
	utc := time.Now().UTC().Unix()
	localOnly := strings.EqualFold(scope.Target, "local")
	n, err := c.forEachEventModule(ctx, id, model.OpSyncTime, scope, func(w *moduleWorker, sess *cdbSession, links []moduleLink) linkTally {
		iface := w.iface
		tally := linkTally{w: w}
		// A 1.0 module has no per-link sync: one SET_MODULE_TIME covers the local
		// end (and every remote unless the scope is local-only), so its first
		// matching link issues it and the rest reuse the outcome.
		var v2Err error
		v2Done := false
		for _, l := range links {
			label := eventLabel(iface, l.target, l.module)
			c.jobsReg.Plan(id, iface, 1)
			w.at(l.dport, l.target, "")
			var e error
			synced := label + ": synced"
			switch {
			case sess.v2() && v2Done:
				e = v2Err
				synced = fmt.Sprintf("%s: covered by the telemetry 1.0 module-wide time sync", label)
			case sess.v2():
				tgt, what := byte(setTimeAllRemote), "local + all remotes"
				if localOnly {
					tgt, what = setTimeLocal, "local"
				}
				e = w.tx(ctx, func() error { return sess.setModuleTime(ctx, tgt, time.Now().UnixNano(), c.cfg.Attempts) })
				v2Err, v2Done = e, true
				synced = fmt.Sprintf("%s: telemetry 1.0 module, synced %s", label, what)
			default:
				e = w.tx(ctx, func() error { return sess.syncEventLogTime(ctx, l.remote, l.dport, utc, c.cfg.Attempts) })
			}
			if e != nil {
				tally.fail(e)
				c.jobsReg.Record(id, jobs.Result{Iface: iface, Outcome: model.OutcomeFailed,
					Reason: label + ": " + e.Error(), Stdout: label + ": failed: " + e.Error()})
				c.log.Debug("event-log sync-time failed", "interface", iface, "target", l.target, "far_module", l.module, "err", e)
				continue
			}
			tally.ok++
			c.jobsReg.Record(id, jobs.Result{Iface: iface, Outcome: model.OutcomeSucceeded, Stdout: synced})
		}
		return tally
	})
	state, detail := model.OpCompleted, ""
	if err != nil {
		state, detail = model.OpFailed, err.Error()
	}
	c.jobsReg.Finish(id, state, detail)
	c.log.Info("event-log sync-time complete", "links", n, "interface", scope.Interface, "target", scope.Target)
	return n, err
}

// modulePorts resolves the datapaths to poll on one module: an explicit override
// when configured, otherwise the dense range 0..count-1 from its cable info.
func (c *Collector) modulePorts(info cableInfo) []int {
	if len(c.cfg.Dports) > 0 {
		return c.cfg.Dports
	}
	dports := make([]int, info.dportCount)
	for i := range dports {
		dports[i] = i
	}
	return dports
}

// drainEventLog reads successive batches for one module's log starting at its
// cursor, stopping when a short batch signals the log is caught up (or the
// batch cap is hit). Each batch read is its own transaction (op slot), and the whole drain
// runs inside the capture's task on the module's worker, so a user op on the
// interface waits for it to finish. It returns the new entries and the
// advanced cursor.
func (c *Collector) drainEventLog(ctx context.Context, w *moduleWorker, info cableInfo, iface string, l moduleLink, k elogKey) ([]model.EventLogEntry, int, error) {
	dport, remote, target := l.dport, l.remote, l.target
	cursor := w.eventCursor(k)
	sess := newModuleSession(w.transport(), w.module, info)
	batch := sess.eventBatch(c.cfg.EventLogCount)
	var all []model.EventLogEntry
	maxBatches := c.cfg.EventLogMaxBatches
	if maxBatches < 1 {
		maxBatches = 1
	}
	for i := 0; i < maxBatches; i++ {
		var entries []model.EventLogEntry
		var capturedAt string
		err := w.tx(ctx, func() error {
			var e error
			entries, e = sess.eventLog(ctx, remote, dport, cursor, batch, c.cfg.Attempts)
			if e == nil {
				capturedAt = time.Now().UTC().Format("2006-01-02T15:04:05.000Z07:00") // stamp at read
			}
			return e
		})
		if err != nil {
			c.log.Debug("event-log read failed",
				"interface", iface, "module", w.module, "dport", dport, "target", target, "err", err)
			return all, cursor, err
		}
		if len(entries) == 0 {
			break
		}
		for j := range entries {
			entries[j].Interface = iface
			entries[j].Target = target
			entries[j].Module = l.module
			entries[j].Mode = w.currentMode()
			entries[j].CaptureTimestamp = capturedAt
			if int(entries[j].UID) > cursor {
				cursor = int(entries[j].UID)
			}
		}
		all = append(all, entries...)
		if len(entries) < batch {
			break // fewer than a full batch: caught up
		}
	}
	return all, cursor, nil
}
