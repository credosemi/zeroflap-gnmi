package fakemodule

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const testRoot = "/sys/module/sx_core"

func node(module int, page string) string {
	if page == "0" {
		return filepath.Join(testRoot, "asic0", "module"+strconv.Itoa(module), "eeprom", "pages", "0", "i2c-0x50", "data")
	}
	return filepath.Join(testRoot, "asic0", "module"+strconv.Itoa(module), "eeprom", "pages", page, "data")
}

func TestBankRejectsUnknownPaths(t *testing.T) {
	b := &Bank{Root: testRoot}
	for _, p := range []string{
		"/elsewhere/asic0/module0/eeprom/pages/0/i2c-0x50/data",
		testRoot + "/asic1/module0/eeprom/pages/0/i2c-0x50/data",
		testRoot + "/asic0/module0/eeprom/pages/0/data", // page 0 is only the i2c-0x50 image
		testRoot + "/asic0/module0/eeprom/pages/159/i2c-0x50/data",
		testRoot + "/asic0/modulex/eeprom/pages/1/data",
	} {
		if _, err := b.OpenFile(p, os.O_RDONLY); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("OpenFile(%s) = %v, want not-exist", p, err)
		}
	}
}

func TestBankReadsIdentityThroughPageZeroImage(t *testing.T) {
	b := &Bank{Root: testRoot, Models: map[int]string{1: "CFZ4D4S1M12EA1OR"}}
	f, err := b.OpenFile(node(1, "0"), os.O_RDONLY)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	if n, err := f.ReadAt(buf, 148); n != 16 || err != nil || strings.TrimSpace(string(buf)) != "CFZ4D4S1M12EA1OR" {
		t.Errorf("part number read = %d, %v, %q", n, err, buf)
	}
	one := make([]byte, 1)
	if _, err := f.ReadAt(one, 0); err != nil || one[0] != 0x19 {
		t.Errorf("identifier byte = %#x, %v", one[0], err)
	}
	if n, err := f.ReadAt(buf, 250); n != 6 || err != io.EOF {
		t.Errorf("read past the 256-byte image = %d, %v; want 6 and EOF", n, err)
	}
	if _, err := f.WriteAt(one, 0); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("write on a read-only handle = %v, want permission error", err)
	}
}

// A CDB conversation driven purely through file writes and reads, as the
// collector's sysfs transport does it, gets the firmware's reply.
func TestBankRunsCDBThroughFiles(t *testing.T) {
	b := &Bank{Root: testRoot, Models: map[int]string{0: "CFZ8D8S2M12BA1HW"}}
	cdb, err := b.OpenFile(node(0, "159"), os.O_WRONLY)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cdb.WriteAt([]byte{0x80, 0x00, 10: 1, 15: 0}, 0); err != nil { // offset 128 of page 0x9F
		t.Fatal(err)
	}
	image, _ := b.OpenFile(node(0, "0"), os.O_RDONLY)
	status := make([]byte, 1)
	image.ReadAt(status, 37)
	if status[0] != statusSuccess {
		t.Fatalf("status = %#x, want success", status[0])
	}
	reply, _ := b.OpenFile(node(0, "159"), os.O_RDONLY)
	hdr := make([]byte, 2)
	reply.ReadAt(hdr, 6) // offsets 134..135
	rlp := make([]byte, hdr[0])
	reply.ReadAt(rlp, 8) // offset 136
	if hdr[0] != 112 || hdr[1] != CheckCode(rlp) || rlp[106] != 1 {
		t.Errorf("reply len %d chk %#x dport %d, want 112, matching check-code, dport 1", hdr[0], hdr[1], rlp[106])
	}
}

func TestBankFailFailsOpensForListedModule(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fail")
	b := &Bank{Root: testRoot, Fail: FailFile(path)}
	if _, err := b.OpenFile(node(1, "159"), os.O_RDONLY); err != nil {
		t.Fatalf("before the fault: %v", err)
	}
	if err := os.WriteFile(path, []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := b.OpenFile(node(1, "159"), os.O_RDONLY); err == nil || !strings.Contains(err.Error(), "simulated failure") {
		t.Errorf("listed module open = %v, want simulated failure", err)
	}
	if _, err := b.OpenFile(node(0, "159"), os.O_RDONLY); err != nil {
		t.Errorf("unlisted module open = %v", err)
	}
}

// Each module keeps its own state across opens: a reset on module 0 must not
// touch module 1.
func TestBankKeepsPerModuleState(t *testing.T) {
	b := &Bank{Root: testRoot, Models: map[int]string{0: "A", 1: "B"}}
	w, _ := b.OpenFile(node(0, "159"), os.O_WRONLY)
	w.WriteAt([]byte{0x80, 0x01}, 0) // reset counters on module 0
	if m0, m1 := b.slot(0).m, b.slot(1).m; m0.LinkDown != 0 || m1.LinkDown != 2 {
		t.Errorf("link-down counters = %d, %d; want 0 (reset) and 2 (untouched)", m0.LinkDown, m1.LinkDown)
	}
}
