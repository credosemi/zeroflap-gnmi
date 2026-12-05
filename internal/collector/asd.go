// Auto-shutdown (ASD): a ZeroFlap module's autonomous shutdown. With it enabled, a
// module that detects an unhealthy condition takes itself to the CMIS fault
// state, reports Fault Cause 0x26 (page 0 byte 41) and logs event 0x0C. It is
// off by default and the module forgets it on every reset or power cycle, so
// the worker holds a desired value per interface and its auto-shutdown routine
// reads the module's setting and rewrites it when they differ: at once when
// the module check sees the module become ready or the operator sets a value,
// otherwise every auto-shutdown-interval, which bounds how long a reset the
// check did not see leaves it off. Only the local module is touched: the far
// end belongs to the switch at the other end.
//
// The control differs by spec (the session's dialect):
//
//   - 2.x: CDB 0x8005. LPL byte 136 is the operation (0 retrieve, 1 configure),
//     byte 137 the control (0 disable, 1 enable); the reply's RLP byte 136 is
//     the module's current setting.
//   - 1.x: Enter Password (0x0001, the host password), then lower page byte 65
//     bit 0 = 1 / 0. The setting reads back from byte 65 with no password.
//
// Recovering a module from an ASD fault is an operator action, not done here.
package collector

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/credosemi/zf-gnmi/internal/model"
)

const (
	cmdAutoShutdownV2 = 0x8005
	asdOpRetrieve     = 0x00
	asdOpConfigure    = 0x01

	// asdControlReg is the 1.x control: lower page byte 65, bit 0. The other
	// bits are reserved and kept as read.
	asdControlReg = 65
	asdControlBit = 0x01

	// faultCauseReg is CMIS Module Fault Cause (lower page byte 41). It is a
	// plain value, not a latched flag, so reading it clears nothing.
	faultCauseReg = 41
)

// errASDUnsupported marks a module that does not implement auto-shutdown (a
// 2.x module rejecting CMD 0x8005 as unknown or out of range).
var errASDUnsupported = errors.New("module does not support auto-shutdown")

// asdV1Transport is implemented by a transport that refuses standalone writes
// (SONiC's xcvrd-owned control registers, EOS cmisReg's per-conversation diag
// hold) but can run the whole 1.x write as one operation: the Enter Password
// command pw (a complete CDB command block), then a read-modify-write of bit 0
// of lower page byte 65 to enable, keeping the other bits. It returns byte 65
// as read back afterwards. Byte 65 is the only lower-page byte it writes.
type asdV1Transport interface {
	asdV1Write(ctx context.Context, module int, pw []byte, enable bool) (byte, error)
}

// asdPasswordStatus turns the Enter Password command's final CDB status into
// an error naming the failure (0x46 is a wrong password).
func asdPasswordStatus(st int) error {
	if st == cdbSuccess {
		return nil
	}
	return fmt.Errorf("enter password: %s", fwErrorText(&cdbError{fmt.Sprintf("CDB status 0x%02x", st)}))
}

// asdV1Reply decodes a worker's asd1 reply: the Enter Password status, and
// lower page byte 65 read back after the write.
func asdV1Reply(who string, r workerReply, err error) (byte, error) {
	if err != nil {
		return 0, err
	}
	if r.Status == nil {
		return 0, &transportError{who + ": asd1 reply missing status"}
	}
	if err := asdPasswordStatus(*r.Status); err != nil {
		return 0, err
	}
	b, err := hex.DecodeString(r.Data)
	if err != nil {
		return 0, &transportError{who + ": bad hex: " + err.Error()}
	}
	if len(b) != 1 {
		return 0, &transportError{fmt.Sprintf("%s: asd1 read back %d bytes, want 1", who, len(b))}
	}
	return b[0], nil
}

// asdControlByte returns b with the 1.x control bit set to enable.
func asdControlByte(b byte, enable bool) byte {
	if enable {
		return b | asdControlBit
	}
	return b &^ asdControlBit
}

// asdFromBit maps a 1.x control byte (bit 0) to a setting.
func asdFromBit(b byte) model.AutoShutdown {
	if b&asdControlBit != 0 {
		return model.ASDEnabled
	}
	return model.ASDDisabled
}

// asdV2 runs CMD 0x8005 and returns the module's setting from the reply.
func (s *cdbSession) asdV2(ctx context.Context, op, ctrl byte) (model.AutoShutdown, error) {
	s.page = cdbLPLPage
	rlp, err := s.exchange(ctx, fwCmd(cmdAutoShutdownV2, []byte{op, ctrl}, 0), true)
	if err != nil {
		if st, ok := cdbStatusOf(err); ok && (st == 0x41 || st == 0x42) {
			return model.ASDUnsupported, errASDUnsupported
		}
		return model.ASDUnknown, err
	}
	if len(rlp) < 1 {
		return model.ASDUnknown, &cdbError{"auto-shutdown reply has no status byte"}
	}
	switch rlp[0] {
	case 0x00:
		return model.ASDDisabled, nil
	case 0x01:
		return model.ASDEnabled, nil
	}
	return model.ASDUnknown, &cdbError{fmt.Sprintf("auto-shutdown reply status 0x%02x", rlp[0])}
}

// asdRead reads the local module's auto-shutdown setting.
func (s *cdbSession) asdRead(ctx context.Context) (model.AutoShutdown, error) {
	if s.v2() {
		return s.asdV2(ctx, asdOpRetrieve, 0)
	}
	b, err := s.t.read(ctx, s.module, 0, asdControlReg, 1)
	if err != nil {
		return model.ASDUnknown, err
	}
	if len(b) < 1 {
		return model.ASDUnknown, &transportError{"short auto-shutdown control read"}
	}
	return asdFromBit(b[0]), nil
}

// asdWrite sets the local module's auto-shutdown to want and returns what the
// module reports afterwards. password is the host password a 1.x module needs
// before the write.
func (s *cdbSession) asdWrite(ctx context.Context, password uint32, want model.AutoShutdown) (model.AutoShutdown, error) {
	enable := want == model.ASDEnabled
	if s.v2() {
		var ctrl byte
		if enable {
			ctrl = 1
		}
		return s.asdV2(ctx, asdOpConfigure, ctrl)
	}
	pw := fwCmd(cmdEnterPassword, be32(int(password)), 0)
	if t, ok := s.t.(asdV1Transport); ok {
		b, err := t.asdV1Write(ctx, s.module, pw, enable)
		if err != nil {
			return model.ASDUnknown, err
		}
		return asdFromBit(b), nil
	}
	if err := s.fwEnterPassword(ctx, password); err != nil {
		return model.ASDUnknown, fmt.Errorf("enter password: %s", fwErrorText(err))
	}
	cur, err := s.t.read(ctx, s.module, 0, asdControlReg, 1)
	if err != nil {
		return model.ASDUnknown, err
	}
	if len(cur) < 1 {
		return model.ASDUnknown, &transportError{"short auto-shutdown control read"}
	}
	if next := asdControlByte(cur[0], enable); next != cur[0] {
		if err := s.t.write(ctx, s.module, 0, asdControlReg, []byte{next}); err != nil {
			return model.ASDUnknown, err
		}
	}
	return s.asdRead(ctx)
}

// autoShutdownRoutine reconciles the local module's auto-shutdown setting with
// the interface's desired one: read it, and write the desired value when they
// differ. A module without the feature is recorded as unsupported, and fails
// the routine only when the interface wants it enabled.
func (w *moduleWorker) autoShutdownRoutine(ctx context.Context, info cableInfo, record func(bool, string)) linkTally {
	c := w.c
	tally := linkTally{w: w}
	want := c.state.AutoShutdown(w.iface)
	w.at(0, "Local", "")
	sess := newModuleSession(w.transport(), w.module, info)

	var got model.AutoShutdown
	err := w.tx(ctx, func() error {
		var e error
		got, e = sess.asdRead(ctx)
		return e
	})
	if err == nil && got != want {
		before := got
		err = w.tx(ctx, func() error {
			var e error
			got, e = sess.asdWrite(ctx, c.cfg.FirmwarePassword, want)
			return e
		})
		switch {
		case err != nil:
			if got == model.ASDUnknown {
				// The write failed: what the module said a moment ago is
				// still the best account of it, not an older reading.
				got = before
			}
		case got != want:
			err = fmt.Errorf("module reports %s after writing %s", got, want)
		default:
			c.log.Info("auto-shutdown applied", "interface", w.iface, "module", w.module, "was", before, "now", got)
		}
	}
	if errors.Is(err, errASDUnsupported) {
		got, err = model.ASDUnsupported, nil
		if want == model.ASDEnabled {
			err = errASDUnsupported
		}
	}
	if got != model.ASDUnknown {
		c.state.SetAutoShutdownActual(w.iface, got)
	}
	if err != nil {
		reason := fmt.Sprintf("%s auto-shutdown (want %s): %v", w.iface, want, err)
		tally.fail(fmt.Errorf("%s", reason))
		if record != nil {
			record(false, reason)
		}
		c.log.Debug("auto-shutdown routine failed", "interface", w.iface, "module", w.module, "err", err)
		return tally
	}
	tally.ok++
	if record != nil {
		record(true, "")
	}
	return tally
}

// readFaultCause reads the local module's CMIS Fault Cause (lower page byte
// 41). The check calls it only while the module reports the fault state.
func (w *moduleWorker) readFaultCause(ctx context.Context) (int, error) {
	var b []byte
	err := w.tx(ctx, func() error {
		var e error
		b, e = w.transport().read(ctx, w.module, 0, faultCauseReg, 1)
		return e
	})
	if err != nil {
		return 0, err
	}
	if len(b) < 1 {
		return 0, &transportError{"short fault cause read"}
	}
	return int(b[0]), nil
}

// asdRunNow makes the worker's next loop iteration run the auto-shutdown
// routine as soon as the module is ready and nothing is queued ahead of it.
// Safe from any goroutine.
func (w *moduleWorker) asdRunNow() { w.asdDue.Store(true) }
