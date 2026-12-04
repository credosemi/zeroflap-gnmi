package collector

// Firmware management over CDB: the CMIS download / run / commit sequence on the
// local module, and Credo's vendor variants that drive the same steps on a
// far-end module through the cable. Command layouts match the ones Credo's own
// firmware-update tools send, for both the v1 and v2 vendor command sets. The
// update sequence built on them is in firmware.go.
//
// Opcodes by target:
//
//	step            local    remote 1.x            remote 2.x
//	start download  0x0101   0x8101 | dport<<12    0x8031 (+dport)
//	abort download  0x0102   none                  0x8032 (+dport)
//	write LPL       0x0103   none                  none
//	write EPL       0x0104   0x8104 | dport<<12    0x8033 (+dport)
//	complete        0x0107   0x8107 | dport<<12    0x8034 (+dport)
//	run image       0x0109   0x8109 | dport<<12    0x8035 (dport in place of byte 136)
//	commit image    0x010A   0x810A | dport<<12    0x8036 (+dport)
//
// "+dport" is a trailing 1-byte payload after the command's own fields.

import (
	"context"
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"
	"time"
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

	// fwStatusTimeout bounds each firmware command's CDB status wait, as the
	// Credo library does (_cdb1StatusWait, 60 s): Start erases flash and
	// Complete validates the whole image.
	fwStatusTimeout = 60 * time.Second

	// EPL: a write block is staged in pages eplFirstPage (0xA0, moduleaccess.go)
	// onward, 128 bytes each, and the command names its length. fwBlockSize is
	// what the Credo tools send.
	eplPageSize   = 128
	eplMaxPages   = 16
	fwBlockSize   = eplPageSize * eplMaxPages // 2048
	lplMaxPayload = 120                       // LPL is regs 136..255
	lplAddrLen    = 4
	// LPLMaxData is the most image bytes one Write LPL command carries.
	lplMaxData = lplMaxPayload - lplAddrLen // 116
)

// fwRemote2x maps a local firmware opcode to its Credo telemetry 2.x remote
// form. Write LPL has none.
var fwRemote2x = map[int]int{
	cmdFwStart:    0x8031,
	cmdFwAbort:    0x8032,
	cmdFwWriteEPL: 0x8033,
	cmdFwComplete: 0x8034,
	cmdFwRun:      0x8035,
	cmdFwCommit:   0x8036,
}

// fwTarget is the module a firmware command addresses: the local module, or the
// far-end module reached through datapath dport.
type fwTarget struct {
	remote bool
	dport  int
}

func (t fwTarget) String() string {
	if t.remote {
		return fmt.Sprintf("remote dport %d", t.dport)
	}
	return "local"
}

// fwOpcode returns the CMDID for a local firmware opcode at target, and whether
// the dport rides as a trailing payload byte (2.x remote).
func (s *cdbSession) fwOpcode(local int, tgt fwTarget) (cmdid int, dportByte bool, err error) {
	if !tgt.remote {
		return local, false, nil
	}
	if tgt.dport < 0 || tgt.dport > 7 {
		return 0, false, fmt.Errorf("dport %d out of range 0-7", tgt.dport)
	}
	if s.v2() {
		id, ok := fwRemote2x[local]
		if !ok {
			return 0, false, fmt.Errorf("opcode 0x%04x has no remote form on telemetry 2.x", local)
		}
		return id, true, nil
	}
	switch local {
	case cmdFwAbort, cmdFwWriteLPL:
		return 0, false, fmt.Errorf("opcode 0x%04x has no remote form on telemetry 1.x", local)
	}
	return 0x8000 | local | tgt.dport<<12, false, nil
}

// fwCmd builds a command block (regs 128..) for cmdid with payload as its LPL.
// A command with no payload is the 6-byte header the Credo library sends.
// eplLen, when non-zero, goes in regs 130-131. The check-code covers the block
// as written, so it is computed last.
func fwCmd(cmdid int, payload []byte, eplLen int) []byte {
	n := 6
	if len(payload) > 0 {
		n = 8 + len(payload)
	}
	cmd := make([]byte, n)
	putCmdID(cmd, cmdid)
	cmd[2], cmd[3] = byte(eplLen>>8), byte(eplLen)
	cmd[4] = byte(len(payload))
	if len(payload) > 0 {
		copy(cmd[8:], payload)
	}
	cmd[5] = byte(chkcode(cmd, false))
	return cmd
}

// fwExchange runs one firmware command with the firmware status timeout.
func (s *cdbSession) fwExchange(ctx context.Context, cmd []byte, wantReply bool) ([]byte, error) {
	s.page = cdbLPLPage
	prev := s.statusTimeout
	s.statusTimeout = fwStatusTimeout
	defer func() { s.statusTimeout = prev }()
	return s.exchange(ctx, cmd, wantReply)
}

// fwBuild builds a firmware command: the opcode for tgt, the given fields, and
// the dport byte where the 2.x remote form takes one.
func (s *cdbSession) fwBuild(local int, tgt fwTarget, fields []byte, eplLen int) ([]byte, error) {
	id, dportByte, err := s.fwOpcode(local, tgt)
	if err != nil {
		return nil, err
	}
	payload := append([]byte(nil), fields...)
	if dportByte {
		payload = append(payload, byte(tgt.dport))
	}
	return fwCmd(id, payload, eplLen), nil
}

// fwSend builds and sends a firmware command (see fwBuild).
func (s *cdbSession) fwSend(ctx context.Context, local int, tgt fwTarget, fields []byte, eplLen int) error {
	cmd, err := s.fwBuild(local, tgt, fields, eplLen)
	if err != nil {
		return err
	}
	_, err = s.fwExchange(ctx, cmd, false)
	return err
}

// eplTransport is an optional capability: a transport that writes an EPL
// payload and runs the CDB command naming it as one indivisible conversation.
// The EOS cmisReg worker does, so a firmware block goes in one diag hold even
// though it refuses standalone writes. Transports without it get the EPL pages
// as plain writes before the command (fwWriteEPL).
type eplTransport interface {
	eplCommand(ctx context.Context, module, eplPage int, epl []byte, page, offset int, cmd []byte, win cdbWindows) (status, block []byte, err error)
}

func be32(v int) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, uint32(v))
	return b
}

// fwEnterPassword sends CDB Enter Password (0x0001), always to the local module
// (it unlocks the local CDB, which forwards remote commands).
func (s *cdbSession) fwEnterPassword(ctx context.Context, password uint32) error {
	_, err := s.fwExchange(ctx, fwCmd(cmdEnterPassword, be32(int(password)), 0), false)
	return err
}

// fwStart sends Start Firmware Download with the image size in bytes.
func (s *cdbSession) fwStart(ctx context.Context, tgt fwTarget, size int) error {
	return s.fwSend(ctx, cmdFwStart, tgt, be32(size), 0)
}

// fwAbort sends Abort Firmware Download.
func (s *cdbSession) fwAbort(ctx context.Context, tgt fwTarget) error {
	return s.fwSend(ctx, cmdFwAbort, tgt, nil, 0)
}

// fwWriteEPL stages block in the EPL pages (0xA0 on, one 128-byte page each)
// and sends Write Firmware Block EPL for image offset addr. maxWrite caps the
// bytes per register write (the module's advertised TWI write size, page 1
// reg 164); 0 means a whole page per write. On an eplTransport the pages and
// the command go as one conversation; otherwise the pages are plain register
// writes, which transports that refuse those (the SONiC worker) cannot do.
func (s *cdbSession) fwWriteEPL(ctx context.Context, tgt fwTarget, addr int, block []byte, maxWrite int) error {
	if len(block) == 0 || len(block) > fwBlockSize {
		return fmt.Errorf("EPL block of %d bytes (want 1-%d)", len(block), fwBlockSize)
	}
	if et, ok := s.t.(eplTransport); ok {
		cmd, err := s.fwBuild(cmdFwWriteEPL, tgt, be32(addr), len(block))
		if err != nil {
			return err
		}
		s.page = cdbLPLPage
		win := cdbWindows{statOff: cdbStatOff, statN: cdbStatN, blkOff: cdbBlkOff, blkN: cdbBlkN}
		st, blk, err := et.eplCommand(ctx, s.module, eplFirstPage, block, s.page, 128, cmd, win)
		if err != nil {
			return err
		}
		return s.fwJudge(ctx, cmd, st, blk)
	}
	if maxWrite <= 0 || maxWrite > eplPageSize {
		maxWrite = eplPageSize
	}
	for off := 0; off < len(block); off += eplPageSize {
		page := eplFirstPage + off/eplPageSize
		chunk := block[off:min(off+eplPageSize, len(block))]
		for w := 0; w < len(chunk); w += maxWrite {
			if err := s.t.write(ctx, s.module, page, 128+w, chunk[w:min(w+maxWrite, len(chunk))]); err != nil {
				return err
			}
		}
	}
	return s.fwSend(ctx, cmdFwWriteEPL, tgt, be32(addr), len(block))
}

// fwJudge judges a no-reply command run as one transport conversation (status
// byte and reply block back), as exchange does for a cdbTransport: still in
// progress falls back to polling the status with the firmware timeout; a
// failed status is a cdbError naming it; a changed CMDID means another tenant
// drove the CDB in between.
func (s *cdbSession) fwJudge(ctx context.Context, cmd, st, blk []byte) error {
	status := int(st[0])
	if status&cdbCIP != 0 {
		prev := s.statusTimeout
		s.statusTimeout = fwStatusTimeout
		var err error
		status, err = s.statusWait(ctx)
		s.statusTimeout = prev
		if err != nil {
			return err
		}
		if status != cdbSuccess {
			return &cdbError{fmt.Sprintf("CDB status 0x%02x", status)}
		}
		return nil
	}
	if status != cdbSuccess {
		return &cdbError{fmt.Sprintf("CDB status 0x%02x", status)}
	}
	if len(blk) >= 2 && (blk[0] != cmd[0] || blk[1] != cmd[1]) {
		return &cdbError{fmt.Sprintf("CMDID changed under us: wrote 0x%02x%02x, read 0x%02x%02x", cmd[0], cmd[1], blk[0], blk[1])}
	}
	return nil
}

// fwWriteLPL sends Write Firmware Block LPL (0x0103, local only) carrying up to
// lplMaxData image bytes at offset addr.
func (s *cdbSession) fwWriteLPL(ctx context.Context, addr int, data []byte) error {
	if len(data) == 0 || len(data) > lplMaxData {
		return fmt.Errorf("LPL block of %d bytes (want 1-%d)", len(data), lplMaxData)
	}
	return s.fwSend(ctx, cmdFwWriteLPL, fwTarget{}, append(be32(addr), data...), 0)
}

// fwComplete sends Complete Firmware Download; the module validates the image.
func (s *cdbSession) fwComplete(ctx context.Context, tgt fwTarget) error {
	return s.fwSend(ctx, cmdFwComplete, tgt, nil, 0)
}

// fwRun sends Run Firmware Image. mode is the CMIS reset mode (0 = reset to the
// inactive image, 1 = hitless to the inactive image, 2/3 the same for the
// running image) and delayMs the delay before the reset. On 2.x remote the
// dport replaces byte 136 (reserved in the local form) rather than trailing.
//
// When skipPoll is set the status is not waited for: the module resets under
// the command, so a status poll can time out or read a stale value. The Credo
// scripts skip it for modes 0 and 2 with a short delay; the caller then judges
// the outcome from module state and Get FW Info.
func (s *cdbSession) fwRun(ctx context.Context, tgt fwTarget, mode, delayMs int, skipPoll bool) error {
	id, dportByte, err := s.fwOpcode(cmdFwRun, tgt)
	if err != nil {
		return err
	}
	b136 := byte(0)
	if dportByte {
		b136 = byte(tgt.dport)
	}
	cmd := fwCmd(id, []byte{b136, byte(mode), byte(delayMs >> 8), byte(delayMs)}, 0)
	if !skipPoll {
		_, err = s.fwExchange(ctx, cmd, false)
		return err
	}
	s.page = cdbLPLPage
	if ct, ok := s.t.(cdbTransport); ok && ct.supportsCDB() {
		// One conversation. Its status is whatever the module managed before the
		// reset, so success is not required; but a completed failure status
		// (bit 6, not busy) means the module refused and never reset.
		win := cdbWindows{statOff: cdbStatOff, statN: cdbStatN, blkOff: cdbBlkOff, blkN: cdbBlkN}
		st, _, err := ct.cdbCommand(ctx, s.module, s.page, 128, cmd, win)
		if err == nil && len(st) == 1 && st[0]&0x80 == 0 && st[0]&0x40 != 0 {
			return &cdbError{fmt.Sprintf("CDB status 0x%02x", st[0])}
		}
		return err
	}
	return s.write(ctx, 128, cmd)
}

// fwCommit sends Commit Firmware Image: the running image becomes the boot image.
func (s *cdbSession) fwCommit(ctx context.Context, tgt fwTarget) error {
	return s.fwSend(ctx, cmdFwCommit, tgt, nil, 0)
}

// fwMgmtFeatures is the Get Firmware Management Features (0x0041) reply.
type fwMgmtFeatures struct {
	PasswordType   int `json:"password_type"`
	Advertise      int `json:"advertise"`       // copy / abort / full-image readback support bits
	StartPayload   int `json:"start_payload"`   // bytes of image header Start Download accepts
	ErasedByte     int `json:"erased_byte"`     // the byte value of erased flash
	ReadWriteExt   int `json:"read_write_ext"`  // LPL read/write length extension (reg 140)
	WriteMechanism int `json:"write_mechanism"` // 0x01 LPL only, 0x10 EPL only, 0x11 both, 0x00 none
	ReadMechanism  int `json:"read_mechanism"`
	Hitless        int `json:"hitless"` // non-zero: Run Image hitless restart supported
	MaxStartMs     int `json:"max_start_ms"`
	MaxAbortMs     int `json:"max_abort_ms"`
	MaxWriteMs     int `json:"max_write_ms"`
	MaxCompleteMs  int `json:"max_complete_ms"`
	MaxCopyMs      int `json:"max_copy_ms"`
}

// SupportsLPL / SupportsEPL decode the write mechanism (CMIS 0x0041 reg 141),
// which CMIS encodes as nibbles: 0x01 LPL, 0x10 EPL, 0x11 both. Modules tested
// on Cumulus reported 0x10 (EPL only).
func (f fwMgmtFeatures) SupportsLPL() bool { return f.WriteMechanism&0x01 != 0 }
func (f fwMgmtFeatures) SupportsEPL() bool { return f.WriteMechanism&0x10 != 0 }

// fwGetMgmtFeatures reads Get Firmware Management Features from the local module.
func (s *cdbSession) fwGetMgmtFeatures(ctx context.Context) (*fwMgmtFeatures, error) {
	rlp, err := s.fwExchange(ctx, fwCmd(cmdFwMgmtFeatures, nil, 0), true)
	if err != nil {
		return nil, err
	}
	return decodeFwMgmtFeatures(rlp)
}

// decodeFwMgmtFeatures decodes the 0x0041 RLP (reg 136 onward), as CDB.py's
// CDB_fw_mgnt_features does.
func decodeFwMgmtFeatures(rlp []byte) (*fwMgmtFeatures, error) {
	if len(rlp) < 18 {
		return nil, &cdbError{fmt.Sprintf("short firmware features RLP (%d bytes)", len(rlp))}
	}
	u16 := func(i int) int { return int(binary.BigEndian.Uint16(rlp[i:])) }
	return &fwMgmtFeatures{
		PasswordType:   int(rlp[0]),
		Advertise:      int(rlp[1]),
		StartPayload:   int(rlp[2]),
		ErasedByte:     int(rlp[3]),
		ReadWriteExt:   int(rlp[4]),
		WriteMechanism: int(rlp[5]),
		ReadMechanism:  int(rlp[6]),
		Hitless:        int(rlp[7]),
		MaxStartMs:     u16(8),
		MaxAbortMs:     u16(10),
		MaxWriteMs:     u16(12),
		MaxCompleteMs:  u16(14),
		MaxCopyMs:      u16(16),
	}, nil
}

// cdbStatusOf extracts the CDB status byte from an exchange error ("CDB status
// 0xNN"), for reporting firmware failures by code.
func cdbStatusOf(err error) (int, bool) {
	e, ok := err.(*cdbError)
	if !ok {
		return 0, false
	}
	hex, ok := strings.CutPrefix(e.msg, "CDB status 0x")
	if !ok {
		return 0, false
	}
	v, perr := strconv.ParseUint(hex, 16, 8)
	if perr != nil {
		return 0, false
	}
	return int(v), true
}

// fwStatusText names the firmware-management CDB failure codes Credo modules
// report, plus the generic CMIS ones.
var fwStatusText = map[int]string{
	0x40: "failed, no specific failure",
	0x41: "CMDID unknown",
	0x42: "parameter range error or not supported",
	0x43: "previous command not properly aborted",
	0x44: "command checking timed out",
	0x45: "CdbChkCode error",
	0x46: "password error",
	0x71: "firmware start abort",
	0x72: "firmware meta CRC error",
	0x73: "firmware image CRC error",
	0x74: "firmware complete error",
	0x75: "firmware commit error",
	0x76: "illegal update sequence",
	0x77: "firmware image size out of boundary",
	0x79: "SKU check fail",
	0x7A: "block address is not aligned",
	0x7B: "firmware image corrupted",
	0x7C: "invalid block address increment",
}

// fwErrorText describes a firmware command error, naming the CDB status code
// when there is one.
func fwErrorText(err error) string {
	if err == nil {
		return ""
	}
	if st, ok := cdbStatusOf(err); ok {
		if name, ok := fwStatusText[st]; ok {
			return fmt.Sprintf("CDB status 0x%02x (%s)", st, name)
		}
	}
	return err.Error()
}
