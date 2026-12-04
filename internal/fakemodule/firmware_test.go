package fakemodule

import (
	"encoding/binary"
	"testing"

	"github.com/credosemi/zf-gnmi/internal/fwimage"
)

// fwHost drives the fake's firmware management the way the collector does:
// EPL pages first, then the command block written at page 0x9F reg 128.
type fwHost struct {
	t *testing.T
	m *Module
	e Engine
}

func newFwHost(t *testing.T, spec string) *fwHost {
	return &fwHost{t: t, m: NewSim(0, spec)}
}

// cmd sends cmdid with payload (LPL) and an optional EPL length, returning the
// CDB status.
func (h *fwHost) cmd(cmdid int, payload []byte, eplLen int) byte {
	b := make([]byte, 8+len(payload))
	b[0], b[1] = byte(cmdid>>8), byte(cmdid)
	b[2], b[3] = byte(eplLen>>8), byte(eplLen)
	b[4] = byte(len(payload))
	copy(b[8:], payload)
	h.e.Write(h.m, 0, lplPage, 128, b)
	return h.m.Lower[37]
}

func u32(v int) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, uint32(v))
	return b
}

// download sends a whole image through EPL blocks of 2 KB; remote2 > -1 sends
// the 2.x far-end forms for that dport.
func (h *fwHost) download(img []byte, remote2 int) byte {
	start, write, complete := cmdFwStart, cmdFwWriteEPL, cmdFwComplete
	var tail []byte
	if remote2 >= 0 {
		start, write, complete, tail = 0x8031, 0x8033, 0x8034, []byte{byte(remote2)}
	}
	if st := h.cmd(start, append(u32(len(img)), tail...), 0); st != statusSuccess {
		return st
	}
	padded := append([]byte(nil), img...)
	for len(padded)%2048 != 0 {
		padded = append(padded, 0xFF)
	}
	for addr := 0; addr < len(padded); addr += 2048 {
		blk := padded[addr : addr+2048]
		for i := 0; i < len(blk); i += 128 {
			h.m.Store(eplFirstPage+i/128, 128, blk[i:i+128])
		}
		if st := h.cmd(write, append(u32(addr), tail...), len(blk)); st != statusSuccess {
			return st
		}
	}
	return h.cmd(complete, tail, 0)
}

func (h *fwHost) info(remote2 int) *FwState {
	if remote2 >= 0 {
		return h.m.remoteFw(remote2)
	}
	return h.m.Firmware
}

var pidA = fwimage.ProductID{Major: 30, Minor: 31}

func image(v fwimage.Version, pid fwimage.ProductID, n int) []byte {
	p := make([]byte, n)
	for i := range p {
		p[i] = byte(i * 13)
	}
	return fwimage.Build(pid, v, p)
}

func TestFwDownloadRunCommit(t *testing.T) {
	h := newFwHost(t, "CFZ8D8S2M12AA1HW@fw0.5.15")
	if st := h.download(image(ver(0, 5, 19), pidA, 5000), -1); st != statusSuccess {
		t.Fatalf("download status 0x%02x", st)
	}
	fw := h.m.Firmware
	if fw.Banks[1].Version != [3]int{0, 5, 19} || fw.Running != 0 || fw.Committed != 0 {
		t.Fatalf("after download %+v", fw)
	}
	if st := h.cmd(cmdFwRun, []byte{0, 0, 0, 0}, 0); st != statusSuccess {
		t.Fatalf("run status 0x%02x", st)
	}
	// The module reports low power for a few reads, then ready.
	if got := h.m.Read(0, 3, 1)[0]; got != moduleStateLowPwr {
		t.Fatalf("byte 3 after run 0x%02x, want low power", got)
	}
	for i := 0; i < resetReads; i++ {
		h.m.Read(0, 0, 4)
	}
	if got := h.m.Read(0, 3, 1)[0]; got != moduleStateReady {
		t.Fatalf("byte 3 0x%02x, want ready", got)
	}
	if fw.Running != 1 || fw.Committed != 0 {
		t.Fatalf("after run %+v", fw)
	}
	r := fw.infoReply()
	if r[0] != 0x12 || r[38] != 0 || r[39] != 5 || binary.BigEndian.Uint16(r[40:]) != 19 {
		t.Fatalf("Get FW Info after run % x", r[:42])
	}
	if st := h.cmd(cmdFwCommit, nil, 0); st != statusSuccess || fw.Committed != 1 {
		t.Fatalf("commit status 0x%02x, committed %d", st, fw.Committed)
	}
	if fw.infoReply()[0] != 0x30 {
		t.Fatalf("flags 0x%02x, want 0x30", fw.infoReply()[0])
	}
}

func TestFwRejectsBadImages(t *testing.T) {
	good := image(ver(0, 5, 19), pidA, 3000)
	cases := []struct {
		name string
		img  []byte
		want byte
	}{
		{"corrupt payload", func() []byte { b := append([]byte(nil), good...); b[600] ^= 0xFF; return b }(), statusImageCRC},
		{"wrong product", image(ver(0, 3, 1), fwimage.ProductID{Major: 34, Minor: 32}, 3000), statusSKU},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newFwHost(t, "X@fw0.5.15")
			if st := h.download(c.img, -1); st != c.want {
				t.Fatalf("status 0x%02x, want 0x%02x", st, c.want)
			}
			// The bank keeps reporting the old version, as hardware did.
			if h.m.Firmware.Banks[1].Version != [3]int{0, 5, 15} {
				t.Fatalf("bank B %v", h.m.Firmware.Banks[1].Version)
			}
		})
	}
}

func TestFwSequenceAndAbort(t *testing.T) {
	h := newFwHost(t, "X@fw0.5.15")
	if st := h.cmd(cmdFwWriteEPL, u32(0), 128); st != statusSequence {
		t.Fatalf("write before start: 0x%02x", st)
	}
	h.cmd(cmdFwStart, u32(4096), 0)
	if st := h.cmd(cmdFwWriteEPL, u32(2048), 2048); st != statusBlockAddrIncr {
		t.Fatalf("skipped block: 0x%02x", st)
	}
	if st := h.cmd(cmdFwAbort, nil, 0); st != statusSuccess || h.m.Firmware.Download != nil || h.m.Firmware.Aborts != 1 {
		t.Fatalf("abort: 0x%02x %+v", st, h.m.Firmware)
	}
	if st := h.cmd(cmdFwComplete, nil, 0); st != statusSequence {
		t.Fatalf("complete after abort: 0x%02x", st)
	}
}

func TestFwFailStep(t *testing.T) {
	h := newFwHost(t, "X@fw0.5.15@fwfailcomplete")
	if st := h.download(image(ver(0, 5, 19), pidA, 2000), -1); st != statusCompleteErr {
		t.Fatalf("status 0x%02x, want 0x74", st)
	}
}

func TestFwFeatures(t *testing.T) {
	h := newFwHost(t, "X@fw0.5.15@lpl")
	if st := h.cmd(cmdFwMgmtFeatures, nil, 0); st != statusSuccess {
		t.Fatalf("status 0x%02x", st)
	}
	rlp := h.m.Read(lplPage, 136, 18)
	if rlp[5] != 0x11 || binary.BigEndian.Uint16(rlp[14:]) != 3000 {
		t.Fatalf("features % x", rlp)
	}
	if h.m.Read(0xF9, 128, 2)[0] != 30 {
		t.Fatal("product ID not on page 0xF9")
	}
}

func TestFwNoManagementWithoutOption(t *testing.T) {
	h := newFwHost(t, "X")
	if st := h.cmd(cmdFwMgmtFeatures, nil, 0); st != statusFailed {
		t.Fatalf("status 0x%02x, want unsupported", st)
	}
}

func TestFwRemote2x(t *testing.T) {
	h := newFwHost(t, "X@v2@fw0.3.1@pid34.32")
	img := image(ver(0, 2, 6), fwimage.ProductID{Major: 34, Minor: 32}, 4000)
	if st := h.download(img, 0); st != statusSuccess {
		t.Fatalf("far-end download 0x%02x", st)
	}
	if h.info(0).Banks[1].Version != [3]int{0, 2, 6} || h.m.Firmware.Banks[1].Version != [3]int{0, 3, 1} {
		t.Fatal("far-end download must touch only the far end")
	}
	// Far-end run: dport in byte 136, mode in 137; local module state untouched.
	if st := h.cmd(0x8035, []byte{0, 0, 0, 0}, 0); st != statusSuccess || h.info(0).Running != 1 {
		t.Fatalf("far-end run 0x%02x", st)
	}
	if h.m.ResetReads != 0 {
		t.Fatal("far-end run must not reset the local module")
	}
	if st := h.cmd(0x8036, []byte{0}, 0); st != statusSuccess || h.info(0).Committed != 1 {
		t.Fatalf("far-end commit 0x%02x", st)
	}
}

func TestFwRemote1xAndInfo(t *testing.T) {
	h := newFwHost(t, "X@fw0.5.15")
	// 1.x far-end start for dport 0: 0x8101.
	if st := h.cmd(0x8101, u32(100), 0); st != statusSuccess || h.info(0).Download == nil {
		t.Fatalf("1.x far-end start 0x%02x", st)
	}
	// 1.x far-end Get FW Info: 0x8100.
	if st := h.cmd(0x8100, nil, 0); st != statusSuccess {
		t.Fatalf("far-end info 0x%02x", st)
	}
	if rlp := h.m.Read(lplPage, 136, 6); rlp[0] != 0x03 || rlp[2] != 0 || rlp[3] != 5 {
		t.Fatalf("far-end info % x", rlp)
	}
}

func TestRemoteCMISRead(t *testing.T) {
	h := newFwHost(t, "PN1")
	// 0x8020 read: dport, bank, page, address, length, operation.
	if st := h.cmd(cmdRemoteCMISByte, []byte{0, 0, 0, 166, 16, 0}, 0); st != statusSuccess {
		t.Fatalf("status 0x%02x", st)
	}
	if got := string(h.m.Read(lplPage, 142, 5)); got != "SIMSN" {
		t.Fatalf("far-end serial %q", got)
	}
}

func ver(a, b, c int) fwimage.Version { return fwimage.Version{Major: a, Minor: b, Build: c} }
