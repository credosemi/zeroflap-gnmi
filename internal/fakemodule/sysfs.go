package fakemodule

import (
	"io"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"sync"
)

// Bank is a fake sx_core sysfs tree: OpenFile serves the EEPROM nodes the
// collector's sysfs transport opens, backed by one Module per index with the
// firmware behind writes, the way the kernel driver and the cable sit behind
// the real files. It is safe for concurrent use.
type Bank struct {
	Root   string                 // tree root, e.g. /sys/module/sx_core
	Engine Engine                 // module firmware
	Models map[int]string         // module index -> part number; others are empty cages
	Fail   func(module int) error // non-nil error fails every open on that module

	mu   sync.Mutex
	mods map[int]*slot
}

type slot struct {
	mu sync.Mutex
	m  *Module
}

// NewBankFromEnv returns a Bank rooted at root, configured like mlxreg-sim from
// CREDO_SIM_MODULES and CREDO_SIM_FAIL_FILE (see EnvConfig). State lives only in
// memory.
func NewBankFromEnv(root string) *Bank {
	env := EnvConfig()
	return &Bank{Root: root, Models: env.Models, Fail: FailFile(env.FailPath)}
}

// OpenFile opens <Root>/asic0/module<N>/eeprom/pages/0/i2c-0x50/data (the
// 256-byte lower memory + page 0 image) or .../pages/<P>/data (the 128-byte
// upper page P, P >= 1). The return type is the interface literal the collector
// declares, so a Bank satisfies its sysfsFS without either package importing
// the other.
func (b *Bank) OpenFile(name string, flag int) (interface {
	io.ReaderAt
	io.WriterAt
	io.Closer
}, error) {
	if module, ok := b.parseReset(name); ok {
		if b.Fail != nil {
			if err := b.Fail(module); err != nil {
				return nil, err
			}
		}
		return &resetFile{slot: b.slot(module)}, nil
	}
	module, page, base, size, ok := b.parse(name)
	if !ok {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	if b.Fail != nil {
		if err := b.Fail(module); err != nil {
			return nil, err
		}
	}
	return &file{
		bank: b, slot: b.slot(module), index: module,
		page: page, base: base, size: size,
		writable: flag&(os.O_WRONLY|os.O_RDWR) != 0,
		readable: flag&os.O_WRONLY == 0,
	}, nil
}

func (b *Bank) parse(name string) (module, page, base, size int, ok bool) {
	rel, found := strings.CutPrefix(name, strings.TrimSuffix(b.Root, "/")+"/")
	if !found {
		return 0, 0, 0, 0, false
	}
	p := strings.Split(rel, "/")
	if len(p) < 6 || p[0] != "asic0" || p[2] != "eeprom" || p[3] != "pages" {
		return 0, 0, 0, 0, false
	}
	module, err := strconv.Atoi(strings.TrimPrefix(p[1], "module"))
	if err != nil || !strings.HasPrefix(p[1], "module") {
		return 0, 0, 0, 0, false
	}
	page, err = strconv.Atoi(p[4])
	if err != nil {
		return 0, 0, 0, 0, false
	}
	switch {
	case page == 0 && len(p) == 7 && p[5] == "i2c-0x50" && p[6] == "data":
		return module, 0, 0, 256, true
	case page > 0 && len(p) == 6 && p[5] == "data":
		return module, page, 128, 128, true
	}
	return 0, 0, 0, 0, false
}

// parseReset matches <Root>/asic0/module<N>/reset, sx_core's module reset node.
func (b *Bank) parseReset(name string) (int, bool) {
	rel, found := strings.CutPrefix(name, strings.TrimSuffix(b.Root, "/")+"/")
	if !found {
		return 0, false
	}
	p := strings.Split(rel, "/")
	if len(p) != 3 || p[0] != "asic0" || p[2] != "reset" || !strings.HasPrefix(p[1], "module") {
		return 0, false
	}
	module, err := strconv.Atoi(strings.TrimPrefix(p[1], "module"))
	return module, err == nil
}

// resetFile is moduleN/reset: writing "1" resets the module (HardReset).
type resetFile struct{ slot *slot }

func (f *resetFile) ReadAt(p []byte, off int64) (int, error) {
	if off > 0 {
		return 0, io.EOF
	}
	n := copy(p, "0\n")
	return n, nil
}

func (f *resetFile) WriteAt(p []byte, _ int64) (int, error) {
	if strings.TrimSpace(string(p)) != "1" {
		return 0, fs.ErrInvalid
	}
	f.slot.mu.Lock()
	f.slot.m.HardReset()
	f.slot.mu.Unlock()
	return len(p), nil
}

func (f *resetFile) Close() error { return nil }

// Inspect calls fn with module's state under its lock, so a test can see what
// the host did to it (for example the firmware Abort count).
func (b *Bank) Inspect(module int, fn func(*Module)) {
	s := b.slot(module)
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(s.m)
}

func (b *Bank) slot(module int) *slot {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.mods == nil {
		b.mods = map[int]*slot{}
	}
	s, ok := b.mods[module]
	if !ok {
		s = &slot{m: NewFor(module, b.Models)}
		b.mods[module] = s
	}
	return s
}

// file is one open EEPROM node: offset 0 of the file is module offset base on
// page, and it is size bytes long, like the sx_core bin attributes.
type file struct {
	bank                    *Bank
	slot                    *slot
	index, page, base, size int
	readable, writable      bool
}

func (f *file) ReadAt(p []byte, off int64) (int, error) {
	if !f.readable {
		return 0, fs.ErrPermission
	}
	if off < 0 || off >= int64(f.size) {
		return 0, io.EOF
	}
	n := min(len(p), f.size-int(off))
	f.slot.mu.Lock()
	copy(p, f.slot.m.Read(f.page, f.base+int(off), n))
	f.slot.mu.Unlock()
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (f *file) WriteAt(p []byte, off int64) (int, error) {
	if !f.writable {
		return 0, fs.ErrPermission
	}
	if off < 0 || off >= int64(f.size) {
		return 0, io.ErrShortWrite
	}
	n := min(len(p), f.size-int(off))
	f.slot.mu.Lock()
	f.bank.Engine.Write(f.slot.m, f.index, f.page, f.base+int(off), p[:n])
	f.slot.mu.Unlock()
	if n < len(p) {
		return n, io.ErrShortWrite
	}
	return n, nil
}

func (f *file) Close() error { return nil }
