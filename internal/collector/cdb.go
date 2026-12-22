package collector

import (
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"math/rand"
	"time"

	"github.com/credosemi/zf-gnmi/internal/model"
)

const (
	cdbSuccess  = 0x01
	cdbLPLPage  = 0x9F // standard CMIS CDB command/reply page (spec-fixed, not custom)
	rlpMinLen   = 112  // smallest telemetry 0.8 reply the decoder needs
	rlpMinLenV2 = 120  // telemetry 1.0 reply: the FEC bins run to reg 255

	// Credo telemetry CMDIDs per dialect. The 1.0 set renumbers them; 0x8000 on a
	// 1.0 module is the capability advertisement, not a telemetry read.
	cmdTelemetryV1    = 0x8000
	cmdTelemetryV2    = 0x8001
	cmdResetCounterV1 = 0x8001
	cmdResetCounterV2 = 0x8002
	// Telemetry counter mask: which counters the rating score leaves out. 1.0
	// moved it to 0x8003, since its 0x8002 is the counter reset.
	cmdCounterMaskV1  = 0x8002
	cmdCounterMaskV2  = 0x8003
	cmdRemoteFwInfoV2 = 0x8030
	cmdEventLog       = 0x8010 // event-log read/wipe; the same in both dialects
	cmdSyncTimeV1     = 0x8011 // event-log sync time, per (target, dport); removed in 1.0
	cmdSetTimeV2      = 0x0006 // SET_MODULE_TIME: local only, or local + all remotes

	// SET_MODULE_TIME targets.
	setTimeLocal     = 0x00
	setTimeAllRemote = 0x01

	elogEntrySize    = 18                 // revision-1 event-log record (2-byte uid + 16-byte entry)
	elogEntrySizeV2  = 32                 // revision-2 record (2-byte uid + 30-byte entry)
	elogEmptyEpoch   = 0xFFFFFFFF         // revision-1 epoch marking an unused slot
	elogEmptyEpochNs = 0xFFFFFFFFFFFFFFFF // revision-2 ns timestamp marking an unused slot
	// elogMaxBatchV2 is the most revision-2 records one reply can carry: 3x32+1
	// bytes fits the 120-byte RLP, 4 does not.
	elogMaxBatchV2 = 3
)

// cdbError marks a CDB transaction that returned a bad status or failed reply
// validation (retryable).
type cdbError struct{ msg string }

func (e *cdbError) Error() string { return e.msg }

// cdbSession is one Credo CDB conversation with a single module. Page selection
// is carried per MCIA op, so we only track the intended page and never physically
// write byte 127.
type cdbSession struct {
	t      registerTransport
	module int
	page   int // offsets < 128 are lower memory (page 0); >= 128 use this page
	// dialect selects the Credo telemetry command set and reply layouts
	// (dialectV1 / dialectV2) and elogRev the event-log entry format. They come
	// from the local module and apply to remote-target commands too.
	dialect int
	elogRev int
	// statusTimeout bounds statusWait; zero means cdbStatusTimeout. Firmware
	// management commands raise it (flash erase and image validation are slow).
	statusTimeout time.Duration
}

// newCDBSession opens a session that speaks telemetry 0.8 with revision-1 event
// logs. Collector code uses newModuleSession, which picks the module's dialect.
func newCDBSession(t registerTransport, module int) *cdbSession {
	return &cdbSession{t: t, module: module, dialect: dialectV1, elogRev: 1}
}

// newModuleSession opens a session in the dialect the module's characterization
// reported (telemetry version and event-log revision). Callers only open sessions
// on ready() modules, and ready() excludes unsupported versions, so the 0.8
// default below is never used to talk to a module of unknown dialect.
func newModuleSession(t registerTransport, module int, info cableInfo) *cdbSession {
	s := newCDBSession(t, module)
	if d := info.dialect(); d != dialectUnsupported {
		s.dialect = d
	}
	s.elogRev = info.elogRev
	return s
}

// putCmdID writes a 16-bit CDB command id into the first two bytes of a command
// block (regs 128-129), big-endian.
func putCmdID(cmd []byte, id int) {
	cmd[0], cmd[1] = byte(id>>8), byte(id)
}

// v2 reports whether the session speaks the Credo telemetry 1.0 command set.
func (s *cdbSession) v2() bool { return s.dialect == dialectV2 }

// eventBatch clamps a requested event-log batch size to what one reply can hold
// for the module's event-log revision (revision-2 records are 32 bytes).
func (s *cdbSession) eventBatch(n int) int {
	if s.elogRev == 2 && n > elogMaxBatchV2 {
		return elogMaxBatchV2
	}
	return n
}

func (s *cdbSession) read(ctx context.Context, offset, length int) ([]byte, error) {
	page := s.page
	if offset < 128 {
		page = 0
	}
	return s.t.read(ctx, s.module, page, offset, length)
}

func (s *cdbSession) write(ctx context.Context, offset int, data []byte) error {
	if offset < 128 {
		// Lower-memory writes in the telemetry path are page selects only.
		if offset <= 127 && 127 < offset+len(data) {
			s.page = int(data[127-offset])
		}
		return nil
	}
	return s.t.write(ctx, s.module, s.page, offset, data)
}

func chkcode(payload []byte, noData bool) int {
	if noData {
		return 0
	}
	sum := 0
	for _, b := range payload {
		sum += int(b)
	}
	return (^sum) & 0xFF
}

// cdbWindows describes the two reads a cdbTransport performs after the
// command write: the status registers and the reply block.
type cdbWindows struct {
	statOff, statN int
	blkOff, blkN   int
}

// cdbTransport is an optional capability: a transport that can run a whole
// CDB conversation (page select, command write, status read, block read) as
// one indivisible device request. The EOS cmisReg and SONiC transports do; the
// generic read/write transports don't and take the multi-op path in exchange.
type cdbTransport interface {
	supportsCDB() bool
	cdbCommand(ctx context.Context, module, page, offset int, cmd []byte, win cdbWindows) (status, block []byte, err error)
}

// CDB completion is judged on the command status byte alone (reg 37: bit 7 =
// command in progress, low 7 bits = status), as Credo's own CDB library
// does. The CMIS block-complete flag (reg 8
// bit 6) is deliberately not read: lower-page regs 8+ are latched module flags
// that clear on read, so polling them erases flags the platform's own
// monitoring relies on, and a flag another reader cleared first (XcvrAgent's
// monitor reads regs 8-9 every cycle) is never seen, leaving the wait to run
// out its full timeout for commands that had succeeded.
const (
	cdbStatusReg = 37
	cdbCIP       = 0x80 // reg 37 bit 7: command in progress

	cdbStatOff = cdbStatusReg // status window: reg 37 only
	cdbStatN   = 1            //
	cdbBlkOff  = 128          // reply window: whole CDB block, regs 128..255
	cdbBlkN    = 128          //

	// cdbStatusTimeout is statusWait's default bound for one command.
	cdbStatusTimeout = 10 * time.Second
)

// exchange runs one CDB command: writes the command block at reg 128, waits for
// completion, and returns the validated RLP. Commands with no reply payload
// (wantReply false) are judged on the CDB status alone.
//
// On a cdbTransport the write, the status read and the block read are one
// device request; the module usually finishes inside the transport's post-write
// delay, so the status comes back complete and no polling is needed. If it is
// still in progress, or on any other transport, the generic write/poll/read
// path runs instead.
func (s *cdbSession) exchange(ctx context.Context, cmd []byte, wantReply bool) ([]byte, error) {
	if ct, ok := s.t.(cdbTransport); ok && ct.supportsCDB() {
		win := cdbWindows{statOff: cdbStatOff, statN: cdbStatN, blkOff: cdbBlkOff, blkN: cdbBlkN}
		st, blk, err := ct.cdbCommand(ctx, s.module, s.page, 128, cmd, win)
		if err != nil {
			return nil, err
		}
		if st[0]&cdbCIP == 0 {
			if int(st[0]) != cdbSuccess {
				return nil, &cdbError{fmt.Sprintf("CDB status 0x%02x", st[0])}
			}
			if !wantReply {
				// The block came back anyway; the CMDID check is free.
				if blk[0] != cmd[0] || blk[1] != cmd[1] {
					return nil, &cdbError{fmt.Sprintf("CMDID changed under us: wrote 0x%02x%02x, read 0x%02x%02x", cmd[0], cmd[1], blk[0], blk[1])}
				}
				return nil, nil
			}
			return s.validateReply(cmd, blk)
		}
		// Still in progress after the delay: fall through to polling.
	} else if err := s.write(ctx, 128, cmd); err != nil {
		return nil, err
	}
	status, err := s.statusWait(ctx)
	if err != nil {
		return nil, err
	}
	if status != cdbSuccess {
		return nil, &cdbError{fmt.Sprintf("CDB status 0x%02x", status)}
	}
	if !wantReply {
		return nil, nil
	}
	return s.readReply(ctx, cmd)
}

// statusWait waits for the CDB command just written to finish and returns its
// status (reg 37), polling until the command-in-progress bit clears (see the
// cdbStatusReg comment). The short settle before the first poll covers the
// window where reg 37 may still hold the previous command's status.
func (s *cdbSession) statusWait(ctx context.Context) (int, error) {
	const settle = 5 * time.Millisecond
	timeout := s.statusTimeout
	if timeout <= 0 {
		timeout = cdbStatusTimeout
	}
	if !sleepCtx(ctx, settle) {
		return 0, ctx.Err()
	}
	t0 := time.Now()
	polls := 0
	for {
		polls++
		b, err := s.read(ctx, cdbStatusReg, cdbStatN)
		if err != nil {
			return 0, err
		}
		if len(b) < 1 {
			return 0, &transportError{"short CDB status read"}
		}
		if b[0]&cdbCIP == 0 || time.Since(t0) > timeout {
			slog.Default().Debug("statusWait", "module", s.module, "status", fmt.Sprintf("0x%02x", b[0]),
				"polls", polls, "elapsed", time.Since(t0).Round(time.Millisecond))
			return int(b[0]), nil
		}
		if !sleepCtx(ctx, 50*time.Millisecond) {
			return 0, ctx.Err()
		}
	}
}

func (s *cdbSession) telemetryOnce(ctx context.Context, remote, media bool, dport int) (*model.Telemetry, error) {
	s.page = cdbLPLPage
	cmd := make([]byte, 11)
	cmdid := cmdTelemetryV1
	if s.v2() {
		cmdid = cmdTelemetryV2 // same payload in both dialects
	}
	putCmdID(cmd, cmdid)
	cmd[4] = 0x03 // CMD length
	if remote {
		cmd[8] = 0x01
	}
	if media {
		cmd[9] = 0x01
	}
	cmd[10] = byte(dport & 0xFF)
	cmd[5] = byte(chkcode(cmd, false)) // command check-code

	// The whole command block (CMDID + payload + check-code, regs 128..138) goes
	// out in a single I2C transaction; the CDB engine latches on the CMDID
	// arriving in the same burst, saving a device op versus the classic
	// payload-then-trigger split.
	rlp, err := s.exchange(ctx, cmd, true)
	if err != nil {
		return nil, err
	}
	minLen, decode := rlpMinLen, decodeTelemetry
	if s.v2() {
		minLen, decode = rlpMinLenV2, decodeTelemetryV2
	}
	if len(rlp) < minLen {
		return nil, &cdbError{fmt.Sprintf("short RLP (%d bytes)", len(rlp))}
	}
	tel := decode(rlp, remote, media, dport)
	tel.TelemetryVersion = s.dialect // dialectV1 = 1 (telemetry 0.8), dialectV2 = 2 (telemetry 1.0)
	return tel, nil
}

// readReply pulls the whole CDB block (regs 128..255: command, reply header
// and RLP) in one op and validates it via validateReply.
func (s *cdbSession) readReply(ctx context.Context, cmd []byte) ([]byte, error) {
	buf, err := s.read(ctx, cdbBlkOff, cdbBlkN)
	if err != nil {
		return nil, err
	}
	return s.validateReply(cmd, buf)
}

// validateReply checks a CDB block image (regs 128..255) and returns its RLP.
// The command's CMDID at regs 128/129 must still be the one we wrote: on EOS
// the module is shared with XcvrAgent's own CDB manager, and a different CMDID
// means another tenant drove a command between our write and this read, so the
// reply is not ours even if its check-code is self-consistent. The RLP
// check-code is verified too.
func (s *cdbSession) validateReply(cmd, buf []byte) ([]byte, error) {
	const maxRLP = cdbBlkN - 8 // RLP occupies reg 136..255
	if buf[0] != cmd[0] || buf[1] != cmd[1] {
		return nil, &cdbError{fmt.Sprintf("CMDID changed under us: wrote 0x%02x%02x, read 0x%02x%02x", cmd[0], cmd[1], buf[0], buf[1])}
	}
	rlplen := int(buf[6])
	rlpChk := int(buf[7])
	if rlplen > maxRLP {
		return nil, &cdbError{fmt.Sprintf("RLP too long (%d bytes)", rlplen)}
	}
	var rlp []byte
	if rlplen > 0 {
		rlp = buf[8 : 8+rlplen]
	}
	if chkcode(rlp, rlplen == 0) != rlpChk {
		return nil, &cdbError{"RLP check-code mismatch"}
	}
	return rlp, nil
}

// fwInfoOnce issues Credo CDB Get FW Info for one module and decodes the firmware
// image status reply. Local is 0x0100 in both dialects, with no payload (command
// block regs 128..133); local reads ignore dport, since the local module has a
// single firmware image set. Remote is 0x8100|dport<<12 on 0.8 (the datapath rides
// in the CMDID) and 0x8030 on 1.0 (the datapath is a 1-byte payload at reg 136).
// The reply layout is the same either way.
func (s *cdbSession) fwInfoOnce(ctx context.Context, remote bool, dport int) (*model.FirmwareInfo, error) {
	s.page = cdbLPLPage
	cmdid := 0x0100
	cmd := make([]byte, 6) // the local command has no payload: CMD length (reg 132) stays 0
	switch {
	case remote && s.v2():
		// 1.0 moves the remote variant to 0x8030 with the datapath as a 1-byte payload.
		cmdid = cmdRemoteFwInfoV2
		cmd = make([]byte, 9)
		cmd[4] = 0x01
		cmd[8] = byte(dport & 0xFF)
	case remote:
		cmdid = 0x8100 | (dport << 12) // 0.8 remote variant carries the datapath in the CMDID
	}
	putCmdID(cmd, cmdid)
	cmd[5] = byte(chkcode(cmd, false)) // command check-code (reg 133)

	rlp, err := s.exchange(ctx, cmd, true)
	if err != nil {
		return nil, err
	}
	return decodeFirmware(rlp)
}

// firmwareInfo retries fwInfoOnce up to attempts times with the same backoff
// policy as telemetry.
func (s *cdbSession) firmwareInfo(ctx context.Context, remote bool, dport, attempts int) (*model.FirmwareInfo, error) {
	var last error
	for i := 0; i < attempts; i++ {
		fw, err := s.fwInfoOnce(ctx, remote, dport)
		if err == nil {
			return fw, nil
		}
		last = err
		backoff := time.Duration(50*(i+1))*time.Millisecond + time.Duration(rand.Float64()*float64(50*time.Millisecond))
		if !sleepCtx(ctx, backoff) {
			return nil, ctx.Err()
		}
	}
	if last == nil {
		last = &cdbError{"get firmware info failed"}
	}
	return nil, last
}

// decodeFirmware decodes a Get FW Info RLP: byte 0 is the firmware-status flag
// byte, byte 1 the image-information bitmap (bit i set = image i present), then a
// 4-byte revision block per image (major, minor, build[big-endian uint16]) at
// RLP offsets 2 (A), 38 (B) and 74 (Boot) — regs 138/174/210 minus the reg-136
// RLP base. Absent images are left blank.
func decodeFirmware(rlp []byte) (*model.FirmwareInfo, error) {
	if len(rlp) < 2 {
		return nil, &cdbError{fmt.Sprintf("short firmware RLP (%d bytes)", len(rlp))}
	}
	fw := &model.FirmwareInfo{StatusFlags: int(rlp[0])}
	info := rlp[1]
	images := []struct {
		bit int
		off int
		dst *string
	}{
		{0, 2, &fw.ImageA},
		{1, 38, &fw.ImageB},
		{2, 74, &fw.ImageBoot},
	}
	for _, im := range images {
		if info&(1<<im.bit) == 0 || im.off+4 > len(rlp) {
			continue
		}
		build := int(rlp[im.off+2])<<8 | int(rlp[im.off+3])
		*im.dst = fmt.Sprintf("%d.%d.%d", rlp[im.off], rlp[im.off+1], build)
	}
	fw.Operational = fwRole(fw, 0x01, 0x10)
	fw.Administrative = fwRole(fw, 0x02, 0x20)
	return fw, nil
}

// fwRole resolves which of the A/B pair holds one role (operational or
// administrative) from the status flags: aBit/bBit are the flag bits for that
// role on image A/B. When neither flag is set but the module carries a single
// image, that image is reported rather than unknown; when both claim the role
// (malformed) image A wins.
func fwRole(fw *model.FirmwareInfo, aBit, bBit int) string {
	a := fw.StatusFlags&aBit != 0 && fw.ImageA != ""
	b := fw.StatusFlags&bBit != 0 && fw.ImageB != ""
	switch {
	case a:
		return "a"
	case b:
		return "b"
	case fw.ImageA != "" && fw.ImageB == "":
		return "a"
	case fw.ImageB != "" && fw.ImageA == "":
		return "b"
	default:
		return ""
	}
}

// resetCounterOnce issues Credo CDB command 0x8001 (reset telemetry counters)
// for one link. The wire layout matches telemetryOnce; there is no reply
// payload to decode, so success is determined solely by the CDB status.
func (s *cdbSession) resetCounterOnce(ctx context.Context, remote, media bool, dport int) error {
	s.page = cdbLPLPage
	cmd := make([]byte, 11)
	// On a 1.0 module 0x8001 is a telemetry read, which would "succeed" without
	// clearing anything, so the dialect decides the CMDID.
	cmdid := cmdResetCounterV1
	if s.v2() {
		cmdid = cmdResetCounterV2
	}
	putCmdID(cmd, cmdid)
	cmd[4] = 0x03 // CMD length
	if remote {
		cmd[8] = 0x01
	}
	if media {
		cmd[9] = 0x01
	}
	cmd[10] = byte(dport & 0xFF)
	cmd[5] = byte(chkcode(cmd, false)) // command check-code

	// One MCIA burst writes the whole command block; the CDB engine latches on
	// the CMDID arriving with the payload (see telemetryOnce).
	_, err := s.exchange(ctx, cmd, false)
	return err
}

// resetCounter retries resetCounterOnce up to attempts times, mirroring the
// backoff policy of telemetry.
func (s *cdbSession) resetCounter(ctx context.Context, remote, media bool, dport, attempts int) error {
	var last error
	for i := 0; i < attempts; i++ {
		if err := s.resetCounterOnce(ctx, remote, media, dport); err == nil {
			return nil
		} else {
			last = err
		}
		backoff := time.Duration(50*(i+1))*time.Millisecond + time.Duration(rand.Float64()*float64(50*time.Millisecond))
		if !sleepCtx(ctx, backoff) {
			return ctx.Err()
		}
	}
	if last == nil {
		last = &cdbError{"reset telemetry counter failed"}
	}
	return last
}

// Rating-score mask values (the counter-mask payload): bit 0 is the link-down
// counter and bit 1 the FEC bin counter, a set bit leaving that counter out of
// the rating score. The mask enabled counts both; disabled, the module default,
// leaves both out.
const (
	ratingMaskEnabled  = 0x00
	ratingMaskDisabled = 0x03
)

// counterMaskOnce issues the Credo telemetry counter-mask CDB command (0x8002
// on 0.8, 0x8003 on 1.0) for one (target, dport). The layout is
// resetCounterOnce's with a fourth payload byte: target, a reserved 0, the
// datapath, then the mask.
func (s *cdbSession) counterMaskOnce(ctx context.Context, remote bool, dport int, mask byte) error {
	s.page = cdbLPLPage
	cmd := make([]byte, 12)
	cmdid := cmdCounterMaskV1
	if s.v2() {
		cmdid = cmdCounterMaskV2
	}
	putCmdID(cmd, cmdid)
	cmd[4] = 0x04 // CMD length
	if remote {
		cmd[8] = 0x01
	}
	cmd[10] = byte(dport & 0xFF)
	cmd[11] = mask
	cmd[5] = byte(chkcode(cmd, false)) // command check-code
	_, err := s.exchange(ctx, cmd, false)
	return err
}

// counterMask retries counterMaskOnce up to attempts times, with resetCounter's
// backoff.
func (s *cdbSession) counterMask(ctx context.Context, remote bool, dport int, mask byte, attempts int) error {
	var last error
	for i := 0; i < attempts; i++ {
		if err := s.counterMaskOnce(ctx, remote, dport, mask); err == nil {
			return nil
		} else {
			last = err
		}
		backoff := time.Duration(50*(i+1))*time.Millisecond + time.Duration(rand.Float64()*float64(50*time.Millisecond))
		if !sleepCtx(ctx, backoff) {
			return ctx.Err()
		}
	}
	if last == nil {
		last = &cdbError{"telemetry counter mask failed"}
	}
	return last
}

// eventLogOnce issues Credo CDB command 0x8010 option 0 (read event log from
// flash) for one link, returning the entries the module reports after
// lastReadID. lastReadID = -1 reads from the oldest entry. Event logs are per
// (target, dport); there is no side selector in this command.
func (s *cdbSession) eventLogOnce(ctx context.Context, remote bool, dport, lastReadID, count int) ([]model.EventLogEntry, error) {
	s.page = cdbLPLPage
	cmd := make([]byte, 16)
	putCmdID(cmd, cmdEventLog)
	cmd[4] = byte(len(cmd) - 8) // CMD length
	// option 0 payload: last_read_id (big-endian), count, option, target, dport.
	cmd[8] = byte(lastReadID >> 24)
	cmd[9] = byte(lastReadID >> 16)
	cmd[10] = byte(lastReadID >> 8)
	cmd[11] = byte(lastReadID)
	cmd[12] = byte(count)
	cmd[13] = 0x00 // option 0 = read from flash
	if remote {
		cmd[14] = 0x01
	}
	cmd[15] = byte(dport & 0xFF)
	cmd[5] = byte(chkcode(cmd, false)) // command check-code

	// One MCIA burst writes the whole command block (see telemetryOnce).
	rpl, err := s.exchange(ctx, cmd, true)
	if err != nil {
		return nil, err
	}
	return decodeEventLog(rpl, s.elogRev, s.v2()), nil
}

// eventLog retries eventLogOnce up to attempts times, mirroring telemetry's
// backoff policy.
func (s *cdbSession) eventLog(ctx context.Context, remote bool, dport, lastReadID, count, attempts int) ([]model.EventLogEntry, error) {
	var last error
	for i := 0; i < attempts; i++ {
		entries, err := s.eventLogOnce(ctx, remote, dport, lastReadID, count)
		if err == nil {
			return entries, nil
		}
		last = err
		backoff := time.Duration(50*(i+1))*time.Millisecond + time.Duration(rand.Float64()*float64(50*time.Millisecond))
		if !sleepCtx(ctx, backoff) {
			return nil, ctx.Err()
		}
	}
	if last == nil {
		last = &cdbError{"event log read failed"}
	}
	return nil, last
}

// clearEventLogOnce issues Credo CDB command 0x8010 with option 1 (wipe all
// event logs) for one link. Only the CDB status is checked; there is no reply
// payload. Event logs are per (target, dport); there is no side selector.
func (s *cdbSession) clearEventLogOnce(ctx context.Context, remote bool, dport int) error {
	s.page = cdbLPLPage
	cmd := make([]byte, 16)
	putCmdID(cmd, cmdEventLog)
	cmd[4] = byte(len(cmd) - 8) // CMD length
	cmd[13] = 0x01              // option 1 = wipe all event logs
	if remote {
		cmd[14] = 0x01
	}
	cmd[15] = byte(dport & 0xFF)
	cmd[5] = byte(chkcode(cmd, false)) // command check-code

	// One MCIA burst writes the whole command block (see telemetryOnce).
	_, err := s.exchange(ctx, cmd, false)
	return err
}

// syncEventLogTimeOnce issues Credo CDB command 0x8011 (sync event-log
// timestamp) for one link, writing utc (seconds since the Unix epoch,
// big-endian) as the module's new time base. Only the CDB status is checked.
func (s *cdbSession) syncEventLogTimeOnce(ctx context.Context, remote bool, dport int, utc int64) error {
	s.page = cdbLPLPage
	cmd := make([]byte, 16)
	putCmdID(cmd, cmdSyncTimeV1)
	cmd[4] = byte(len(cmd) - 8) // CMD length
	cmd[8] = byte(utc >> 24)
	cmd[9] = byte(utc >> 16)
	cmd[10] = byte(utc >> 8)
	cmd[11] = byte(utc)
	if remote {
		cmd[14] = 0x01
	}
	cmd[15] = byte(dport & 0xFF)
	cmd[5] = byte(chkcode(cmd, false)) // command check-code

	// One MCIA burst writes the whole command block (see telemetryOnce).
	_, err := s.exchange(ctx, cmd, false)
	return err
}

// clearEventLog retries clearEventLogOnce up to attempts times.
func (s *cdbSession) clearEventLog(ctx context.Context, remote bool, dport, attempts int) error {
	return retryStatus(ctx, attempts, "event log wipe failed", func() error {
		return s.clearEventLogOnce(ctx, remote, dport)
	})
}

// syncEventLogTime retries syncEventLogTimeOnce up to attempts times.
func (s *cdbSession) syncEventLogTime(ctx context.Context, remote bool, dport int, utc int64, attempts int) error {
	return retryStatus(ctx, attempts, "event log sync time failed", func() error {
		return s.syncEventLogTimeOnce(ctx, remote, dport, utc)
	})
}

// setModuleTimeOnce issues the Credo telemetry 1.0 SET_MODULE_TIME command
// (0x0006), which replaces 0.8's per-link 0x8011: an absolute time in
// nanoseconds (s64, big-endian, regs 136-143), is_increment = 0 (reg 144) and a
// target (reg 145): setTimeLocal for the local module only, or setTimeAllRemote
// for the local module and every remote end at once. There is no per-remote
// option.
func (s *cdbSession) setModuleTimeOnce(ctx context.Context, target byte, ns int64) error {
	s.page = cdbLPLPage
	cmd := make([]byte, 18)
	putCmdID(cmd, cmdSetTimeV2)
	cmd[4] = 0x0A // CMD length: 8 (time) + 1 (is_increment) + 1 (target)
	binary.BigEndian.PutUint64(cmd[8:16], uint64(ns))
	cmd[16] = 0x00 // absolute, not an increment
	cmd[17] = target
	cmd[5] = byte(chkcode(cmd, false)) // command check-code

	// Status-only, like syncEventLogTimeOnce: one request on a cdbTransport.
	_, err := s.exchange(ctx, cmd, false)
	return err
}

func (s *cdbSession) setModuleTime(ctx context.Context, target byte, ns int64, attempts int) error {
	return retryStatus(ctx, attempts, "set module time failed", func() error {
		return s.setModuleTimeOnce(ctx, target, ns)
	})
}

// retryStatus retries a status-only CDB op up to attempts times, using the same
// backoff policy as telemetry. fail names the operation for the fallback error.
func retryStatus(ctx context.Context, attempts int, fail string, once func() error) error {
	var last error
	for i := 0; i < attempts; i++ {
		if err := once(); err == nil {
			return nil
		} else {
			last = err
		}
		backoff := time.Duration(50*(i+1))*time.Millisecond + time.Duration(rand.Float64()*float64(50*time.Millisecond))
		if !sleepCtx(ctx, backoff) {
			return ctx.Err()
		}
	}
	if last == nil {
		last = &cdbError{fail}
	}
	return last
}

func (s *cdbSession) telemetry(ctx context.Context, remote, media bool, dport, attempts int) (*model.Telemetry, error) {
	var last error
	for i := 0; i < attempts; i++ {
		tel, err := s.telemetryOnce(ctx, remote, media, dport)
		if err == nil {
			return tel, nil
		}
		last = err
		backoff := time.Duration(50*(i+1))*time.Millisecond + time.Duration(rand.Float64()*float64(50*time.Millisecond))
		if !sleepCtx(ctx, backoff) {
			return nil, ctx.Err()
		}
	}
	if last == nil {
		last = &cdbError{"telemetry failed"}
	}
	return nil, last
}

// sleepCtx sleeps for d, returning false if ctx is cancelled first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
