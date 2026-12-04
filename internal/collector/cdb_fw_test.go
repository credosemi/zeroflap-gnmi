package collector

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// fwRecTransport records every register write and answers the CDB handshake:
// reg 37 reads back status, and the reply block echoes the last command's CMDID
// with rlp as its RLP. It checks firmware command layouts byte for byte against
// the commands Credo's own firmware-update tools send.
type fwRecTransport struct {
	writes  []fwRecWrite
	status  byte
	rlp     []byte
	lastCmd []byte
}

type fwRecWrite struct {
	page, offset int
	data         []byte
}

func newFwRec() *fwRecTransport { return &fwRecTransport{status: cdbSuccess} }

func (f *fwRecTransport) write(_ context.Context, _, page, offset int, data []byte) error {
	f.writes = append(f.writes, fwRecWrite{page, offset, append([]byte(nil), data...)})
	if page == cdbLPLPage && offset == 128 {
		f.lastCmd = append([]byte(nil), data...)
	}
	return nil
}

func (f *fwRecTransport) read(_ context.Context, _, page, offset, length int) ([]byte, error) {
	buf := make([]byte, length)
	switch {
	case offset == cdbStatusReg:
		buf[0] = f.status
	case page == cdbLPLPage && offset == cdbBlkOff:
		copy(buf, f.lastCmd[:2])
		buf[6] = byte(len(f.rlp))
		buf[7] = byte(chkcode(f.rlp, len(f.rlp) == 0))
		copy(buf[8:], f.rlp)
	}
	return buf, nil
}

// cmds returns the command blocks written to page 0x9F reg 128, in order.
func (f *fwRecTransport) cmds() [][]byte {
	var out [][]byte
	for _, w := range f.writes {
		if w.page == cdbLPLPage && w.offset == 128 {
			out = append(out, w.data)
		}
	}
	return out
}

// wantCmd checks a command block against want, whose byte 5 (the check-code) is
// ignored and verified separately against the block as written.
func wantCmd(t *testing.T, got, want []byte) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("command length %d, want %d: % x", len(got), len(want), got)
	}
	g := append([]byte(nil), got...)
	g[5] = 0
	w := append([]byte(nil), want...)
	w[5] = 0
	if !bytes.Equal(g, w) {
		t.Fatalf("command\n got % x\nwant % x", g, w)
	}
	if int(got[5]) != chkcode(g, false) {
		t.Fatalf("check-code 0x%02x, want 0x%02x", got[5], chkcode(g, false))
	}
}

func fwSession(f *fwRecTransport, dialect int) *cdbSession {
	s := newCDBSession(f, 0)
	s.dialect = dialect
	return s
}

var (
	fwLocal = fwTarget{}
	ctxBG   = context.Background()
	imgLen  = 0x0004CAA0 // the size of a real 2xDR4 OSFP 0.5.19 image
)

func TestFwStartLayouts(t *testing.T) {
	cases := []struct {
		name    string
		dialect int
		tgt     fwTarget
		want    []byte
	}{
		// cmdStartFwDownload: 12 bytes, CMD length 4, size big-endian at 136.
		{"local", dialectV2, fwLocal, []byte{0x01, 0x01, 0, 0, 0x04, 0, 0, 0, 0x00, 0x04, 0xCA, 0xA0}},
		// 1.x remote: the datapath rides in the CMDID (0x8101 | dport<<12).
		{"remote 1.x dport 2", dialectV1, fwTarget{true, 2}, []byte{0xA1, 0x01, 0, 0, 0x04, 0, 0, 0, 0x00, 0x04, 0xCA, 0xA0}},
		// 2.x remote: 0x8031, CMD length 5, dport after the size.
		{"remote 2.x dport 3", dialectV2, fwTarget{true, 3}, []byte{0x80, 0x31, 0, 0, 0x05, 0, 0, 0, 0x00, 0x04, 0xCA, 0xA0, 0x03}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFwRec()
			if err := fwSession(f, c.dialect).fwStart(ctxBG, c.tgt, imgLen); err != nil {
				t.Fatal(err)
			}
			wantCmd(t, f.cmds()[0], c.want)
		})
	}
}

func TestFwWriteEPL(t *testing.T) {
	block := make([]byte, fwBlockSize)
	for i := range block {
		block[i] = byte(i)
	}
	f := newFwRec()
	if err := fwSession(f, dialectV2).fwWriteEPL(ctxBG, fwLocal, 0x1800, block, 0); err != nil {
		t.Fatal(err)
	}
	// 16 pages of 128 bytes at 0xA0..0xAF, then the command.
	if len(f.writes) != 17 {
		t.Fatalf("%d writes, want 17", len(f.writes))
	}
	for i := 0; i < 16; i++ {
		w := f.writes[i]
		if w.page != eplFirstPage+i || w.offset != 128 || !bytes.Equal(w.data, block[i*128:(i+1)*128]) {
			t.Fatalf("write %d: page 0x%02x offset %d len %d", i, w.page, w.offset, len(w.data))
		}
	}
	// cmdFwWriteEpl: EPL length 0x0800 at 130-131, CMD length 4, address at 136.
	wantCmd(t, f.writes[16].data, []byte{0x01, 0x04, 0x08, 0x00, 0x04, 0, 0, 0, 0x00, 0x00, 0x18, 0x00})
}

func TestFwWriteEPLSplitsWrites(t *testing.T) {
	f := newFwRec()
	if err := fwSession(f, dialectV2).fwWriteEPL(ctxBG, fwLocal, 0, make([]byte, 300), 32); err != nil {
		t.Fatal(err)
	}
	// 300 bytes = pages 0xA0 (128), 0xA1 (128), 0xA2 (44), each in 32-byte writes:
	// 4 + 4 + 2 writes, then the command.
	if len(f.writes) != 11 {
		t.Fatalf("%d writes, want 11", len(f.writes))
	}
	if w := f.writes[8]; w.page != 0xA2 || w.offset != 128 || len(w.data) != 32 {
		t.Fatalf("write 8: page 0x%02x offset %d len %d", w.page, w.offset, len(w.data))
	}
	if w := f.writes[9]; w.page != 0xA2 || w.offset != 160 || len(w.data) != 12 {
		t.Fatalf("write 9: page 0x%02x offset %d len %d", w.page, w.offset, len(w.data))
	}
	cmd := f.writes[10].data
	if cmd[2] != 0x01 || cmd[3] != 0x2C {
		t.Fatalf("EPL length % x, want 01 2c", cmd[2:4])
	}
}

func TestFwWriteEPLRemote2x(t *testing.T) {
	f := newFwRec()
	if err := fwSession(f, dialectV2).fwWriteEPL(ctxBG, fwTarget{true, 1}, 0x800, make([]byte, fwBlockSize), 0); err != nil {
		t.Fatal(err)
	}
	wantCmd(t, f.cmds()[0], []byte{0x80, 0x33, 0x08, 0x00, 0x05, 0, 0, 0, 0x00, 0x00, 0x08, 0x00, 0x01})
}

// fwEPLRec is a transport that, like the cmisReg worker, refuses plain writes
// and takes an EPL block and its command as one conversation.
type fwEPLRec struct {
	fwRecTransport
	eplPage int
	epl     []byte
	cmd     []byte
	reply   byte // status byte to return
	echo    bool // reply block echoes the CMDID
}

func (f *fwEPLRec) write(context.Context, int, int, int, []byte) error {
	return &transportError{"plain writes refused"}
}

func (f *fwEPLRec) eplCommand(_ context.Context, _, eplPage int, epl []byte, page, offset int, cmd []byte, win cdbWindows) ([]byte, []byte, error) {
	if page != cdbLPLPage || offset != 128 || win.blkN != cdbBlkN {
		return nil, nil, &transportError{"unexpected conversation shape"}
	}
	f.eplPage, f.epl, f.cmd = eplPage, append([]byte(nil), epl...), append([]byte(nil), cmd...)
	blk := make([]byte, win.blkN)
	if f.echo {
		copy(blk, cmd[:2])
	}
	return []byte{f.reply}, blk, nil
}

func TestFwWriteEPLViaEPLTransport(t *testing.T) {
	block := make([]byte, fwBlockSize)
	block[0], block[fwBlockSize-1] = 0xAB, 0xCD
	f := &fwEPLRec{reply: cdbSuccess, echo: true}
	s := newCDBSession(f, 0)
	s.dialect = dialectV1
	if err := s.fwWriteEPL(ctxBG, fwLocal, 0x800, block, 0); err != nil {
		t.Fatal(err)
	}
	if f.eplPage != eplFirstPage || !bytes.Equal(f.epl, block) {
		t.Fatalf("EPL page 0x%02x, %d bytes", f.eplPage, len(f.epl))
	}
	wantCmd(t, f.cmd, []byte{0x01, 0x04, 0x08, 0x00, 0x04, 0, 0, 0, 0x00, 0x00, 0x08, 0x00})

	// A failed status is reported by code.
	f.reply = 0x7A
	err := s.fwWriteEPL(ctxBG, fwLocal, 0x800, block, 0)
	if st, ok := cdbStatusOf(err); !ok || st != 0x7A {
		t.Fatalf("err %v, want CDB status 0x7a", err)
	}
	// A reply block with another CMDID means another tenant drove the CDB.
	f.reply, f.echo = cdbSuccess, false
	if err := s.fwWriteEPL(ctxBG, fwLocal, 0x800, block, 0); err == nil || !strings.Contains(err.Error(), "CMDID") {
		t.Fatalf("err %v, want a CMDID mismatch", err)
	}
}

func TestFwWriteLPL(t *testing.T) {
	f := newFwRec()
	if err := fwSession(f, dialectV2).fwWriteLPL(ctxBG, 0x74, []byte{0xAA, 0xBB}); err != nil {
		t.Fatal(err)
	}
	wantCmd(t, f.cmds()[0], []byte{0x01, 0x03, 0, 0, 0x06, 0, 0, 0, 0x00, 0x00, 0x00, 0x74, 0xAA, 0xBB})
	if err := fwSession(f, dialectV2).fwWriteLPL(ctxBG, 0, make([]byte, lplMaxData+1)); err == nil {
		t.Fatal("oversize LPL block accepted")
	}
}

func TestFwNoPayloadCommands(t *testing.T) {
	cases := []struct {
		name    string
		dialect int
		tgt     fwTarget
		send    func(*cdbSession, fwTarget) error
		want    []byte
	}{
		{"complete local", dialectV2, fwLocal, (*cdbSession).fwCompleteT, []byte{0x01, 0x07, 0, 0, 0, 0}},
		{"commit local", dialectV2, fwLocal, (*cdbSession).fwCommitT, []byte{0x01, 0x0A, 0, 0, 0, 0}},
		{"abort local", dialectV1, fwLocal, (*cdbSession).fwAbortT, []byte{0x01, 0x02, 0, 0, 0, 0}},
		{"complete remote 1.x", dialectV1, fwTarget{true, 1}, (*cdbSession).fwCompleteT, []byte{0x91, 0x07, 0, 0, 0, 0}},
		{"commit remote 1.x", dialectV1, fwTarget{true, 3}, (*cdbSession).fwCommitT, []byte{0xB1, 0x0A, 0, 0, 0, 0}},
		{"complete remote 2.x", dialectV2, fwTarget{true, 2}, (*cdbSession).fwCompleteT, []byte{0x80, 0x34, 0, 0, 0x01, 0, 0, 0, 0x02}},
		{"commit remote 2.x", dialectV2, fwTarget{true, 2}, (*cdbSession).fwCommitT, []byte{0x80, 0x36, 0, 0, 0x01, 0, 0, 0, 0x02}},
		{"abort remote 2.x", dialectV2, fwTarget{true, 5}, (*cdbSession).fwAbortT, []byte{0x80, 0x32, 0, 0, 0x01, 0, 0, 0, 0x05}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFwRec()
			if err := c.send(fwSession(f, c.dialect), c.tgt); err != nil {
				t.Fatal(err)
			}
			wantCmd(t, f.cmds()[0], c.want)
		})
	}
}

// Context-free adapters so the table above can name the methods.
func (s *cdbSession) fwCompleteT(t fwTarget) error { return s.fwComplete(ctxBG, t) }
func (s *cdbSession) fwCommitT(t fwTarget) error   { return s.fwCommit(ctxBG, t) }
func (s *cdbSession) fwAbortT(t fwTarget) error    { return s.fwAbort(ctxBG, t) }

func TestFwRunLayouts(t *testing.T) {
	cases := []struct {
		name    string
		dialect int
		tgt     fwTarget
		want    []byte
	}{
		// cmdRunFwDownload: byte 136 reserved (0), 137 reset mode, 138-139 delay ms.
		{"local", dialectV2, fwLocal, []byte{0x01, 0x09, 0, 0, 0x04, 0, 0, 0, 0x00, 0x01, 0x01, 0x2C}},
		{"remote 1.x", dialectV1, fwTarget{true, 2}, []byte{0xA1, 0x09, 0, 0, 0x04, 0, 0, 0, 0x00, 0x01, 0x01, 0x2C}},
		// 2.x remote: the dport takes byte 136.
		{"remote 2.x", dialectV2, fwTarget{true, 2}, []byte{0x80, 0x35, 0, 0, 0x04, 0, 0, 0, 0x02, 0x01, 0x01, 0x2C}},
	}
	for _, c := range cases {
		for _, skip := range []bool{false, true} {
			t.Run(c.name, func(t *testing.T) {
				f := newFwRec()
				if err := fwSession(f, c.dialect).fwRun(ctxBG, c.tgt, 1, 300, skip); err != nil {
					t.Fatal(err)
				}
				wantCmd(t, f.cmds()[0], c.want)
			})
		}
	}
}

func TestFwRunSkipPollIgnoresStatus(t *testing.T) {
	f := newFwRec()
	f.status = 0x40 // whatever the module left behind as it reset
	if err := fwSession(f, dialectV2).fwRun(ctxBG, fwLocal, 0, 0, true); err != nil {
		t.Fatalf("skip-poll run judged the status: %v", err)
	}
	if err := fwSession(f, dialectV2).fwRun(ctxBG, fwLocal, 0, 0, false); err == nil {
		t.Fatal("polled run ignored a failed status")
	}
}

func TestFwEnterPassword(t *testing.T) {
	f := newFwRec()
	if err := fwSession(f, dialectV1).fwEnterPassword(ctxBG, 0x00001011); err != nil {
		t.Fatal(err)
	}
	wantCmd(t, f.cmds()[0], []byte{0x00, 0x01, 0, 0, 0x04, 0, 0, 0, 0x00, 0x00, 0x10, 0x11})
}

func TestFwOpcodeRefusals(t *testing.T) {
	cases := []struct {
		name    string
		dialect int
		local   int
		tgt     fwTarget
	}{
		{"abort remote 1.x", dialectV1, cmdFwAbort, fwTarget{true, 0}},
		{"LPL remote 1.x", dialectV1, cmdFwWriteLPL, fwTarget{true, 0}},
		{"LPL remote 2.x", dialectV2, cmdFwWriteLPL, fwTarget{true, 0}},
		{"dport 8", dialectV2, cmdFwStart, fwTarget{true, 8}},
		{"dport -1", dialectV1, cmdFwStart, fwTarget{true, -1}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, _, err := fwSession(newFwRec(), c.dialect).fwOpcode(c.local, c.tgt); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestFwStatusNamed(t *testing.T) {
	f := newFwRec()
	f.status = 0x73
	err := fwSession(f, dialectV2).fwComplete(ctxBG, fwLocal)
	if err == nil {
		t.Fatal("bad status accepted")
	}
	if st, ok := cdbStatusOf(err); !ok || st != 0x73 {
		t.Fatalf("cdbStatusOf = 0x%02x, %v", st, ok)
	}
	if got := fwErrorText(err); !strings.Contains(got, "image CRC") {
		t.Fatalf("fwErrorText = %q", got)
	}
}

func TestFwGetMgmtFeatures(t *testing.T) {
	f := newFwRec()
	// regs 136..153: password type, advertise, start payload, erased byte, ext,
	// write mech (0x11 = EPL+LPL), read mech, hitless, then five big-endian durations.
	f.rlp = []byte{0x00, 0x0D, 0x00, 0xFF, 0x0E, 0x11, 0x01, 0x01,
		0x0B, 0xB8, 0x00, 0x64, 0x00, 0x32, 0x13, 0x88, 0x00, 0x00}
	feat, err := fwSession(f, dialectV2).fwGetMgmtFeatures(ctxBG)
	if err != nil {
		t.Fatal(err)
	}
	wantCmd(t, f.cmds()[0], []byte{0x00, 0x41, 0, 0, 0, 0})
	if !feat.SupportsEPL() || !feat.SupportsLPL() || feat.Hitless != 1 || feat.ErasedByte != 0xFF {
		t.Fatalf("features %+v", feat)
	}
	if feat.MaxStartMs != 3000 || feat.MaxAbortMs != 100 || feat.MaxWriteMs != 50 || feat.MaxCompleteMs != 5000 {
		t.Fatalf("durations %+v", feat)
	}
	if _, err := decodeFwMgmtFeatures(make([]byte, 10)); err == nil {
		t.Fatal("short RLP accepted")
	}

	for mech, want := range map[int][2]bool{0x10: {true, false}, 0x01: {false, true}, 0x00: {false, false}} {
		f := fwMgmtFeatures{WriteMechanism: mech}
		if f.SupportsEPL() != want[0] || f.SupportsLPL() != want[1] {
			t.Errorf("mechanism 0x%02x: EPL %v LPL %v, want %v", mech, f.SupportsEPL(), f.SupportsLPL(), want)
		}
	}
}

func TestFwExchangeRestoresTimeout(t *testing.T) {
	s := fwSession(newFwRec(), dialectV2)
	if err := s.fwComplete(ctxBG, fwLocal); err != nil {
		t.Fatal(err)
	}
	if s.statusTimeout != 0 {
		t.Fatalf("statusTimeout left at %v", s.statusTimeout)
	}
}
