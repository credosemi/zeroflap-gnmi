package fakemodule

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/rand"
	"time"
)

// CDB constants. These mirror internal/collector/cdb.go, which this package
// must not import (collector tests import this package).
const (
	lplPage = 0x9F // CDB local payload page

	// Telemetry 0.9 commands.
	cmdTelemetry = 0x8000
	cmdReset     = 0x8001
	cmdEventLog  = 0x8010 // same in 1.0
	cmdSyncTime  = 0x8011

	// Telemetry 1.0 commands.
	cmdCapV2          = 0x8000 // capability advertisement
	cmdTelemetryV2    = 0x8001
	cmdResetV2        = 0x8002
	cmdSetTimeV2      = 0x0006 // SET_MODULE_TIME
	cmdRemoteFwInfoV2 = 0x8030
	cmdAutoShutdownV2 = 0x8005 // auto-shutdown: op 0 retrieve / 1 configure, control 0/1

	cmdLocalFwInfo = 0x0100 // both versions

	// asdControlReg is the 0.9 auto-shutdown control: lower page byte 65 bit 0.
	asdControlReg = 65

	statusSuccess = 0x01
	statusFailed  = 0x40 // command failed / not supported by this firmware
	// statusCmdUnknown is CMIS "failed, CMDID unknown".
	statusCmdUnknown = 0x41

	// Version registers: telemetry version (page 1 byte 191) and event-log
	// revision (page 0xF9 byte 240).
	tlmVersionPage = 0x01
	tlmVersionReg  = 191
	elogRevPage    = 0xF9
	elogRevReg     = 240
)

// TelemetryFunc builds a telemetry reply (RLP) for one datapath.
type TelemetryFunc func(m *Module, index, dport int, remote, media bool) []byte

// Engine is the module firmware. Its zero value behaves like the simulator:
// time-varying synthetic telemetry and a fixed firmware-info reply.
type Engine struct {
	Telemetry   TelemetryFunc    // 0.9 telemetry reply; nil: SimTelemetry at Now()
	TelemetryV2 TelemetryFunc    // 1.0 telemetry reply; nil: SimTelemetryV2 at Now()
	Firmware    func() []byte    // nil: SimFirmware
	Now         func() time.Time // nil: time.Now
}

// Write stores data and, like the cable, runs the CDB command when the write
// covers byte 128 of the CDB page (the command header).
func (e Engine) Write(m *Module, index, page, offset int, data []byte) {
	m.Store(page, offset, data)
	if page == lplPage && offset <= 128 && 128 < offset+len(data) {
		e.RunCDB(m, index)
	}
}

// RunCDB executes the command in the CDB header in the dialect of the module's
// telemetry version (runV1 / runV2) and posts its reply and status. A command
// this firmware does not implement — including the other dialect's — completes
// with a failure status, as real firmware does.
func (e Engine) RunCDB(m *Module, index int) {
	cmd := m.Read(lplPage, 128, 18)
	cmdid := int(cmd[0])<<8 | int(cmd[1])

	var ok bool
	var fwStatus byte // a firmware-management failure status (firmware.go)
	switch {
	case m.TlmVersion > 2:
		// an unsupported telemetry version answers nothing
	case cmdid == cmdRemoteCMISByte:
		ok = m.remoteCMISRead(cmd)
	default:
		if handled, st := m.runFirmware(cmdid, m.TlmVersion == 2); handled {
			ok, fwStatus = true, st
		} else if m.TlmVersion == 2 {
			ok = e.runV2(m, index, cmdid, cmd)
		} else {
			ok = e.runV1(m, index, cmdid, cmd)
		}
	}
	status := byte(statusSuccess)
	switch {
	case !ok && cmdid == cmdAutoShutdownV2:
		// A module without the feature: "CMDID unknown", as the spec has it,
		// which the collector reads as unsupported.
		m.postEmpty()
		status = statusCmdUnknown
	case !ok:
		m.postEmpty()
		status = statusFailed
	case fwStatus != 0:
		status = fwStatus
	case m.Faults.Status != nil:
		status = *m.Faults.Status
	}
	m.Lower[8] = 0x40    // block-complete flag
	m.Lower[37] = status // command no longer in progress
}

// runV1 serves the 0.9 command set: telemetry (0x8000), reset counters
// (0x8001), event log read/wipe (0x8010), event-log sync time (0x8011), Get
// FW Info (0x0100 local, 0x8100|dport<<12 remote) and the ESD self-check
// (0x8030). It reports whether it recognised the command.
func (e Engine) runV1(m *Module, index, cmdid int, cmd []byte) bool {
	switch {
	case cmdid == cmdTelemetry:
		m.postTelemetry(e.telemetry(m, index, int(cmd[10]), cmd[8] != 0, cmd[9] != 0))
	case cmdid == cmdReset:
		m.resetCounters(cmd[8] != 0)
	case cmdid == cmdEventLog:
		m.eventLog(cmd)
	case cmdid == cmdSyncTime:
		m.SyncTimeCount++
		m.postEmpty()
	case cmdid == cmdEnterPassword:
		// Unlocks the auto-shutdown control (byte 65) on a 0.9 module. A module
		// with firmware state takes it in runFirmware instead.
		m.PasswordCount++
		m.postEmpty()
	case cmdid&0x0FFF == cmdLocalFwInfo: // the remote datapath rides in the CMDID
		m.postReply(e.firmwareInfo(m, cmdid&0x8000 != 0, (cmdid>>12)&0x7))
	case cmdid == cmdESDV1:
		m.postReply(m.esdReply())
	default:
		return false
	}
	return true
}

// resetCounters serves a reset-counter command (0.9 0x8001, 1.0 0x8002): it
// zeroes the counters and records which end the command addressed.
func (m *Module) resetCounters(remote bool) {
	m.LinkDown, m.PostFec = 0, 0
	if remote {
		m.RemoteResetCount++
	} else {
		m.ResetCount++
	}
	m.postEmpty()
}

// runV2 serves the 1.0 command set: capability (0x8000), telemetry (0x8001),
// reset counters (0x8002), event log (0x8010), set module time (0x0006), Get
// FW Info (0x0100 local, 0x8030 remote with the dport in the payload), auto-
// shutdown (0x8005) and the ESD self-check (0x8040). It reports whether it
// recognised the command.
func (e Engine) runV2(m *Module, index, cmdid int, cmd []byte) bool {
	switch cmdid {
	case cmdCapV2:
		m.postReply(capabilityReply(cmd[8]))
	case cmdTelemetryV2:
		m.postTelemetry(e.telemetryV2(m, index, int(cmd[10]), cmd[8] != 0, cmd[9] != 0))
	case cmdResetV2:
		m.resetCounters(cmd[8] != 0)
	case cmdEventLog:
		m.eventLog(cmd)
	case cmdSetTimeV2:
		m.SetTimeCount++
		m.SetTimeNs = int64(binary.BigEndian.Uint64(cmd[8:16]))
		m.SetTimeTarget = int(cmd[17])
		m.postEmpty()
	case cmdLocalFwInfo:
		m.postReply(e.firmwareInfo(m, false, 0))
	case cmdRemoteFwInfoV2:
		m.postReply(e.firmwareInfo(m, true, int(cmd[8])))
	case cmdAutoShutdownV2:
		if m.NoAutoShutdown {
			return false
		}
		if cmd[8] == 0x01 {
			m.AutoShutdown = cmd[9] == 0x01
			m.ASDConfigCount++
		}
		var st byte
		if m.AutoShutdown {
			st = 1
		}
		m.postReply([]byte{st})
	case cmdESDV2:
		m.postReply(m.esdReply())
	default:
		return false
	}
	return true
}

// eventLog serves 0x8010, identical in both dialects: read (option 0) entries
// after a last-read id, or wipe (option 1). The payload's target (byte 14) and
// dport (byte 15) pick the log: on a breakout cable a remote command reaches the
// far-end module of that dport's group (two datapaths per far-end module, see
// SetBreakout); otherwise every target and dport share EventLog.
func (m *Module) eventLog(cmd []byte) {
	remote, dport := cmd[14] != 0, int(cmd[15])
	far, perModule := 0, remote && m.Breakout > 1 && m.RemoteEventLogs != nil
	if perModule {
		far = dport / 2
	}
	if cmd[13] != 0 {
		if perModule {
			m.RemoteEventLogs[far] = nil
		} else {
			m.EventLog = nil
		}
		m.postEmpty()
		return
	}
	events := m.EventLog
	if perModule {
		events = m.RemoteEventLogs[far]
	}
	lastID := uint32(cmd[8])<<24 | uint32(cmd[9])<<16 | uint32(cmd[10])<<8 | uint32(cmd[11])
	m.postReply(m.eventLogReply(events, lastID, int(cmd[12])))
}

// postTelemetry posts a telemetry reply, truncated by the ShortLen fault.
func (m *Module) postTelemetry(rlp []byte) {
	if n := m.Faults.ShortLen; n > 0 && n < len(rlp) {
		rlp = rlp[:n]
	}
	m.postReply(rlp)
}

// capabilityReply answers the 1.0 capability advertisement: the command-support
// bitmaps for cap type 0, and every telemetry category supported (CAT1 0xFF,
// CAT2 0x1F) for cap types 1 (local) and 2 (remote).
func capabilityReply(capType byte) []byte {
	if capType == 0 {
		rlp := make([]byte, 32)
		rlp[1] = 0x1F // CMDIDs 0x8000-0x8004 in the first group
		return rlp
	}
	return []byte{0xFF, 0x1F}
}

func (m *Module) postReply(rlp []byte) {
	chk := CheckCode(rlp)
	if m.Faults.CorruptChk {
		chk ^= 0xFF
	}
	m.Store(lplPage, 134, []byte{byte(len(rlp)), chk})
	m.Store(lplPage, 136, rlp)
}

func (m *Module) postEmpty() {
	m.Store(lplPage, 134, []byte{0, CheckCode(nil)})
}

func (e Engine) telemetry(m *Module, index, dport int, remote, media bool) []byte {
	if e.Telemetry != nil {
		return e.Telemetry(m, index, dport, remote, media)
	}
	now := time.Now
	if e.Now != nil {
		now = e.Now
	}
	return SimTelemetry(m, index, dport, now())
}

func (e Engine) telemetryV2(m *Module, index, dport int, remote, media bool) []byte {
	if e.TelemetryV2 != nil {
		return e.TelemetryV2(m, index, dport, remote, media)
	}
	now := time.Now
	if e.Now != nil {
		now = e.Now
	}
	return SimTelemetryV2(m, index, dport, now())
}

func (e Engine) firmware() []byte {
	if e.Firmware != nil {
		return e.Firmware()
	}
	return SimFirmware()
}

// CheckCode is the CDB reply check-code: the inverted low byte of the sum.
func CheckCode(b []byte) byte {
	sum := 0
	for _, x := range b {
		sum += int(x)
	}
	return byte((^sum) & 0xFF)
}

// SimFirmware is a Get FW Info reply: status flags (A operational, B
// administrative), an image bitmap (A/B/Boot present), then major.minor.build
// per image at offsets 2 (A = 1.2.10), 38 (B = 1.3.5) and 74 (Boot = 0.9.1).
func SimFirmware() []byte {
	rlp := make([]byte, 78)
	rlp[0] = 0x21
	rlp[1] = 0x07
	rlp[2], rlp[3], rlp[4], rlp[5] = 1, 2, 0, 10
	rlp[38], rlp[39], rlp[40], rlp[41] = 1, 3, 0, 5
	rlp[74], rlp[75], rlp[76], rlp[77] = 0, 9, 0, 1
	return rlp
}

// eventLogReply is a 1-byte entry count followed by up to count little-endian
// records with uid > lastID (all records when lastID is 0xFFFFFFFF). Revision 1
// records are 18 bytes (uid, u32 s, u16 ms, id, 2 details); revision 2 records
// are 32 bytes (uid, u64 ns, id, 4 details, 4 pad).
func (m *Module) eventLogReply(events []Event, lastID uint32, count int) []byte {
	le := binary.LittleEndian
	var body []byte
	n := 0
	for _, e := range events {
		if lastID != 0xFFFFFFFF && uint32(e.UID) <= lastID {
			continue
		}
		if n >= count {
			break
		}
		var rec []byte
		if m.ElogRev == 2 {
			rec = make([]byte, 32)
			le.PutUint16(rec[0:2], e.UID)
			le.PutUint64(rec[2:10], uint64(e.Epoch)*1e9+uint64(e.Ms)*1e6)
			le.PutUint16(rec[10:12], e.EventID)
			le.PutUint32(rec[12:16], e.Detail1)
			le.PutUint32(rec[16:20], e.Detail2)
			le.PutUint32(rec[20:24], e.Detail3)
			le.PutUint32(rec[24:28], e.Detail4)
		} else {
			rec = make([]byte, 18)
			le.PutUint16(rec[0:2], e.UID)
			le.PutUint32(rec[2:6], e.Epoch)
			le.PutUint16(rec[6:8], e.Ms)
			le.PutUint16(rec[8:10], e.EventID)
			le.PutUint32(rec[10:14], e.Detail1)
			le.PutUint32(rec[14:18], e.Detail2)
		}
		body = append(body, rec...)
		n++
	}
	return append([]byte{byte(n)}, body...)
}

// SimTelemetry is a healthy, plausible telemetry reply whose analog values
// jitter with a seed that changes every 3s, so successive reads differ. The
// clearable counters come from the module state.
func SimTelemetry(m *Module, index, dport int, now time.Time) []byte {
	rlp := make([]byte, 112)
	be := binary.BigEndian
	r := rand.New(rand.NewSource(int64(index*100+dport) + now.Unix()/3))
	jitter := func(base, span float64) float64 { return base + (r.Float64()-0.5)*span }

	rlp[0] = 0x01 // link up
	rlp[3] = 95   // rating score (healthy)
	writeASCII(rlp, 4, fmt.Sprintf("CREDOSIM%02d%02d", index, dport), 16)

	be.PutUint16(rlp[20:22], m.LinkDown) // link-down counter (clearable)
	be.PutUint32(rlp[22:26], 3600)       // link-up time (s)
	rlp[29] = 128                        // mpi raw (media only)

	be.PutUint16(rlp[30:32], uint16(jitter(25, 3)*256))        // SNR ~25 dB
	be.PutUint16(rlp[32:34], uint16(12*256))                   // LTP
	be.PutUint16(rlp[34:36], uint16(jitter(210, 20)))          // eye 1
	be.PutUint16(rlp[36:38], uint16(jitter(205, 20)))          // eye 2
	be.PutUint16(rlp[38:40], uint16(jitter(215, 20)))          // eye 3
	be.PutUint16(rlp[40:42], uint16(int16(jitter(45, 4)*256))) // temp ~45C
	be.PutUint16(rlp[42:44], 33000)                            // 3.3 V
	be.PutUint16(rlp[44:46], 6310)                             // rx min ~ -2 dBm
	be.PutUint16(rlp[46:48], 7940)                             // rx max ~ -1 dBm

	be.PutUint16(rlp[48:50], berRaw(jitter(1e-6, 5e-7))) // pre-FEC BER
	be.PutUint32(rlp[50:54], m.PostFec)                  // post-FEC errors (clearable)

	be.PutUint64(rlp[54:62], uint64(1_000_000+r.Intn(1000))) // fec bin0
	off := 62
	for i := 1; i < 8; i++ {
		be.PutUint32(rlp[off:off+4], uint32(r.Intn(500)))
		off += 4
	}
	for i := 8; i < 16; i++ {
		be.PutUint16(rlp[off:off+2], uint16(r.Intn(50)))
		off += 2
	}

	rlp[106] = byte(dport)           // data path id
	rlp[107] = 0x1f                  // detection status
	be.PutUint16(rlp[108:110], 8130) // tx min ~ -0.9 dBm
	be.PutUint16(rlp[110:112], 9120) // tx max ~ -0.4 dBm
	return rlp
}

// SimTelemetryV2 is SimTelemetry in the 1.0 reply layout (120 bytes; offsets
// are register minus 136). Regs 136-183 match 0.9 except reg 165 (reserved);
// then Tx power min/max (184/186), MPI as u16/1000 (188), laser temperature
// s16/256 (190), Pre-FEC BER (198), Post-FEC errors (200) and the FEC bins
// (204-255). The 0.9 shuffle data-path / in-band detection bytes are gone.
func SimTelemetryV2(m *Module, index, dport int, now time.Time) []byte {
	rlp := make([]byte, 120)
	be := binary.BigEndian
	r := rand.New(rand.NewSource(int64(index*100+dport) + now.Unix()/3))
	jitter := func(base, span float64) float64 { return base + (r.Float64()-0.5)*span }

	rlp[0] = 0x01 // link up
	rlp[3] = 95   // rating score (healthy)
	writeASCII(rlp, 4, fmt.Sprintf("CREDOSIM%02d%02d", index, dport), 16)

	be.PutUint16(rlp[20:22], m.LinkDown) // link-down counter (clearable)
	be.PutUint32(rlp[22:26], 3600)       // link-up time (s)
	// rlp[26..28] flags = 0; rlp[29] (reg 165) reserved

	be.PutUint16(rlp[30:32], uint16(jitter(25, 3)*256))        // SNR ~25 dB
	be.PutUint16(rlp[32:34], uint16(12*256))                   // LTP
	be.PutUint16(rlp[34:36], uint16(jitter(210, 20)))          // eye 1
	be.PutUint16(rlp[36:38], uint16(jitter(205, 20)))          // eye 2
	be.PutUint16(rlp[38:40], uint16(jitter(215, 20)))          // eye 3
	be.PutUint16(rlp[40:42], uint16(int16(jitter(45, 4)*256))) // temp ~45C
	be.PutUint16(rlp[42:44], 33000)                            // 3.3 V
	be.PutUint16(rlp[44:46], 6310)                             // rx min ~ -2 dBm
	be.PutUint16(rlp[46:48], 7940)                             // rx max ~ -1 dBm
	be.PutUint16(rlp[48:50], 8130)                             // tx min ~ -0.9 dBm
	be.PutUint16(rlp[50:52], 9120)                             // tx max ~ -0.4 dBm
	be.PutUint16(rlp[52:54], 650)                              // MPI raw: 0.65 (media only)
	be.PutUint16(rlp[54:56], uint16(int16(jitter(52, 2)*256))) // laser temp ~52C

	be.PutUint16(rlp[62:64], berRaw(jitter(1e-6, 5e-7))) // pre-FEC BER
	be.PutUint32(rlp[64:68], m.PostFec)                  // post-FEC errors (clearable)

	be.PutUint64(rlp[68:76], uint64(1_000_000+r.Intn(1000))) // fec bin0
	off := 76
	for i := 1; i < 8; i++ {
		be.PutUint32(rlp[off:off+4], uint32(r.Intn(500)))
		off += 4
	}
	for i := 8; i < 16; i++ {
		be.PutUint16(rlp[off:off+2], uint16(r.Intn(50)))
		off += 2
	}
	return rlp
}

// berRaw encodes a BER as the decoder reads it: value = mantissa * 10^(exp-24),
// mantissa in bits 0..10, exp in bits 11..15.
func berRaw(v float64) uint16 {
	if v <= 0 {
		return 0
	}
	exp := 0
	for v < 1000 && exp < 31 {
		v *= 10
		exp++
	}
	man := uint16(math.Round(v)) & 0x7FF
	e := uint16(24-exp) & 0x1F
	return man | e<<11
}
