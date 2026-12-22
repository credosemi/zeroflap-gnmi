// Package config holds runtime configuration for the zf-gnmi server.
package config

import (
	"flag"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/credosemi/zf-gnmi/internal/lockfile"
	"github.com/credosemi/zf-gnmi/internal/model"
)

// Config controls collection and gNMI serving behaviour.
type Config struct {
	// ListenAddr is the gRPC bind address for the gNMI service.
	ListenAddr string

	// Sides to poll: any of "Media", "Host".
	Sides []string

	// Dports overrides the per-cable datapath ports when non-empty.
	Dports []int

	// ModuleRange is the inclusive module index range to probe, e.g. "0-63".
	ModuleRange string

	// StateTTL is how long an unchanged ready cable's heavier state (power
	// state, datapaths, breakout, telemetry version, event-log revision) is
	// reused across identity re-reads before being read again. Identity itself
	// is re-read on ProbeInterval. 0 re-reads state with every identity read.
	StateTTL time.Duration

	// Targets are the link ends to poll: any of "Local", "Remote".
	Targets []string

	// PollInterval is how often each module's worker collects telemetry.
	PollInterval time.Duration

	// EventLogInterval is how often event logs are captured; 0 disables.
	EventLogInterval time.Duration

	// TimeSyncInterval is how often each module's worker syncs its links'
	// event-log clock to the server's UTC time; 0 disables.
	TimeSyncInterval time.Duration

	// AutoShutdownInterval is how often each module's worker checks its local
	// module's auto-shutdown setting against the interface's desired one and
	// rewrites it when they differ (a module forgets it on every reset), and so
	// bounds how long a reset the module check did not see leaves it off; 0
	// disables the periodic routine. It also runs as soon as the check sees a
	// module become ready, and after the desired value is set (that one even
	// with the routine disabled).
	AutoShutdownInterval time.Duration
	// AutoShutdownDefault is the desired auto-shutdown setting ("enabled" or
	// "disabled") for interfaces the operator has not set.
	AutoShutdownDefault string

	// Managed turns on managed mode: interfaces nobody has set default to
	// staging instead of provisioning, and the first time the collector sees a
	// module's serial it onboards it (time sync, then a clear of its local
	// counters) before collecting it.
	Managed bool
	// OnboardFarEnd has onboarding clear the far ends as well as the local end
	// (when remotes are polled): the switch owns every module on its cables.
	// Turn it off on one switch of a switch-to-switch link, so only the other
	// clears it.
	OnboardFarEnd bool

	// ProbeInterval is how long a module's identity (presence, part number,
	// serial) from the module check is trusted before the worker re-reads it —
	// the bound on how long a swap, removal or insertion goes unnoticed. An
	// absent cage is re-checked on the same interval. 0 re-reads every loop.
	ProbeInterval time.Duration

	// PresenceInterval is how often the Cumulus sysfs presence poller reads each
	// module's sx_core present flag and its interface's carrier_changes counter.
	// A change makes the module's worker re-read identity at once instead of at
	// the next ProbeInterval. The poller only triggers re-reads; it never marks a
	// module absent. 0 disables it.
	PresenceInterval time.Duration

	// EventLogCount is the number of entries requested per event-log CDB read.
	EventLogCount int

	// EventLogBuffer is how many recent event-log entries are retained per link.
	EventLogBuffer int

	// EventLogMaxBatches caps how many back-to-back CDB reads one capture routine
	// issues per link while draining a backlog, so a busy log spreads its drain
	// across routines instead of stalling one.
	EventLogMaxBatches int

	// JobHistory is how many finished jobs the job view retains; active jobs
	// are always kept.
	JobHistory int

	// OpTimeout is the per-register-op subprocess timeout (one mlxreg call).
	OpTimeout time.Duration

	// StopTimeout bounds shutdown: on SIGTERM, open Subscribe streams end at
	// once and in-flight Gets and Sets get this long to finish before the gRPC
	// server is stopped hard. Keep it below the service manager's stop timeout
	// (zf-gnmi.service sets TimeoutStopSec=30), which must also cover the
	// collector's 15 s cleanup wait.
	StopTimeout time.Duration

	// CertFile / KeyFile enable TLS when both are set.
	CertFile string
	KeyFile  string

	// Dial-out (internal/dialout): zf-gnmi connects out to each tunnel server in
	// DialOut (host:port) over the OpenConfig gRPC tunnel and registers
	// DialOutTargetID as a GNMI_GNOI target; collectors reach it through the
	// tunnel server. Empty DialOut turns dial-out off.
	DialOut []string
	// DialOutTargetID is the registered target ID; default the hostname.
	DialOutTargetID string
	// DialOutCA verifies the tunnel server (TLS). With DialOutCert and
	// DialOutKey, zf-gnmi also presents a client certificate (mutual TLS).
	DialOutCA   string
	DialOutCert string
	DialOutKey  string
	// DialOutInsecure connects to the tunnel servers in plaintext. It must be
	// set explicitly: a dial-out with no CA is otherwise an error.
	DialOutInsecure bool
	// DialOutKeepalive is the gRPC keepalive ping interval on the outbound
	// connection, so a connection a NAT or firewall dropped is noticed.
	DialOutKeepalive time.Duration

	// MstDev overrides mst-device auto-detection.
	MstDev string

	// MlxregBin is the mlxreg binary to invoke; point it at a simulator to run
	// without hardware.
	MlxregBin string

	// Platform selects the register backend: "cumulus" (mlxreg / sx_core
	// sysfs), "eos"/"arista" (cmisReg worker) or
	// "sonic" (optoe EEPROM files, sonic_platform worker fallback, or sx_core
	// sysfs on Mellanox/NVIDIA SONiC). Left unset (or "auto") it is detected
	// from on-box markers; see detectPlatform.
	Platform string
	// PlatformSource says where Platform came from: "config" (the config file),
	// "detected" (an on-box marker) or "default" (auto, but no marker matched).
	PlatformSource string

	// Access selects the register access path on Cumulus and SONiC: "auto"
	// (probe for the sx_core sysfs EEPROM tree at startup and use it when
	// present, else mlxreg on Cumulus or the sonic transport on SONiC; the
	// default), "sysfs" (force the sx_core EEPROM tree), "mlxreg" (force
	// spawning the mlxreg CLI per op) or "sonic" (force the sonic transport).
	Access string

	// CmisRegPython is the interpreter for the EOS cmisReg worker (the only
	// EOS transport for now). It must be the on-box python with CmisSmbus
	// importable.
	CmisRegPython string

	// SonicPython is the interpreter for the SONiC worker. It must be the host
	// python with sonic_platform importable (the default python3 on SONiC).
	SonicPython string

	// EosLinecard, when set, addresses a modular EOS system: the cmisReg port
	// argument becomes "<linecard>/<port>" instead of a bare "<port>".
	EosLinecard string

	// EosCli is the EOS CLI binary that module identity is read through
	// (`<EosCli> -p 15 -c "show inventory | json"`); point it at a fake to test
	// off-box.
	EosCli string

	// Concurrency caps how many modules are in a register transaction (or a
	// module-check read) at once, daemon-wide, across every job and backend. A
	// value below 1 is treated as 1.
	Concurrency int

	// Threads caps Go-side CPU parallelism (runtime.GOMAXPROCS). 0 selects the
	// compiled default (see runtimecfg.DefaultThreads). An escape hatch for
	// tuning, deliberately not documented in operator-facing surfaces: the
	// default should be right.
	Threads int

	// MemLimit is the soft Go heap ceiling in bytes (debug.SetMemoryLimit).
	// math.MaxInt64 means no limit. An undocumented escape hatch, like Threads.
	MemLimit int64

	// Attempts is the per-link CDB retry count.
	Attempts int

	// LogLevel selects log verbosity: debug, info, warn, error.
	LogLevel string

	// LogFormat selects the log handler: text or json.
	LogFormat string

	// ConfigFile is the config file the settings were loaded from, or "" when
	// none was found and only compiled defaults apply.
	ConfigFile string

	// DataDir is the zf-gnmi-data folder in the working directory, which
	// holds config.yaml and, by default, the state store. It need not exist;
	// with no config file the compiled defaults apply.
	DataDir string

	// StateFile is the on-disk state store (event-log cursors, interface
	// modes); default <DataDir>/state.db. Relative paths resolve against
	// DataDir.
	StateFile string

	// LockFile is the single-instance lock (internal/lockfile); default
	// /var/lock/zf-gnmi.pid. Relative paths resolve against DataDir.
	LockFile string

	// Firmware update.
	//
	// FirmwareConcurrency is how many modules update at once, separate from
	// Concurrency's op slots (each EOS block is a Python worker holding diag on
	// its cage).
	FirmwareConcurrency int
	// FirmwareCacheSize bounds the uploaded-image cache (FirmwareDir) in bytes;
	// the least recently used unpinned images are evicted past it.
	FirmwareCacheSize int64
	// FirmwareDir is the uploaded-image cache, <DataDir>/firmware.
	FirmwareDir string
	// FirmwarePassword is the CDB host password (the value Credo's own
	// firmware-update tools send), sent before firmware commands to modules whose
	// CMIS revision is below 5.0 and before every auto-shutdown write to a 0.8
	// (telemetry version) module.
	FirmwarePassword uint32
	// SonicFirmwarePortToggle lets a SONiC firmware job admin-toggle the
	// module's ports after Run so xcvrd re-initialises it. Off where
	// something else owns CONFIG_DB: the job then stops after Run.
	SonicFirmwarePortToggle bool
	// SonicFirmwarePauseDOM lets a SONiC firmware job set CONFIG_DB
	// dom_polling to disabled on the module's ports during a download, so
	// xcvrd's periodic Get FW Info does not land in the middle of a block.
	SonicFirmwarePauseDOM bool
	// CumulusFirmwareCommitBeforeReset lets a Cumulus firmware job whose module
	// stays in low power after Run (some do on Spectrum) commit the new image and
	// reset the module, the only way it reaches high power there; it then
	// verifies and rolls back if needed. Off, such a Run fails and the module
	// is reset back to its committed image.
	CumulusFirmwareCommitBeforeReset bool
}

// testFlags are the settings that may also be given on the command line, for
// our own testing (the e2e suite, the simulator stack, a developer run). They
// are hidden from -h: every setting is configured through config.yaml, and
// changing one means editing the file and restarting.
var testFlags = []string{
	"listen", "mlxreg-bin", "mst-dev", "access", "module-range", "poll-interval", "event-log-interval",
	"event-log-max-batches", "tls-cert", "tls-key", "threads", "mem-limit", "log-level", "log-format",
	"lock-file", "presence-interval", "stop-timeout", "firmware-concurrency",
	"auto-shutdown-interval", "auto-shutdown-default", "managed", "onboard-far-end",
	"sonic-firmware-port-toggle", "sonic-firmware-pause-dom", "cumulus-firmware-commit-before-reset",
	"dial-out", "dial-out-target-id", "dial-out-ca", "dial-out-cert", "dial-out-key", "dial-out-insecure",
}

// minDialOutKeepalive is the shortest dial-out keepalive accepted (gRPC's own
// floor for client keepalive pings).
const minDialOutKeepalive = 10 * time.Second

// Load builds a Config from compiled defaults, then the config file
// (zf-gnmi-data/config.yaml in the working directory; its keys are the
// setting names), then any test flags on the command line, each overriding the
// one before. A malformed or unsafe config file is an error.
func Load() (*Config, error) {
	return load(os.Args[1:], defaultDeps())
}

func load(args []string, d loadDeps) (*Config, error) {
	c := &Config{}

	var sides, dports, targets, memLimit, fwCache, fwPassword, dialOut string
	fs := flag.NewFlagSet("zf-gnmi", flag.ContinueOnError)
	fs.StringVar(&c.ListenAddr, "listen", ":9339", "gRPC bind address")
	fs.StringVar(&sides, "sides", "Media,Host", "comma-separated sides to poll")
	fs.StringVar(&dports, "dports", "", "explicit datapath ports; empty = per-cable count from the model table")
	fs.StringVar(&targets, "target", "Local,Remote", "comma-separated link ends to poll: Local, Remote")
	fs.StringVar(&c.ModuleRange, "module-range", "0-63", "inclusive module index range to probe, e.g. 0-63")
	fs.DurationVar(&c.PollInterval, "poll-interval", 15*time.Second, "telemetry sweep interval")
	fs.DurationVar(&c.EventLogInterval, "event-log-interval", 10*time.Minute, "event-log capture interval; 0 disables")
	fs.DurationVar(&c.TimeSyncInterval, "time-sync-interval", time.Hour, "background event-log time-sync interval; 0 disables")
	fs.DurationVar(&c.AutoShutdownInterval, "auto-shutdown-interval", 5*time.Minute, "how often each local module's auto-shutdown setting is checked and re-applied; 0 disables")
	fs.StringVar(&c.AutoShutdownDefault, "auto-shutdown-default", "disabled", "desired auto-shutdown setting for interfaces not set by an operator: enabled or disabled")
	fs.BoolVar(&c.Managed, "managed", true, "managed mode: never-set interfaces default to staging, and each new module (by serial) is onboarded with a time sync and a counter clear before it is collected")
	fs.BoolVar(&c.OnboardFarEnd, "onboard-far-end", true, "managed mode: onboarding also clears the far ends (when remotes are polled); turn off on one switch of a switch-to-switch link")
	fs.DurationVar(&c.ProbeInterval, "probe-interval", 30*time.Second, "how long a module's identity check is trusted before a job re-reads it; 0 = re-read before every job")
	fs.DurationVar(&c.PresenceInterval, "presence-interval", 2*time.Second, "Cumulus sysfs: how often present flags and carrier_changes are read to trigger an early identity re-read; 0 disables")
	fs.IntVar(&c.EventLogCount, "event-log-count", 3, "event-log entries requested per CDB read")
	fs.IntVar(&c.EventLogBuffer, "event-log-buffer", 1024, "recent event-log entries retained per link")
	fs.IntVar(&c.EventLogMaxBatches, "event-log-max-batches", 1, "max back-to-back event-log CDB reads per link in one capture pass")
	fs.IntVar(&c.JobHistory, "job-history", 4096, "finished jobs retained in the job view")
	fs.DurationVar(&c.OpTimeout, "op-timeout", 15*time.Second, "per-register-op subprocess timeout")
	fs.DurationVar(&c.StopTimeout, "stop-timeout", 10*time.Second, "on SIGTERM, how long in-flight gNMI calls get to finish before they are cut off")
	fs.StringVar(&c.CertFile, "tls-cert", "", "TLS certificate file (enables TLS with tls-key)")
	fs.StringVar(&c.KeyFile, "tls-key", "", "TLS private key file")
	fs.StringVar(&dialOut, "dial-out", "", "tunnel servers (host:port, comma-separated) to dial out to; empty = dial-out off")
	fs.StringVar(&c.DialOutTargetID, "dial-out-target-id", "", "target ID registered with the tunnel servers; empty = the hostname")
	fs.StringVar(&c.DialOutCA, "dial-out-ca", "", "CA file verifying the tunnel servers (TLS)")
	fs.StringVar(&c.DialOutCert, "dial-out-cert", "", "client certificate presented to the tunnel servers (mutual TLS, with dial-out-key)")
	fs.StringVar(&c.DialOutKey, "dial-out-key", "", "client private key for dial-out-cert")
	fs.BoolVar(&c.DialOutInsecure, "dial-out-insecure", false, "connect to the tunnel servers in plaintext")
	fs.DurationVar(&c.DialOutKeepalive, "dial-out-keepalive", 5*time.Minute, "keepalive ping interval on the dial-out connections")
	fs.StringVar(&c.MstDev, "mst-dev", "", "mst device override, e.g. /dev/mst/mt53120_pciconf0")
	fs.StringVar(&c.MlxregBin, "mlxreg-bin", "mlxreg", "mlxreg binary to invoke (point at a simulator to run without hardware)")
	fs.StringVar(&c.Platform, "platform", "auto", "register backend: auto (eos if "+eosMarker+" exists, sonic if "+sonicMarker+" exists, cumulus if "+cumulusMarker+" exists, else cumulus), cumulus (mlxreg or sysfs), eos/arista (cmisReg worker) or sonic (optoe or sonic_platform)")
	fs.StringVar(&c.Access, "access", "auto", "register access path: auto (detect sx_core sysfs, else mlxreg on Cumulus / sonic on SONiC), sysfs (sx_core EEPROM tree), mlxreg (subprocess) or sonic (optoe + sonic_platform)")
	fs.StringVar(&c.CmisRegPython, "cmisreg-python", "python3", "interpreter for the EOS cmisReg worker; must have CmisSmbus importable")
	fs.StringVar(&c.SonicPython, "sonic-python", "python3", "interpreter for the SONiC worker; must have sonic_platform importable")
	fs.StringVar(&c.EosLinecard, "eos-linecard", "", "EOS modular linecard prefix for the cmisReg port argument; empty = fixed system")
	fs.StringVar(&c.EosCli, "eos-cli", "FastCli", "EOS CLI binary module identity is read through (show inventory | json)")
	fs.IntVar(&c.Concurrency, "concurrency", 32, "max modules in a register transaction at once, daemon-wide")
	fs.IntVar(&c.Threads, "threads", 0, "max Go threads executing at once (GOMAXPROCS); 0 = auto (2-4)")
	fs.StringVar(&memLimit, "mem-limit", DefaultMemLimit, "soft Go heap limit, e.g. 256MiB or 1GB (binary units); 0 or off = no limit")
	fs.IntVar(&c.Attempts, "attempts", 3, "per-link CDB retry count")
	fs.StringVar(&c.LogLevel, "log-level", "info", "log verbosity: debug, info, warn, error")
	fs.StringVar(&c.LogFormat, "log-format", "text", "log format: text or json")
	fs.StringVar(&c.LockFile, "lock-file", lockfile.DefaultPath, "single-instance lock file; relative to the data folder")
	fs.StringVar(&c.StateFile, "state-file", StateFileName, "on-disk state store; relative to the data folder")
	fs.IntVar(&c.FirmwareConcurrency, "firmware-concurrency", 4, "max modules updating firmware at once")
	fs.StringVar(&fwCache, "firmware-cache-size", "64MiB", "uploaded firmware image cache bound, e.g. 64MiB")
	fs.StringVar(&fwPassword, "firmware-password", "0x00001011", "CDB host password: firmware commands on modules below CMIS 5.0, auto-shutdown on telemetry 0.8 modules")
	fs.BoolVar(&c.SonicFirmwarePortToggle, "sonic-firmware-port-toggle", true, "SONiC: admin-toggle a module's ports after a firmware Run so xcvrd re-initialises it")
	fs.BoolVar(&c.CumulusFirmwareCommitBeforeReset, "cumulus-firmware-commit-before-reset", true, "Cumulus: when a module stays in low power after a firmware Run, commit the new image and reset the module (verified, rolled back on failure)")
	fs.BoolVar(&c.SonicFirmwarePauseDOM, "sonic-firmware-pause-dom", true, "SONiC: set dom_polling disabled on a module's ports during a firmware download so xcvrd's reads do not collide with it")

	dir, err := d.workDir()
	if err != nil {
		return nil, fmt.Errorf("locate the working directory: %w", err)
	}
	c.DataDir = filepath.Join(dir, DataDirName)

	// The command line accepts only the test flags. They share fs's values, so
	// a test flag sets the same field the config file key does.
	cl := flag.NewFlagSet("zf-gnmi", flag.ContinueOnError)
	cl.SetOutput(d.stderr)
	cl.Usage = func() {
		fmt.Fprintf(d.stderr, "zf-gnmi is configured by %s;\n"+
			"see deploy/zf-gnmi-data/config.yaml for the settings. Edit it and restart to change them.\n",
			filepath.Join(c.DataDir, ConfigFileName))
	}
	for _, name := range testFlags {
		f := fs.Lookup(name)
		cl.Var(f.Value, f.Name, f.Usage)
	}
	if err := cl.Parse(args); err != nil {
		return nil, err
	}
	onCommandLine := map[string]bool{}
	cl.Visit(func(f *flag.Flag) { onCommandLine[f.Name] = true })

	fromFile, err := c.applyConfigFile(fs, onCommandLine, d)
	if err != nil {
		return nil, err
	}
	// invalid names the config file in a validation error for a setting that
	// came from it, so the operator knows where to look.
	invalid := func(setting string, err error) error {
		if fromFile[setting] {
			return fmt.Errorf("config file %s: %w", c.ConfigFile, err)
		}
		return err
	}

	c.Sides = splitCSV(sides)
	for _, s := range c.Sides {
		if s != "Media" && s != "Host" {
			return nil, invalid("sides", fmt.Errorf("invalid side %q (want Media or Host)", s))
		}
	}
	for _, d := range splitCSV(dports) {
		n, err := strconv.Atoi(d)
		if err != nil {
			return nil, invalid("dports", fmt.Errorf("invalid dport %q: %w", d, err))
		}
		c.Dports = append(c.Dports, n)
	}
	c.Targets = splitCSV(targets)
	for _, t := range c.Targets {
		if t != "Local" && t != "Remote" {
			return nil, invalid("target", fmt.Errorf("invalid target %q (want Local or Remote)", t))
		}
	}
	if len(c.Sides) == 0 {
		return nil, invalid("sides", fmt.Errorf("at least one side is required"))
	}
	if len(c.Targets) == 0 {
		return nil, invalid("target", fmt.Errorf("at least one target is required"))
	}
	c.Platform = strings.ToLower(strings.TrimSpace(c.Platform))
	c.PlatformSource = "config"
	if c.Platform == "" || c.Platform == "auto" {
		c.Platform, c.PlatformSource = detectPlatform(markerExists)
	}
	switch c.Platform {
	case "cumulus", "mlxreg", "sn5600":
		c.Platform = "cumulus"
	case "eos", "arista", "arista7060":
		c.Platform = "eos"
	case "sonic":
		c.Platform = "sonic"
	default:
		return nil, invalid("platform", fmt.Errorf("invalid platform %q (want cumulus, eos or sonic)", c.Platform))
	}
	if c.Threads < 0 {
		return nil, invalid("threads", fmt.Errorf("invalid threads %d (want 0 for auto, or a positive count)", c.Threads))
	}
	ml, err := ParseByteSize(memLimit)
	if err != nil {
		return nil, invalid("mem-limit", fmt.Errorf("invalid mem-limit: %w", err))
	}
	c.MemLimit = ml
	// The same values the gNMI Set and state.db accept (on/off, true/false too).
	asd, ok := model.ParseAutoShutdown(c.AutoShutdownDefault)
	if !ok {
		return nil, invalid("auto-shutdown-default", fmt.Errorf("invalid auto-shutdown-default %q (want enabled or disabled)", c.AutoShutdownDefault))
	}
	c.AutoShutdownDefault = string(asd)
	if c.AutoShutdownInterval < 0 {
		return nil, invalid("auto-shutdown-interval", fmt.Errorf("invalid auto-shutdown-interval %s (want 0 to disable, or a positive duration)", c.AutoShutdownInterval))
	}
	if c.FirmwareConcurrency < 1 {
		return nil, invalid("firmware-concurrency", fmt.Errorf("invalid firmware-concurrency %d (want 1 or more)", c.FirmwareConcurrency))
	}
	fc, err := ParseByteSize(fwCache)
	if err != nil || fc == math.MaxInt64 || fc < 1<<20 {
		return nil, invalid("firmware-cache-size", fmt.Errorf("invalid firmware-cache-size %q (want a size of at least 1MiB)", fwCache))
	}
	c.FirmwareCacheSize = fc
	pw, err := strconv.ParseUint(strings.TrimSpace(fwPassword), 0, 32)
	if err != nil {
		return nil, invalid("firmware-password", fmt.Errorf("invalid firmware-password %q (want a 32-bit number, e.g. 0x00001011)", fwPassword))
	}
	c.FirmwarePassword = uint32(pw)
	c.FirmwareDir = filepath.Join(c.DataDir, "firmware")
	c.StateFile = resolveIn(c.DataDir, c.StateFile)
	c.LockFile = resolveIn(c.DataDir, c.LockFile)
	// A relative TLS file is in the data folder, like the state store, so the
	// certificate moves with the folder (an install, an import, a rollback).
	// Empty stays empty: TLS is off unless both are set.
	if c.CertFile != "" {
		c.CertFile = resolveIn(c.DataDir, c.CertFile)
	}
	if c.KeyFile != "" {
		c.KeyFile = resolveIn(c.DataDir, c.KeyFile)
	}
	if err := c.loadDialOut(dialOut, invalid, d); err != nil {
		return nil, err
	}
	if c.ListenAddr == "" && !c.DialOutEnabled() {
		return nil, invalid("listen", fmt.Errorf("listen may be empty (no dial-in) only with dial-out set"))
	}
	return c, nil
}

// loadDialOut parses and checks the dial-out settings. They are only checked
// when dial-out is on. The security mode follows from which files are set:
// dial-out-ca alone is TLS, with dial-out-cert and dial-out-key it is mutual
// TLS, and plaintext needs dial-out-insecure, so a forgotten setting never
// downgrades the connection silently. The files are read by -check-config and
// at startup, not here.
func (c *Config) loadDialOut(servers string, invalid func(string, error) error, d loadDeps) error {
	c.DialOut = splitCSV(servers)
	if !c.DialOutEnabled() {
		return nil
	}
	for _, s := range c.DialOut {
		if _, _, err := net.SplitHostPort(s); err != nil {
			return invalid("dial-out", fmt.Errorf("invalid dial-out server %q (want host:port): %w", s, err))
		}
	}
	files := c.DialOutCA != "" || c.DialOutCert != "" || c.DialOutKey != ""
	switch {
	case c.DialOutInsecure && files:
		return invalid("dial-out-insecure", fmt.Errorf("dial-out-insecure cannot be combined with dial-out-ca, dial-out-cert or dial-out-key"))
	case (c.DialOutCert == "") != (c.DialOutKey == ""):
		return invalid("dial-out-cert", fmt.Errorf("dial-out-cert and dial-out-key must be set together"))
	case c.DialOutCert != "" && c.DialOutCA == "":
		return invalid("dial-out-ca", fmt.Errorf("dial-out-cert needs dial-out-ca to verify the tunnel server"))
	case !c.DialOutInsecure && c.DialOutCA == "":
		return invalid("dial-out-ca", fmt.Errorf("dial-out needs dial-out-ca (TLS), or dial-out-insecure for plaintext"))
	}
	if c.DialOutKeepalive < minDialOutKeepalive {
		return invalid("dial-out-keepalive", fmt.Errorf("invalid dial-out-keepalive %s (want at least %s)", c.DialOutKeepalive, minDialOutKeepalive))
	}
	if c.DialOutTargetID == "" {
		h, err := d.hostname()
		if err != nil || h == "" {
			return invalid("dial-out-target-id", fmt.Errorf("dial-out-target-id is not set and the hostname is unavailable: %v", err))
		}
		c.DialOutTargetID = h
	}
	// Relative files are in the data folder, like tls-cert.
	c.DialOutCA = resolveIn(c.DataDir, c.DialOutCA)
	c.DialOutCert = resolveIn(c.DataDir, c.DialOutCert)
	c.DialOutKey = resolveIn(c.DataDir, c.DialOutKey)
	return nil
}

// DialOutEnabled reports whether any tunnel server is configured.
func (c *Config) DialOutEnabled() bool { return len(c.DialOut) > 0 }

// DialOutMutualTLS reports whether zf-gnmi presents a client certificate to the
// tunnel servers.
func (c *Config) DialOutMutualTLS() bool { return c.DialOutCert != "" && c.DialOutKey != "" }

// applyConfigFile loads the config file in the data folder, if there is one,
// and sets each of its values on fs, except for test flags given on the command
// line, which win. Values go through the settings' own parsing, and the
// validation after it. It returns the settings it applied.
func (c *Config) applyConfigFile(fs *flag.FlagSet, onCommandLine map[string]bool, d loadDeps) (map[string]bool, error) {
	path, values, err := readConfigFile(filepath.Join(c.DataDir, ConfigFileName), d.euid)
	if err != nil {
		return nil, err
	}
	c.ConfigFile = path
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys) // report the first bad key deterministically
	applied := map[string]bool{}
	for _, k := range keys {
		if fs.Lookup(k) == nil {
			return nil, fmt.Errorf("config file %s: unknown setting %q", path, k)
		}
		if onCommandLine[k] {
			continue
		}
		if err := fs.Set(k, values[k]); err != nil {
			return nil, fmt.Errorf("config file %s: %s: invalid value %q: %w", path, k, values[k], err)
		}
		applied[k] = true
	}
	return applied, nil
}

// IsEOS reports whether the EOS/Arista register backend is selected.
func (c *Config) IsEOS() bool { return c.Platform == "eos" }

// IsSONiC reports whether the SONiC register backend is selected.
func (c *Config) IsSONiC() bool { return c.Platform == "sonic" }

// Platform markers: the release file on every Arista EOS image, the version
// file on every SONiC image, and Cumulus Linux's configuration directory.
const (
	eosMarker     = "/etc/Eos-release"
	sonicMarker   = "/etc/sonic/sonic_version.yml"
	cumulusMarker = "/etc/cumulus"
)

// markerExists reports whether a platform marker exists; tests replace it.
var markerExists = func(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// detectPlatform picks the platform from on-box markers, so operators need not
// configure it, and says how it decided: "detected" when a marker matched, or
// "default" when none did and it fell back to cumulus (dev machines, tests,
// containers).
func detectPlatform(exists func(path string) bool) (platform, source string) {
	switch {
	case exists(eosMarker):
		return "eos", "detected"
	case exists(sonicMarker):
		return "sonic", "detected"
	case exists(cumulusMarker):
		return "cumulus", "detected"
	}
	return "cumulus", "default"
}

// TLSEnabled reports whether both a cert and key were supplied.
func (c *Config) TLSEnabled() bool { return c.CertFile != "" && c.KeyFile != "" }

// DefaultMemLimit is the compiled -mem-limit default: a soft ceiling that keeps
// the Go heap from squeezing the switch's own agents out of RAM.
const DefaultMemLimit = "256MiB"

// ParseByteSize parses a -mem-limit value: a plain byte count, or a number
// with a KB/MB/GB or KiB/MiB/GiB suffix (case-insensitive). Both suffix
// spellings are binary (1024) to match Go's own GOMEMLIMIT semantics, so 256MB
// equals 256MiB. "0" and "off" mean no limit and return math.MaxInt64.
func ParseByteSize(s string) (int64, error) {
	v := strings.TrimSpace(s)
	if strings.EqualFold(v, "off") || v == "0" {
		return math.MaxInt64, nil
	}
	mult := int64(1)
	upper := strings.ToUpper(v)
	for _, u := range []struct {
		suffix string
		mult   int64
	}{
		{"KIB", 1 << 10}, {"MIB", 1 << 20}, {"GIB", 1 << 30},
		{"KB", 1 << 10}, {"MB", 1 << 20}, {"GB", 1 << 30},
		{"B", 1},
	} {
		if strings.HasSuffix(upper, u.suffix) {
			mult = u.mult
			v = strings.TrimSpace(v[:len(v)-len(u.suffix)])
			break
		}
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%q is not a positive size (e.g. 256MiB, 1GB, or 0/off for no limit)", s)
	}
	if n > math.MaxInt64/mult {
		return 0, fmt.Errorf("%q overflows", s)
	}
	return n * mult, nil
}

func splitCSV(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}
