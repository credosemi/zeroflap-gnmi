package collector

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// sysfsModuleRoot is the NVIDIA sx_core SDK transceiver tree. Module indexing
// matches mlxreg's 0-based module number (mlxreg module N == sysfs moduleN).
const sysfsModuleRoot = "/sys/module/sx_core"

// sysfsAvailable reports whether the sx_core EEPROM sysfs tree is present, so
// the low-level access path can be used instead of spawning mlxreg per op. It
// looks for a page-0 EEPROM data node under asic0; that node exists whenever the
// SDK exposes a module slot, independent of cable presence. A missing tree (a
// non-Spectrum host or an unloaded SDK) returns false so the caller falls back
// to mlxreg.
func sysfsAvailable() bool {
	if fi, err := os.Stat(sysfsModuleRoot); err != nil || !fi.IsDir() {
		return false
	}
	for m := 0; m < 64; m++ {
		p := filepath.Join(sysfsModuleRoot, "asic0", fmt.Sprintf("module%d", m), "eeprom", "pages", "0", "i2c-0x50", "data")
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

// sysfsFile is an open sysfs EEPROM node. It is an alias of an unnamed interface
// so implementations in other packages (the simsysfs fake) satisfy sysfsFS by
// returning the identical interface literal, without importing this package.
type sysfsFile = interface {
	io.ReaderAt
	io.WriterAt
	io.Closer
}

// sysfsFS opens sysfs nodes. Production uses the real filesystem; the simsysfs
// build tag and tests substitute a fake module behind the same paths.
type sysfsFS interface {
	OpenFile(name string, flag int) (sysfsFile, error)
}

type osFS struct{}

func (osFS) OpenFile(name string, flag int) (sysfsFile, error) {
	f, err := os.OpenFile(name, flag, 0)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// defaultSysfsFS is the file access a new Collector uses for sysfs.
var defaultSysfsFS sysfsFS = osFS{}

// sysfsTransport does MCIA-equivalent access through the sx_core sysfs EEPROM
// tree instead of spawning mlxreg per op:
//
//	/sys/module/sx_core/asic<A>/module<N>/eeprom/pages/<page>/data
//	                                              .../pages/0/i2c-0x50/data
//
// The driver serialises each page access to the module over I2C, so a single
// read/write is atomic; the multi-op CDB command sequence is serialised by the
// module's worker, and how many modules are on the bus at once is the
// collector's op slot (-concurrency). Reads/writes to page 0x9F drive the
// Credo CDB exactly as the mlxreg path does. It must run as root.
type sysfsTransport struct {
	asic int
	root string  // tree root, sysfsModuleRoot outside tests
	fs   sysfsFS // file access, osFS outside tests and simsysfs builds
}

func newSysfsTransport(asic int, root string, fs sysfsFS) *sysfsTransport {
	return &sysfsTransport{asic: asic, root: root, fs: fs}
}

// pagePath maps a (module, page, offset) access to the sysfs data file and the
// byte position within it. Lower memory (offset < 128) and upper page 0 both
// live in the 256-byte pages/0/i2c-0x50/data image addressed by absolute
// offset; every other upper page uses its 128-byte pages/<page>/data file where
// byte 0 is offset 128. Reads never straddle the 128-byte boundary (the CDB
// layer forces lower reads to page 0 and keeps upper reads at offset >= 128).
func (t *sysfsTransport) pagePath(module, page, offset int) (string, int64) {
	base := fmt.Sprintf("%s/asic%d/module%d/eeprom/pages", t.root, t.asic, module)
	if offset < 128 || page == 0 {
		return filepath.Join(base, "0", "i2c-0x50", "data"), int64(offset)
	}
	return filepath.Join(base, fmt.Sprintf("%d", page), "data"), int64(offset - 128)
}

func (t *sysfsTransport) read(ctx context.Context, module, page, offset, length int) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	path, pos := t.pagePath(module, page, offset)
	f, err := t.fs.OpenFile(path, os.O_RDONLY)
	if err != nil {
		return nil, &transportError{fmt.Sprintf("sysfs open %s: %v", path, err)}
	}
	defer f.Close()

	buf := make([]byte, length)
	n, err := f.ReadAt(buf, pos)
	if n == length {
		return buf, nil
	}
	if err == nil || err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return nil, &transportError{fmt.Sprintf("sysfs read %s@%d (%d/%d): %v", path, pos, n, length, err)}
}

func (t *sysfsTransport) write(ctx context.Context, module, page, offset int, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	path, pos := t.pagePath(module, page, offset)
	f, err := t.fs.OpenFile(path, os.O_WRONLY)
	if err != nil {
		return &transportError{fmt.Sprintf("sysfs open %s: %v", path, err)}
	}
	defer f.Close()

	n, err := f.WriteAt(data, pos)
	if err != nil {
		return &transportError{fmt.Sprintf("sysfs write %s@%d: %v", path, pos, err)}
	}
	if n != len(data) {
		return &transportError{fmt.Sprintf("sysfs short write %s@%d (%d/%d)", path, pos, n, len(data))}
	}
	return nil
}

// moduleResetter is a transport that can reset a module from the host: the
// module reboots, loads its committed image and the switch powers it up.
type moduleResetter interface {
	resetModule(ctx context.Context, module int) error
}

// resetModule writes 1 to sx_core's moduleN/reset. The Spectrum firmware then
// powers the module up from scratch; it boots its committed image.
func (t *sysfsTransport) resetModule(ctx context.Context, module int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	path := fmt.Sprintf("%s/asic%d/module%d/reset", t.root, t.asic, module)
	f, err := t.fs.OpenFile(path, os.O_WRONLY)
	if err != nil {
		return &transportError{fmt.Sprintf("sysfs open %s: %v", path, err)}
	}
	defer f.Close()
	if _, err := f.WriteAt([]byte("1\n"), 0); err != nil {
		return &transportError{fmt.Sprintf("sysfs write %s: %v", path, err)}
	}
	return nil
}
