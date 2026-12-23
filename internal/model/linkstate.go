package model

import (
	"strings"
	"time"
)

// OpKind identifies a hardware operation that can run against a link.
type OpKind string

const (
	OpClearEventLogs OpKind = "clear-eventlogs"
	OpClearCounters  OpKind = "clear-counters"
	OpSyncTime       OpKind = "sync-time"
	OpSetMode        OpKind = "set-mode"
	OpRatingMask     OpKind = "rating-mask"
	// Module register access through the server (see CMISAccess, ESDResult).
	OpCMISAccess    OpKind = "cmis-access"
	OpESDDiagnostic OpKind = "esd-diagnostic"
	// The worker's periodic routines, also runnable on demand as operator jobs.
	OpTelemetry    OpKind = "telemetry"
	OpEventCapture OpKind = "event-log-capture"
	// Firmware is read once per cable (captureStatic); this re-reads it on
	// demand, for a module updated in place.
	OpFirmware OpKind = "firmware"
	// OpAutoShutdown is the auto-shutdown reconcile routine: read the module's
	// setting and write the interface's desired one when they differ.
	OpAutoShutdown OpKind = "auto-shutdown"
	// OpSetAutoShutdown is the operator job that records an interface's desired
	// auto-shutdown setting (bookkeeping; the reconcile routine applies it).
	OpSetAutoShutdown OpKind = "set-auto-shutdown"
	// OpOnboard is the automatic job a managed collector runs the first time it
	// sees a module's serial: sync its time, then clear its local counters,
	// before its first telemetry and event-log reads.
	OpOnboard OpKind = "onboard"
)

// JobOrigin says who started a job: an operator (every job before managed
// mode) or the collector itself (onboarding).
type JobOrigin string

const (
	OriginOperator  JobOrigin = "operator"
	OriginAutomatic JobOrigin = "automatic"
)

// OnboardState is where an interface's module is in onboarding. Empty means
// the collector is not managed, or the module has not been seen ready yet.
type OnboardState string

const (
	OnboardPending OnboardState = "pending" // new serial; waits for a collecting mode and a ready module
	OnboardRunning OnboardState = "running" // the onboard job is working on it (or retrying)
	OnboardDone    OnboardState = "done"    // onboarded, now or on an earlier run (the serial is in the ledger)
	OnboardFailed  OnboardState = "failed"  // gave up after retrying; collected anyway, never retried
	OnboardSkipped OnboardState = "skipped" // not onboarded: no serial, or the operator canceled the job
)

// Onboarding is an interface's onboarding status: its state, when it last
// changed, the serial it is about, why it failed or was skipped, and the job
// working on it (0 when none, or when known only from the ledger).
type Onboarding struct {
	State  OnboardState
	At     time.Time
	Serial string
	Reason string
	Job    int64
}

// AutoShutdown is a module's autonomous-shutdown (ASD) setting: whether it
// takes itself to the CMIS fault state (Fault Cause 0x26) when it detects an
// unhealthy condition. The module forgets it on every reset or power cycle,
// so the collector holds a desired value per interface and reconciles it.
//
// Desired values are only ASDEnabled or ASDDisabled. An actual value, what the
// module last reported, may also be ASDUnsupported (the module or transport
// cannot do it) or ASDUnknown (not read since the module last became ready).
type AutoShutdown string

const (
	ASDEnabled     AutoShutdown = "enabled"
	ASDDisabled    AutoShutdown = "disabled"
	ASDUnsupported AutoShutdown = "unsupported"
	ASDUnknown     AutoShutdown = ""
)

// ParseAutoShutdown validates a desired setting: enabled|disabled, also
// accepting on|off and true|false. It is case-insensitive.
func ParseAutoShutdown(s string) (AutoShutdown, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "enabled", "enable", "on", "true":
		return ASDEnabled, true
	case "disabled", "disable", "off", "false":
		return ASDDisabled, true
	}
	return "", false
}

// FaultCauseAutoShutdown is the CMIS Fault Cause (page 0 byte 41) a ZeroFlap module
// reports after an autonomous shutdown.
const FaultCauseAutoShutdown = 0x26

// LinkPhase is the live activity of a single link: idle, or busy running an
// operation. It carries no completion outcome — how an operation worked out is
// recorded in the job log, not on the link.
type LinkPhase string

const (
	LinkIdle LinkPhase = "idle"
	LinkBusy LinkPhase = "busy"
)

// OpState is the lifecycle phase of a job.
type OpState string

const (
	OpQueued    OpState = "queued"
	OpRunning   OpState = "running"
	OpCompleted OpState = "completed"
	OpFailed    OpState = "failed"
	OpBlocked   OpState = "blocked"  // the job was rejected by an interface's mode
	OpCanceled  OpState = "canceled" // the job was canceled before completing
)

// Done reports whether the job state is terminal (completed, failed, blocked or
// canceled).
func (s OpState) Done() bool {
	return s == OpCompleted || s == OpFailed || s == OpBlocked || s == OpCanceled
}

// OperationMode is the operational phase of an interface. It says what the
// interface's worker does on its own (Observes, Collects) and which operator
// actions are accepted (AllowsOps, AllowsDisruptive).
type OperationMode string

const (
	ModeDebug        OperationMode = "debug"
	ModeProvisioning OperationMode = "provisioning"
	ModeStaging      OperationMode = "staging"
	ModeProduction   OperationMode = "production"
	ModeDown         OperationMode = "down"
)

// ModeDefault is the mode assumed for an interface that has not been set. A
// newly-seen interface gets no background collection until an operator promotes
// it. Modes the operator sets are persisted (internal/persist), so a restart
// returns only never-set interfaces here.
const ModeDefault = ModeProvisioning

// ParseMode validates s and returns the corresponding mode. It is
// case-insensitive. The bool is false if s is not a known mode.
func ParseMode(s string) (OperationMode, bool) {
	switch OperationMode(strings.ToLower(strings.TrimSpace(s))) {
	case ModeDebug:
		return ModeDebug, true
	case ModeProvisioning:
		return ModeProvisioning, true
	case ModeStaging:
		return ModeStaging, true
	case ModeProduction:
		return ModeProduction, true
	case ModeDown:
		return ModeDown, true
	default:
		return "", false
	}
}

// Observes reports whether the interface's worker keeps its module
// characterized (identity, state, static data) in this mode: every mode but
// down.
func (m OperationMode) Observes() bool { return m != ModeDown }

// Collects reports whether the interface's worker runs its periodic collection
// (telemetry, event logs, time sync) in this mode: debug, staging, production.
func (m OperationMode) Collects() bool {
	switch m {
	case ModeDebug, ModeStaging, ModeProduction:
		return true
	}
	return false
}

// AllowsOps reports whether operator actions (clear, time sync, on-demand
// reads) are accepted on the interface in this mode: every mode but down.
func (m OperationMode) AllowsOps() bool { return m != ModeDown }

// AllowsDisruptive reports whether disruptive operator actions, ones that can
// take the link down or change how the module runs (CMIS register writes), are
// accepted on the interface in this mode: debug only.
func (m OperationMode) AllowsDisruptive() bool { return m == ModeDebug }

// ModuleState is the physical power state of the module in an interface's cage,
// decoded from CMIS page 0 byte 3 bits[3:1] by the module check.
type ModuleState string

const (
	ModuleAbsent       ModuleState = "absent"    // no module in the cage
	ModuleLowPower     ModuleState = "low-power" // present but held in low power (no link)
	ModulePoweringUp   ModuleState = "powering-up"
	ModuleReady        ModuleState = "ready" // fully powered; telemetry is available
	ModulePoweringDown ModuleState = "powering-down"
	ModuleFault        ModuleState = "fault"
	ModuleUnknown      ModuleState = "unknown"
)

// ModuleInventory is the physical characterization of the module in an
// interface's cage, refreshed by the module check a job runs before working it.
// Present is false for an empty cage. A non-Credo module is shown in the
// link-state view but otherwise ignored beyond a periodic re-check to catch a later Credo swap.
type ModuleInventory struct {
	Probed          bool        // a module check has characterized this cage at least once
	Present         bool        // a module occupies the cage
	IsCredo         bool        // the module is a ZeroFlap module we actively poll
	FormFactor      string      // form factor from the SFF-8024 identifier (byte 0); qsfp|qsfp-dd|osfp|...
	Vendor          string      // CMIS vendor name (bytes 129-144); "" when empty
	PartNumber      string      // CMIS part number (bytes 148-163); "" when empty/unknown
	Serial          string      // CMIS serial number (bytes 166-181); "" when empty/unknown
	MediaIface      string      // application-1 media interface (byte 87); speed+reach, e.g. 400GBASE-DR4
	CableType       string      // media-type category (byte 85); "" when unknown
	State           ModuleState // module power state; only meaningful when Present
	RemoteCount     int         // distinct far-end (remote) modules the cable fans out to; 1 = straight
	DportsPerModule int         // datapaths mapped to each far-end module (dportCount/RemoteCount)
	// TelemetryVersion is the Credo telemetry version (page 1 byte 191; 0 on
	// modules that predate the register, treated as 0.9) and EventLogRevision the
	// event-log entry format (page 0xF9 byte 240). Credo modules only, and
	// meaningful only when VersionsKnown: a failed first read leaves both 0.
	TelemetryVersion int
	EventLogRevision int
	VersionsKnown    bool
	// FaultCause is CMIS page 0 byte 41, read only while State is fault (0
	// otherwise). FaultCauseAutoShutdown means the module shut itself down.
	FaultCause int
}

// ScheduleInfo is the runtime control state of one collector schedule surfaced
// through the schedules view: its name, configured interval and whether it is
// currently enabled.
type ScheduleInfo struct {
	Name     string
	Interval time.Duration
	Enabled  bool
}

// RoutineResult is how an interface's last periodic routine of one kind went: when
// it ran, whether every link succeeded, and the first failure's reason.
type RoutineResult struct {
	At     time.Time
	OK     bool
	Reason string // "" when OK
	Links  int    // links the routine worked
	Failed int    // of which failed
}

// LinkState is the live state of one interface: whether it is idle or busy and,
// when busy, which operation is running and where within the interface it
// currently is (dport/target/side); the outcome of its worker's last periodic
// routines; its operation_mode and module inventory.
type LinkState struct {
	Interface string
	Phase     LinkPhase
	Operation OpKind          // operation currently running; "" when idle
	Mode      OperationMode   // the operation_mode of this interface
	Inventory ModuleInventory // physical module characterization from the module check
	Dport     int             // current position within the interface; -1 when none
	Target    string          // current position target; "" when none
	Side      string          // current position side; "" when none
	Telemetry RoutineResult   // last periodic telemetry routine
	EventLog  RoutineResult   // last periodic event-log capture
	TimeSync  RoutineResult   // last periodic time sync
	// AutoShutdown is the interface's desired auto-shutdown setting (explicit or
	// the configured default); AutoShutdownActual what the local module last
	// reported; AutoShutdownCheck the last reconcile routine.
	AutoShutdown       AutoShutdown
	AutoShutdownActual AutoShutdown
	AutoShutdownCheck  RoutineResult
	// Onboarding is where the interface's module is in managed-mode onboarding.
	Onboarding Onboarding
	Updated    time.Time
}

// OpScope selects which interfaces an operation targets or a query returns, plus
// the finer target/module/dport/side an operation addresses within them. The
// zero value matches every interface.
type OpScope struct {
	Interface  string
	Interfaces []string // non-empty = restrict to this set of interfaces
	Module     *int
	Dport      *int
	Side       string
	Target     string
}

// MatchesInterface reports whether iface falls within the scope's interface
// selection (single field, list, or — when both are empty — every interface).
func (s OpScope) MatchesInterface(iface string) bool {
	return matchInterface(s.Interface, s.Interfaces, iface)
}

// EventScope is the scope's event-log view: the same interface, target and
// module selection without the dport and side dimensions event logs do not have.
func (s OpScope) EventScope() EventScope {
	return EventScope{Interface: s.Interface, Interfaces: s.Interfaces, Module: s.Module, Target: s.Target}
}

// Job is one operator action tracked in the job view, over one or many
// interfaces. Jobs run concurrently across interfaces; on one interface, tasks
// run in submission order, ahead of the worker's own periodic routines. The
// registry keeps active jobs plus a bounded history of finished ones. Stdout
// accumulates a basic log of how the job worked out; Counts tallies the
// per-link results. PerInterface breaks those same results down by interface;
// a job has one lifecycle, not one per interface.
type Job struct {
	ID           int64
	Kind         OpKind
	Scope        string // human-readable scope summary (e.g. "swp1 dport0 local")
	State        OpState
	Detail       string
	Counts       JobCounts
	PerInterface map[string]InterfaceResult // keyed by interface name; nil when empty
	Stdout       string
	Started      time.Time
	Updated      time.Time
	// Disruptive marks a job whose work may take a link down or change how a
	// module runs (it runs only on interfaces in debug; AllowsDisruptive). Set
	// from the same flag that enforces that gate (fanOutSpec.disruptive), so
	// the label and the gate cannot disagree. An installer reads it to avoid
	// restarting the daemon in the middle of such work.
	Disruptive bool
	// Origin says whether an operator started the job or the collector did
	// (onboarding).
	Origin JobOrigin
}

// InterfaceResult is one interface's share of a job: how many of its links the
// job planned and how each ended, plus the most recent non-success reason.
type InterfaceResult struct {
	Planned    int
	Succeeded  int
	Failed     int
	Blocked    int
	Canceled   int
	LastReason string
}

// Problem reports whether the interface had a failure or cancellation.
func (r InterfaceResult) Problem() bool { return r.Failed > 0 || r.Canceled > 0 }

// Outcome is the terminal result of one or more links within a job.
type Outcome string

const (
	OutcomeSucceeded Outcome = "succeeded"
	OutcomeFailed    Outcome = "failed"
	OutcomeBlocked   Outcome = "blocked"
	OutcomeCanceled  Outcome = "canceled"
)

// JobCounts tallies per-link outcomes for a job. Active is how many links are
// still in flight; the rest are terminal results. Total is the planned unit
// count (the denominator for progress). Blocked means a link was passed over
// because its interface's operation_mode refused the operator action (e.g.
// clear-eventlogs on a down interface).
type JobCounts struct {
	Total     int
	Active    int
	Succeeded int
	Failed    int
	Blocked   int
	Canceled  int
}
