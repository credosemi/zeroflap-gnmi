// Direct register access through an optoe EEPROM device file -- the file that
// sonic-platform-base's SfpOptoeBase.read_eeprom / write_eeprom open. The
// platform API tells us each module's path once (see transport_sonic.go); from
// then on every op is a pread/pwrite from Go with no interpreter involved.
//
// optoe presents a module as one linear image: bytes 0..127 are lower memory,
// 128..255 upper page 0, and upper page P is at P*128 + 128..255. The driver
// does the page select inside each read/write syscall under the device mutex
// and restores page 0 afterwards, so one syscall is atomic against xcvrd's
// own accesses; a multi-op CDB conversation is serialised by the collector's
// per-module lock and validated by the CDB layer (CMDID readback, check code).
package collector

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"
)

const (
	optoePageSize    = 128
	optoePageSelReg  = 127
	optoeCDBCIP      = 0x80 // CDB status reg bit 7: command in progress
	optoeCDBSettle   = 5 * time.Millisecond
	optoeCDBPoll     = 10 * time.Millisecond
	optoeCDBPollMax  = 50 * time.Millisecond
	optoeCDBTimeout  = 10 * time.Second
	optoeCDBBusyWait = 2 * time.Second
	optoeCDBCmdIDLen = 2
)

// optoeOffset maps a CMIS (page, offset) to the linear file offset.
func optoeOffset(page, offset int) int64 {
	if offset < optoePageSize {
		return int64(offset)
	}
	return int64(page*optoePageSize + offset)
}

// optoeTransport reads and writes optoe EEPROM files by path. It carries no
// module table itself: the SONiC transport resolves module -> path and calls
// these per op. How many run at once is bounded by the collector's op slots
// (-concurrency), as for every transport.
type optoeTransport struct {
	fs sysfsFS
}

func (t *optoeTransport) readAt(path string, page, offset, length int) ([]byte, error) {
	f, err := t.fs.OpenFile(path, os.O_RDONLY)
	if err != nil {
		return nil, &transportError{fmt.Sprintf("optoe open %s: %v", path, err)}
	}
	defer f.Close()
	buf := make([]byte, length)
	pos := optoeOffset(page, offset)
	n, err := f.ReadAt(buf, pos)
	if n == length {
		return buf, nil
	}
	if err == nil || err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return nil, &transportError{fmt.Sprintf("optoe read %s@%d (%d/%d): %v", path, pos, n, length, err)}
}

func (t *optoeTransport) writeAt(path string, page, offset int, data []byte) error {
	f, err := t.fs.OpenFile(path, os.O_WRONLY)
	if err != nil {
		return &transportError{fmt.Sprintf("optoe open %s: %v", path, err)}
	}
	defer f.Close()
	pos := optoeOffset(page, offset)
	n, err := f.WriteAt(data, pos)
	if err != nil {
		return &transportError{fmt.Sprintf("optoe write %s@%d: %v", path, pos, err)}
	}
	if n != len(data) {
		return &transportError{fmt.Sprintf("optoe short write %s@%d (%d/%d)", path, pos, n, len(data))}
	}
	return nil
}

// read serves a (page, offset, length) register read. For upper page 0 it
// first makes sure the module's page register really is 0: optoe skips the
// page select for page 0, and a module left on another page (a CDB tenant
// whose restore write was NACKed while the module was busy) would return that
// page's bytes instead. This mirrors SfpOptoeBase.read_eeprom.
func (t *optoeTransport) read(ctx context.Context, path string, page, offset, length int) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if offset >= optoePageSize && page == 0 {
		cur, err := t.readAt(path, 0, optoePageSelReg, 1)
		if err != nil {
			return nil, err
		}
		if cur[0] != 0 {
			if err := t.writeAt(path, 0, optoePageSelReg, []byte{0}); err != nil {
				return nil, err
			}
		}
	}
	return t.readAt(path, page, offset, length)
}

// cdbCommand runs one CDB conversation: wait for any command another tenant
// has in flight, write the command, poll the status byte until the
// in-progress bit clears, read the reply block.
//
// The payload is written before the CMDID. The module starts executing when
// byte 129 is written, and optoe may split a multi-byte write into
// single-byte I2C transactions (write_max=1), so a single write of the whole
// block would trigger the command before its payload had landed.
func (t *optoeTransport) cdbCommand(ctx context.Context, path string, page, offset int, cmd []byte, win cdbWindows) ([]byte, []byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}

	status := func() (byte, error) {
		b, err := t.readAt(path, 0, win.statOff, 1)
		if err != nil {
			return 0, err
		}
		return b[0], nil
	}

	deadline := time.Now().Add(optoeCDBBusyWait)
	for {
		st, err := status()
		if err != nil {
			return nil, nil, err
		}
		if st&optoeCDBCIP == 0 {
			break
		}
		if time.Now().After(deadline) {
			return nil, nil, &transportError{"optoe: CDB busy: another tenant's command is in flight"}
		}
		if !sleepCtx(ctx, optoeCDBPoll) {
			return nil, nil, ctx.Err()
		}
	}

	if len(cmd) > optoeCDBCmdIDLen {
		if err := t.writeAt(path, page, offset+optoeCDBCmdIDLen, cmd[optoeCDBCmdIDLen:]); err != nil {
			return nil, nil, err
		}
	}
	if err := t.writeAt(path, page, offset, cmd[:min(len(cmd), optoeCDBCmdIDLen)]); err != nil {
		return nil, nil, err
	}

	if !sleepCtx(ctx, optoeCDBSettle) {
		return nil, nil, ctx.Err()
	}
	deadline = time.Now().Add(optoeCDBTimeout)
	interval := optoeCDBPoll
	var st byte
	for {
		var err error
		if st, err = status(); err != nil {
			return nil, nil, err
		}
		if st&optoeCDBCIP == 0 || time.Now().After(deadline) {
			break
		}
		if !sleepCtx(ctx, interval) {
			return nil, nil, ctx.Err()
		}
		interval = min(interval*3/2, optoeCDBPollMax)
	}
	blk, err := t.readAt(path, page, win.blkOff, win.blkN)
	if err != nil {
		return nil, nil, err
	}
	return []byte{st}, blk, nil
}
