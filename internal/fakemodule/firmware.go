package fakemodule

// CMIS firmware management, as Credo modules answered it on hardware: Get
// Firmware Management Features (0x0041), Enter Password
// (0x0001), Start / Write LPL / Write EPL / Complete / Run / Commit / Abort
// (0x0101..0x010A, 0x0102), Credo's far-end forms (1.x: 0x81xx | dport<<12;
// 2.x: 0x8031..0x8036 with the dport in the payload), Get FW Info from the bank
// state, and the far-end CMIS byte read (0x8020) the collector uses to check the
// far end's identity.
//
// The image is validated the way the module does it, independently of the
// collector's parser: header CRC-32 at 252, payload length at 8, payload CRC-32
// at 12, product ID at 5/6, version at 32..34. No image bytes are kept (only a
// running CRC), so mlxreg-sim's state file stays small.

import (
	"encoding/binary"
	"hash/crc32"
	"strconv"
	"strings"
)

const (
	cmdEnterPassword  = 0x0001
	cmdFwMgmtFeatures = 0x0041
	cmdFwStart        = 0x0101
	cmdFwAbort        = 0x0102
	cmdFwWriteLPL     = 0x0103
	cmdFwWriteEPL     = 0x0104
	cmdFwComplete     = 0x0107
	cmdFwRun          = 0x0109
	cmdFwCommit       = 0x010A

	cmdRemoteCMISByte = 0x8020

	eplFirstPage = 0xA0

	// Failure statuses Credo modules report.
	statusParam         = 0x42 // parameter range error or not supported
	statusImageCRC      = 0x73
	statusCompleteErr   = 0x74
	statusCommitErr     = 0x75
	statusSequence      = 0x76
	statusSKU           = 0x79
	statusBlockAddrIncr = 0x7C

	fwHeaderSize = 256

	// moduleStateLowPwr / moduleStateReady are lower byte 3 values (state in bits
	// 3:1): what a module reports while resetting onto a new image, and after.
	moduleStateLowPwr = 0x02
	moduleStateReady  = 0x07

	// resetReads is how many lower-page byte-3 reads a module reports low power
	// for after Run before it is ready again.
	resetReads = 3
)

// FwBank is one firmware image bank.
type FwBank struct {
	Version [3]int `json:"version"` // major, minor, build
	Present bool   `json:"present"`
}

// FwDownload is an open download: Start was accepted, Complete has not run.
type FwDownload struct {
	Bank   int    `json:"bank"`   // the inactive bank being written
	Size   int    `json:"size"`   // image size Start announced
	Next   int    `json:"next"`   // next expected block address
	Header []byte `json:"header"` // the image's first 256 bytes
	CRC    uint32 `json:"crc"`    // running CRC-32 of the bytes after the header (up to Size)
}

// FwState is one module's firmware-management state.
type FwState struct {
	Banks     [2]FwBank `json:"banks"`     // A = 0, B = 1
	Running   int       `json:"running"`   // bank running now
	Committed int       `json:"committed"` // bank booted next
	// WriteMech is the 0x0041 write mechanism: 0x10 EPL only (what the modules
	// tested reported), 0x01 LPL only, 0x11 both.
	WriteMech byte        `json:"write_mech"`
	Download  *FwDownload `json:"download,omitempty"`
	// FailStep makes one step fail: "start", "write", "complete", "run",
	// "commit", or "boot" (the next HardReset falls back to the other bank).
	FailStep string `json:"fail_step,omitempty"`
	// StuckLowPower: after a local Run the module stays in low power until a
	// hard reset, which boots the committed bank (as some modules do on a
	// Spectrum switch under Cumulus, whose firmware does not power them up again).
	StuckLowPower bool `json:"stuck_low_power,omitempty"`
	// Counters, so tests can see what the host sent.
	Passwords int `json:"passwords,omitempty"`
	Blocks    int `json:"blocks,omitempty"`
	Aborts    int `json:"aborts,omitempty"`
}

// NewFwState returns a module running and having committed version v in bank A,
// with the same version in bank B, as modules ship.
func NewFwState(v [3]int) *FwState {
	return &FwState{
		Banks:     [2]FwBank{{Version: v, Present: true}, {Version: v, Present: true}},
		WriteMech: 0x10,
	}
}

// SetFirmware turns on firmware management for the module and its far end(s):
// version v in both banks, product ID pid written to page 0xF9 regs 128/129.
func (m *Module) SetFirmware(v [3]int, pid [2]int) {
	m.Firmware = NewFwState(v)
	m.RemoteFirmware = map[int]*FwState{}
	m.ProductID = pid
	p := m.upper(0xF9)
	p[0], p[1] = byte(pid[0]), byte(pid[1])
}

// remoteFw is the far-end firmware state reached through dport: on a breakout
// cable each far-end module has its own (two datapaths per module, as the event
// logs); otherwise one far end. It starts as a copy of the local state.
func (m *Module) remoteFw(dport int) *FwState {
	far := 0
	if m.Breakout > 1 {
		far = dport / 2
	}
	if m.RemoteFirmware == nil {
		m.RemoteFirmware = map[int]*FwState{}
	}
	if m.RemoteFirmware[far] == nil {
		s := *m.Firmware
		s.Download, s.Passwords, s.Blocks, s.Aborts = nil, 0, 0, 0
		m.RemoteFirmware[far] = &s
	}
	return m.RemoteFirmware[far]
}

// runFirmware serves the firmware-management commands when the module has
// firmware state. It reports whether the command was one of them, and the
// status to post (0 = success).
func (m *Module) runFirmware(cmdid int, v2 bool) (handled bool, status byte) {
	if m.Firmware == nil {
		return false, 0
	}
	blk := m.Read(lplPage, 128, 128) // the whole command block, for LPL data
	cmd := blk[:18]

	op, remote, dport, ok := fwDecode(cmdid, cmd, v2)
	if !ok {
		return false, 0
	}
	if op == cmdFwMgmtFeatures {
		m.postReply(m.Firmware.featuresReply())
		return true, 0
	}
	if op == cmdEnterPassword {
		m.Firmware.Passwords++
		m.postEmpty()
		return true, 0
	}
	fw := m.Firmware
	if remote {
		fw = m.remoteFw(dport)
	}
	m.postEmpty()
	return true, fw.step(m, op, remote, cmd, blk)
}

// fwDecode maps a CMDID to its local firmware opcode, the target, and (for far
// ends) the dport: 1.x carries it in the CMDID, 2.x as a payload byte.
func fwDecode(cmdid int, cmd []byte, v2 bool) (op int, remote bool, dport int, ok bool) {
	switch {
	case cmdid == cmdFwMgmtFeatures || cmdid == cmdEnterPassword:
		return cmdid, false, 0, true
	case cmdid >= cmdFwStart && cmdid <= cmdFwCommit:
		return cmdid, false, 0, true
	case v2 && cmdid >= 0x8031 && cmdid <= 0x8036:
		op := map[int]int{0x8031: cmdFwStart, 0x8032: cmdFwAbort, 0x8033: cmdFwWriteEPL,
			0x8034: cmdFwComplete, 0x8035: cmdFwRun, 0x8036: cmdFwCommit}[cmdid]
		switch op {
		case cmdFwStart, cmdFwWriteEPL:
			return op, true, int(cmd[12]), true // after the 4-byte size / address
		default:
			return op, true, int(cmd[8]), true // complete, run (byte 136), commit, abort
		}
	case !v2 && cmdid&0x8000 != 0 && cmdid&0x0FFF >= cmdFwStart && cmdid&0x0FFF <= cmdFwCommit && cmdid&0x0FFF != cmdFwAbort:
		return cmdid & 0x0FFF, true, (cmdid >> 12) & 0x7, true
	}
	return 0, false, 0, false
}

// step runs one firmware command against this module's (or far end's) state.
func (fw *FwState) step(m *Module, op int, remote bool, cmd, blk []byte) byte {
	fail := func(step string) bool { return fw.FailStep == step }
	switch op {
	case cmdFwStart:
		if fail("start") {
			return statusFailed
		}
		fw.Download = &FwDownload{Bank: 1 - fw.Running, Size: int(binary.BigEndian.Uint32(cmd[8:12]))}
		return 0
	case cmdFwAbort:
		fw.Download = nil
		fw.Aborts++
		return 0
	case cmdFwWriteEPL, cmdFwWriteLPL:
		if fw.Download == nil {
			return statusSequence
		}
		if fail("write") {
			return statusFailed
		}
		addr := int(binary.BigEndian.Uint32(cmd[8:12]))
		var data []byte
		if op == cmdFwWriteEPL {
			n := int(cmd[2])<<8 | int(cmd[3])
			for i := 0; i < n; i += 128 {
				data = append(data, m.upper(eplFirstPage + i/128)...)
			}
			data = data[:n]
		} else {
			n := int(cmd[4]) - 4 // CMD length minus the address
			if remote {
				return statusParam // no far-end LPL
			}
			data = append([]byte(nil), blk[12:12+n]...)
		}
		if addr != fw.Download.Next {
			return statusBlockAddrIncr
		}
		fw.Download.absorb(addr, data)
		fw.Blocks++
		return 0
	case cmdFwComplete:
		d := fw.Download
		if d == nil {
			return statusSequence
		}
		fw.Download = nil
		if fail("complete") {
			return statusCompleteErr
		}
		if d.Next < d.Size || len(d.Header) < fwHeaderSize {
			return statusCompleteErr
		}
		h := d.Header
		if crc32.ChecksumIEEE(h[:252]) != binary.LittleEndian.Uint32(h[252:]) ||
			d.CRC != binary.LittleEndian.Uint32(h[12:]) ||
			int(binary.LittleEndian.Uint32(h[8:])) != d.Size-fwHeaderSize {
			return statusImageCRC
		}
		if int(h[5]) != m.ProductID[0] || int(h[6]) != m.ProductID[1] {
			return statusSKU
		}
		fw.Banks[d.Bank] = FwBank{Version: [3]int{int(h[32]), int(h[33]), int(h[34])}, Present: true}
		return 0
	case cmdFwRun:
		if fail("run") {
			return statusFailed
		}
		switch mode := int(cmd[9]); mode {
		case 0: // reset to the inactive image
			if !fw.Banks[1-fw.Running].Present {
				return statusFailed
			}
			fw.Running = 1 - fw.Running
		case 2: // reset to the running image
		default: // hitless: not supported (0x0041 hitless = 0)
			return statusParam
		}
		if !remote {
			m.Lower[3] = moduleStateLowPwr
			m.ResetReads = resetReads
			if fw.StuckLowPower {
				m.ResetReads = 0 // stays in low power until HardReset
			}
		}
		return 0
	case cmdFwCommit:
		if fail("commit") {
			return statusCommitErr
		}
		fw.Committed = fw.Running
		return 0
	}
	return statusFailed
}

// absorb takes a block at addr: the header bytes, and the running CRC of the
// bytes after it up to the announced size (block padding is not part of the
// image).
func (d *FwDownload) absorb(addr int, data []byte) {
	for i, b := range data {
		pos := addr + i
		switch {
		case pos >= d.Size:
		case pos < fwHeaderSize:
			d.Header = append(d.Header, b)
		default:
			d.CRC = crc32.Update(d.CRC, crc32.IEEETable, []byte{b})
		}
	}
	d.Next = addr + len(data)
}

// featuresReply is the 0x0041 reply as modules answer it: password type
// 0, erased byte 0xFF, the write mechanism, no hitless restart, and maximum
// durations (ms) of 2000 start, 2000 abort, 5000 write, 3000 complete, 10000
// copy.
func (fw *FwState) featuresReply() []byte {
	r := make([]byte, 18)
	r[1], r[3], r[4], r[5] = 0x01, 0xFF, 0xFF, fw.WriteMech
	be := binary.BigEndian
	be.PutUint16(r[8:], 2000)
	be.PutUint16(r[10:], 2000)
	be.PutUint16(r[12:], 5000)
	be.PutUint16(r[14:], 3000)
	be.PutUint16(r[16:], 10000)
	return r
}

// infoReply is Get FW Info from the bank state: status flags (0x01/0x02 A
// running/committed, 0x10/0x20 B), the image bitmap, and each present bank's
// major, minor, build (16-bit) at offsets 2 (A) and 38 (B).
func (fw *FwState) infoReply() []byte {
	r := make([]byte, 78)
	r[0] = byte(0x01<<(4*fw.Running)) | byte(0x02<<(4*fw.Committed))
	for i, off := range [2]int{2, 38} {
		b := fw.Banks[i]
		if !b.Present {
			continue
		}
		r[1] |= 1 << i
		r[off], r[off+1] = byte(b.Version[0]), byte(b.Version[1])
		binary.BigEndian.PutUint16(r[off+2:], uint16(b.Version[2]))
	}
	return r
}

// firmwareInfo answers Get FW Info: from the bank state when the module has
// firmware management, else the engine's fixed reply.
func (e Engine) firmwareInfo(m *Module, remote bool, dport int) []byte {
	if m.Firmware == nil {
		return e.firmware()
	}
	if remote {
		return m.remoteFw(dport).infoReply()
	}
	return m.Firmware.infoReply()
}

// remoteCMISRead serves a far-end CMIS byte read (0x8020, operation 0): six
// reply bytes, then the data. The fake's far end shares this module's memory,
// so a far-end identity read returns the local identity, as a self-looped
// cable does.
func (m *Module) remoteCMISRead(cmd []byte) bool {
	if cmd[13] != 0 { // writes: not emulated
		return false
	}
	page, addr, n := int(cmd[10]), int(cmd[11]), int(cmd[12])
	if n <= 0 || n > 114 {
		return false
	}
	m.postReply(append(make([]byte, 6), m.Read(page, addr, n)...))
	return true
}

// HardReset is a host-driven module reset (sx_core's moduleN/reset): the
// module boots its committed bank and comes up ready; an open download is
// lost.
func (m *Module) HardReset() {
	if fw := m.Firmware; fw != nil {
		fw.Running = fw.Committed
		if fw.FailStep == "boot" {
			// The committed image does not come up: the module falls back to
			// the other bank, once.
			fw.Running = 1 - fw.Committed
			fw.FailStep = ""
		}
		fw.Download = nil
	}
	m.ResetReads = 0
	m.Lower[3] = moduleStateReady
	// Auto-shutdown is not kept across a reset, in either dialect.
	m.AutoShutdown = false
	m.Lower[asdControlReg] &^= 0x01
	m.Lower[41] = 0 // fault cause
}

// parseFirmwareOptions reads a cable spec's firmware suffixes: "@fw<a.b.c>"
// (turns firmware management on, both banks at that version), "@pid<maj.min>",
// "@lpl" (write mechanism EPL+LPL), "@fwfail<step>" and "@lpstuck" (stays in
// low power after Run until a hard reset).
func parseFirmwareOptions(spec string) (v [3]int, pid [2]int, lpl bool, fail string, stuck, on bool) {
	pid = [2]int{30, 31} // a 2xDR4 OSFP product ID, as real modules report it
	for _, f := range strings.Split(strings.TrimSpace(spec), "@")[1:] {
		switch {
		case f == "lpstuck":
			stuck = true
		case strings.HasPrefix(f, "fwfail"):
			fail = f[len("fwfail"):]
		case strings.HasPrefix(f, "fw"):
			if p := splitInts(f[2:], 3); p != nil {
				v, on = [3]int{p[0], p[1], p[2]}, true
			}
		case strings.HasPrefix(f, "pid"):
			if p := splitInts(f[3:], 2); p != nil {
				pid = [2]int{p[0], p[1]}
			}
		case f == "lpl":
			lpl = true
		}
	}
	return v, pid, lpl, fail, stuck, on
}

func splitInts(s string, n int) []int {
	parts := strings.Split(s, ".")
	if len(parts) != n {
		return nil
	}
	out := make([]int, n)
	for i, p := range parts {
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 {
			return nil
		}
		out[i] = v
	}
	return out
}
