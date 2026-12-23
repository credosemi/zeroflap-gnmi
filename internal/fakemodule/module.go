// Package fakemodule is a fake ZeroFlap module: its CMIS memory map and the
// firmware that answers Credo CDB commands. It backs every hardware-free test
// path: the mlxreg-sim CLI, the in-process sysfs fake, and the collector's unit
// test transport. Each wraps it in its own access protocol; none reimplement
// the firmware.
//
// It imports only the standard library so internal/collector tests can use it
// without an import cycle.
package fakemodule

import (
	"fmt"
	"strconv"
	"strings"
)

// Module is one module's memory image plus the firmware state the CDB engine
// reads and mutates. The JSON tags are the mlxreg-sim state-file format.
type Module struct {
	// Lower holds offsets 0..127 (page-independent). It is allocated once and
	// never reassigned, so callers may keep an alias to it.
	Lower []byte `json:"lower"`
	// Upper maps a page number to that page's offsets 128..255.
	Upper map[int][]byte `json:"upper"`

	// Clearable telemetry counters, reset by the 0x8001 CDB command.
	LinkDown uint16 `json:"link_down"`
	PostFec  uint32 `json:"post_fec"`

	// EventLog is the backlog served by the 0x8010 CDB command. On a straight
	// cable it is served for the local module and the far end alike.
	EventLog []Event `json:"event_log"`

	// Breakout is the far-end fan-out of a 1:N breakout cable (0 or 1 =
	// straight). A breakout cable gives each far-end module its own log,
	// RemoteEventLogs[m], read through any dport of that module's group.
	Breakout        int             `json:"breakout,omitempty"`
	RemoteEventLogs map[int][]Event `json:"remote_event_logs,omitempty"`

	// TlmVersion is the Credo telemetry version the firmware speaks (0 or 1 =
	// 0.9, 2 = 1.0; anything else answers no telemetry command) and ElogRev the
	// event-log entry revision (2 = 32-byte nanosecond entries, else 18-byte).
	// SetVersions also writes them to their CMIS registers.
	TlmVersion int `json:"tlm_version"`
	ElogRev    int `json:"elog_rev"`

	// Time-sync bookkeeping, so tests can count commands: SyncTimeCount for the
	// 0.9 per-link 0x8011, SetTimeCount/SetTimeTarget/SetTimeNs for 1.0 0x0006.
	SyncTimeCount int   `json:"sync_time_count"`
	SetTimeCount  int   `json:"set_time_count"`
	SetTimeTarget int   `json:"set_time_target"`
	SetTimeNs     int64 `json:"set_time_ns"`

	// Counter-reset bookkeeping: ResetCount counts reset-counter commands
	// addressed to this module's own end, RemoteResetCount those addressed to
	// the far end (the remote byte set). Local and remote share one set of
	// counters here, so this is how a test tells them apart.
	ResetCount       int `json:"reset_count"`
	RemoteResetCount int `json:"remote_reset_count"`

	// Auto-shutdown. A 1.0 module keeps the setting in AutoShutdown (CMD
	// 0x8005; ASDConfigCount counts configure commands, NoAutoShutdown makes
	// the module reject 0x8005 as unknown); a 0.9 module in Lower[65] bit 0,
	// behind Enter Password (PasswordCount, when the module has no firmware
	// state). A hard reset clears both.
	AutoShutdown   bool `json:"auto_shutdown,omitempty"`
	ASDConfigCount int  `json:"asd_config_count,omitempty"`
	NoAutoShutdown bool `json:"no_auto_shutdown,omitempty"`
	PasswordCount  int  `json:"password_count,omitempty"`

	// ESD self-check (esd.go): ESDCount counts the commands, and ESDFail makes
	// the module report a failure instead of a pass.
	ESDCount int  `json:"esd_count,omitempty"`
	ESDFail  bool `json:"esd_fail,omitempty"`

	// Firmware is the CMIS firmware-management state (firmware.go); nil keeps
	// the fixed Get FW Info reply and answers no firmware-management command.
	// RemoteFirmware is the far end's, keyed like RemoteEventLogs. ProductID is
	// Credo's product ID (page 0xF9 regs 128/129).
	Firmware       *FwState         `json:"firmware,omitempty"`
	RemoteFirmware map[int]*FwState `json:"remote_firmware,omitempty"`
	ProductID      [2]int           `json:"product_id,omitempty"`
	// ResetReads counts the lower-page reads of byte 3 a module resetting onto
	// a new image (Run) still reports low power for.
	ResetReads int `json:"reset_reads,omitempty"`

	// Faults alter CDB replies; the zero value answers correctly.
	Faults Faults `json:"-"`
}

// Event is one event-log record in module flash. Revision-1 entries carry Epoch
// (s) + Ms and two detail words; revision-2 entries carry the same instant in
// nanoseconds and all four detail words.
type Event struct {
	UID     uint16 `json:"uid"`
	Epoch   uint32 `json:"epoch"`
	Ms      uint16 `json:"ms"`
	EventID uint16 `json:"event_id"`
	Detail1 uint32 `json:"detail1"`
	Detail2 uint32 `json:"detail2"`
	Detail3 uint32 `json:"detail3"`
	Detail4 uint32 `json:"detail4"`
}

// Faults make the firmware misbehave in ways the collector must survive.
type Faults struct {
	Status     *byte // report this CDB status instead of success
	CorruptChk bool  // store a check-code that cannot match the reply
	ShortLen   int   // if > 0, truncate telemetry replies to this many bytes
}

// NewBlank returns an empty module: no identity, so discovery treats it as an
// empty cage until something writes one.
func NewBlank() *Module {
	return &Module{Lower: make([]byte, 128), Upper: map[int][]byte{}}
}

// NewSim returns the simulator's module for index: a ZeroFlap module described by
// spec with a non-zero link-down counter (so a clear is observable) and a small
// deterministic event-log backlog. spec is a part number, optionally followed by
// firmware suffixes: "@v2" for Credo telemetry 1.0, "@v<N>" for any other
// telemetry version register value, "@elog2" for revision-2 event logs, and
// "@bo<N>" (N = 2 or 4) for a 1:N breakout cable, e.g.
// "CFZ8D8S2M12BA1HW@v2@elog2". Without suffixes the cable is straight and speaks
// 0.9 with revision-1 event logs. Firmware management (firmware.go) is off
// unless "@fw<a.b.c>" is given; "@pid<maj.min>", "@lpl", "@fwfail<step>" and
// "@lpstuck" refine it. "@esdfail" makes the ESD self-check report a failure.
func NewSim(index int, spec string) *Module {
	part, tlm, elog := ParseCable(spec)
	m := NewBlank()
	m.SetCable("CREDO", part, fmt.Sprintf("SIMSN%09d", index))
	m.SetVersions(tlm, elog)
	if tlm == 2 {
		m.SetESDLaneMap()
	}
	m.ESDFail = hasOption(spec, "esdfail")
	m.LinkDown = uint16(index + 1)
	m.EventLog = seedEventLog(index)
	if n := ParseBreakout(spec); n > 1 {
		m.SetBreakout(n)
		m.RemoteEventLogs = map[int][]Event{}
		for far := 0; far < n; far++ {
			m.RemoteEventLogs[far] = seedRemoteEventLog(index, far)
		}
	}
	if v, pid, lpl, fail, stuck, on := parseFirmwareOptions(spec); on {
		m.SetFirmware(v, pid)
		if lpl {
			m.Firmware.WriteMech = 0x11
		}
		m.Firmware.FailStep = fail
		m.Firmware.StuckLowPower = stuck
	}
	return m
}

// hasOption reports whether a cable spec carries the bare "@<name>" suffix.
func hasOption(spec, name string) bool {
	for _, f := range strings.Split(strings.TrimSpace(spec), "@")[1:] {
		if f == name {
			return true
		}
	}
	return false
}

// ParseBreakout returns the far-end fan-out a cable spec's "@bo<N>" suffix
// asks for, or 1 (straight) without one.
func ParseBreakout(spec string) int {
	for _, f := range strings.Split(strings.TrimSpace(spec), "@")[1:] {
		if strings.HasPrefix(f, "bo") {
			if n, err := strconv.Atoi(f[2:]); err == nil && (n == 2 || n == 4) {
				return n
			}
		}
	}
	return 1
}

// SetBreakout makes the cable a 1:n breakout (n = 2 or 4): the App1 lane-count
// byte (88) reports 2n host lanes over 2 media lanes, so the collector derives n
// far-end modules, and the host-lane bitmap (89) 2n datapaths, two per far-end
// module.
func (m *Module) SetBreakout(n int) {
	m.Breakout = n
	m.Lower[88] = byte(2*n)<<4 | 0x02
	if n == 2 {
		m.Lower[89] = 0x55 // 4 datapaths of 2 lanes
	} else {
		m.Lower[89] = 0xFF // 8 datapaths of 1 lane
	}
}

// ParseCable splits a CREDO_SIM_MODULES cable spec into its part number,
// telemetry version and event-log revision (see NewSim).
func ParseCable(spec string) (part string, tlmVersion, elogRev int) {
	fields := strings.Split(strings.TrimSpace(spec), "@")
	part, tlmVersion, elogRev = fields[0], 1, 1
	for _, f := range fields[1:] {
		switch {
		case f == "elog2":
			elogRev = 2
		case strings.HasPrefix(f, "v"):
			if v, err := strconv.Atoi(f[1:]); err == nil {
				tlmVersion = v
			}
		}
	}
	return part, tlmVersion, elogRev
}

// SetVersions sets the telemetry version and event-log revision the firmware
// speaks and writes them to their registers (page 1 byte 191, page 0xF9 byte
// 240), where the collector reads them.
func (m *Module) SetVersions(tlmVersion, elogRev int) {
	m.TlmVersion, m.ElogRev = tlmVersion, elogRev
	m.upper(tlmVersionPage)[tlmVersionReg-128] = byte(tlmVersion)
	m.upper(elogRevPage)[elogRevReg-128] = byte(elogRev)
}

// NewFor returns NewSim for an index listed in models, else a blank module.
func NewFor(index int, models map[int]string) *Module {
	if model, ok := models[index]; ok {
		return NewSim(index, model)
	}
	return NewBlank()
}

// SetCable writes page-0 CMIS identity (vendor 129, part number 148, serial 166)
// and the lower-memory bytes discovery classifies on: OSFP identifier (0), Ready
// power state (3), optical SMF media (85), 400GBASE-DR4 (87), App1 lane count
// host=2/media=2 i.e. straight (88) and a two-datapath host-lane bitmap (89).
func (m *Module) SetCable(vendor, pn, serial string) {
	writeASCII(m.upper(0), 129-128, vendor, 16)
	writeASCII(m.upper(0), 148-128, pn, 16)
	writeASCII(m.upper(0), 166-128, serial, 16)
	m.Lower[0] = 0x19
	m.Lower[3] = 0x07
	m.Lower[85] = 0x02
	m.Lower[87] = 0x1c
	m.Lower[88] = 0x22
	m.Lower[89] = 0x11
}

// Read returns n bytes at offset: lower memory below 128, else the given page.
// A module resetting onto a new image reports low power in byte 3 for
// ResetReads reads, then ready.
func (m *Module) Read(page, offset, n int) []byte {
	out := make([]byte, n)
	for i := range out {
		switch o := offset + i; {
		case o == 3 && m.ResetReads > 0:
			out[i] = m.Lower[3]
			if m.ResetReads--; m.ResetReads == 0 {
				m.Lower[3] = moduleStateReady
			}
		case o < 128:
			out[i] = m.Lower[o]
		case o < 256:
			out[i] = m.upper(page)[o-128]
		}
	}
	return out
}

// Store writes data at offset without running the firmware; see Engine.Write.
func (m *Module) Store(page, offset int, data []byte) {
	for i, b := range data {
		switch o := offset + i; {
		case o < 128:
			m.Lower[o] = b
		case o < 256:
			m.upper(page)[o-128] = b
		}
	}
}

// Page returns page's upper memory (offsets 128..255) for direct inspection or
// poking; the slice aliases the module's memory.
func (m *Module) Page(page int) []byte {
	return m.upper(page)
}

func (m *Module) upper(page int) []byte {
	if m.Upper == nil {
		m.Upper = map[int][]byte{}
	}
	if m.Upper[page] == nil {
		m.Upper[page] = make([]byte, 128)
	}
	return m.Upper[page]
}

func seedEventLog(index int) []Event {
	base := uint32(1_700_000_000 + index*3600)
	return []Event{
		{UID: 1, Epoch: base, Ms: 10, EventID: 0x0200, Detail1: 0x00010002},
		{UID: 2, Epoch: base + 60, Ms: 250, EventID: 0x0100, Detail1: uint32(index + 1)},
		{UID: 3, Epoch: base + 120, Ms: 500, EventID: 0x000A, Detail1: 0x1, Detail2: 0x2},
		{UID: 4, Epoch: base + 180, Ms: 750, EventID: 0x0106, Detail1: 0xABCD},
		// Detail3/4 are only served in revision-2 entries.
		{UID: 5, Epoch: base + 240, Ms: 900, EventID: 0x0109, Detail1: 0x0180, Detail2: 0x12, Detail3: 42, Detail4: 7},
	}
}

// seedRemoteEventLog is far-end module far's own log on a breakout cable: three
// entries whose detail word 1 names the far-end module (0xFA00 + far), so tests
// can tell the far ends' logs apart.
func seedRemoteEventLog(index, far int) []Event {
	base := uint32(1_700_100_000 + index*3600 + far*600)
	tag := uint32(0xFA00 + far)
	return []Event{
		{UID: 1, Epoch: base, Ms: 5, EventID: 0x000A, Detail1: tag},
		{UID: 2, Epoch: base + 30, Ms: 15, EventID: 0x0200, Detail1: tag},
		{UID: 3, Epoch: base + 90, Ms: 25, EventID: 0x0106, Detail1: tag},
	}
}

func writeASCII(buf []byte, offset int, s string, width int) {
	for i := 0; i < width; i++ {
		c := byte(' ')
		if i < len(s) {
			c = s[i]
		}
		if offset+i < len(buf) {
			buf[offset+i] = c
		}
	}
}
