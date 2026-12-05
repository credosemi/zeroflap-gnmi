// EOS cmisReg transport (the only EOS transport for now): every operation is one
// run of a short Python worker built on Arista's supported CmisSmbus library
// -- the same library behind cmisReg.py. The worker enters diagnostic mode,
// does the whole job (for a CDB conversation: write command, poll status,
// read reply), exits diagnostic mode in a finally, prints one JSON object and
// exits. Diag never spans a process boundary, so there is nothing here to
// track, hold or guard; a crashed worker takes its diag hold with it.
//
// Cost is ~1 s per operation for interpreter start + CmisSmbus import, which
// is the same price cmisReg.py pays per register op -- but a conversation is
// one process here rather than three.
package collector

import (
	"context"
	_ "embed"
	"encoding/hex"
	"fmt"
	"strconv"
	"time"
)

//go:embed sidecar/credo_cmisreg_worker.py
var cmisRegWorkerSource []byte

// cmisRegWorkerTimeout bounds one worker run. A run is a whole conversation
// plus two diagnostic-mode transitions, each of which waits its turn on the
// switch's shared SMBus arbiter behind every other cage; with every module
// collecting that is tens of seconds, far more than a single register op. On
// timeout the worker gets SIGTERM, which it turns into an exception so its
// finally block still exits diag; the kill follows only if that fails.
const cmisRegWorkerTimeout = 90 * time.Second

// cmisRegTransport implements registerTransport and cdbTransport by running
// the embedded worker once per operation (workerRunner owns the process
// lifecycle). How many run at once is bounded by the collector's op slot
// (-concurrency), so the box never forks more interpreters than it can absorb.
//
// A worker holds diagnostic mode while it runs, so a worker that outlives the
// daemon leaves its module stuck in diag. workerRunner guards against that:
// every worker gets PR_SET_PDEATHSIG so the kernel sends it SIGTERM if the
// daemon dies, and Close() SIGTERMs any still-running workers and waits for
// them. The worker turns SIGTERM into an exception so its finally block exits
// diag.
type cmisRegTransport struct {
	*workerRunner
	linecard string
}

// newCmisRegTransport extracts the worker script. opTimeout is unused for the
// worker itself (see cmisRegWorkerTimeout).
func newCmisRegTransport(python, linecard string, _ time.Duration) (*cmisRegTransport, error) {
	r, err := newWorkerRunner("cmisreg worker", python, "credo_cmisreg_worker.py", cmisRegWorkerSource, cmisRegWorkerTimeout)
	if err != nil {
		return nil, err
	}
	return &cmisRegTransport{workerRunner: r, linecard: linecard}, nil
}

// controller maps a 0-based module index to the EOS cage name.
func (t *cmisRegTransport) controller(module int) string {
	port := module + 1
	if t.linecard != "" {
		return fmt.Sprintf("Ethernet%s/%d", t.linecard, port)
	}
	return fmt.Sprintf("Ethernet%d", port)
}

func (t *cmisRegTransport) read(ctx context.Context, module, page, offset, length int) ([]byte, error) {
	pageArg := "-"
	if offset >= 128 {
		pageArg = strconv.Itoa(page)
	}
	r, err := t.run(ctx, "read", t.controller(module), pageArg, strconv.Itoa(offset), strconv.Itoa(length))
	if err != nil {
		return nil, err
	}
	b, err := hex.DecodeString(r.Data)
	if err != nil {
		return nil, &transportError{"cmisreg worker: bad hex: " + err.Error()}
	}
	if len(b) != length {
		return nil, &transportError{fmt.Sprintf("cmisreg worker: short read %d/%d", len(b), length)}
	}
	return b, nil
}

// write is deliberately unsupported: every CDB conversation goes through
// cdbCommand (a firmware EPL block through eplCommand, pages and command in one
// diag hold), and nothing else writes module registers. A future caller gets a
// clear error rather than a write outside a diag-bracketed conversation.
func (t *cmisRegTransport) write(context.Context, int, int, int, []byte) error {
	return &transportError{"cmisreg: standalone writes are not supported; use a CDB conversation"}
}

// asdV1Write runs the 1.x auto-shutdown write (asdV1Transport) as one worker
// process under one diag hold: Enter Password, a read-modify-write of bit 0 of
// lower page byte 65, and the byte read back. Standalone writes stay refused.
func (t *cmisRegTransport) asdV1Write(ctx context.Context, module int, pw []byte, enable bool) (byte, error) {
	en := "0"
	if enable {
		en = "1"
	}
	r, err := t.run(ctx, "asd1", t.controller(module), hex.EncodeToString(pw), en)
	return asdV1Reply("cmisreg worker", r, err)
}

// supportsCDB reports that the worker runs a whole CDB conversation under its
// own diag hold.
func (t *cmisRegTransport) supportsCDB() bool { return true }

// cdbCommand runs one CDB conversation as one worker process and returns the
// final status byte and the reply block.
func (t *cmisRegTransport) cdbCommand(ctx context.Context, module, page, offset int, cmd []byte, win cdbWindows) ([]byte, []byte, error) {
	r, err := t.run(ctx, "cdb", t.controller(module), strconv.Itoa(page), strconv.Itoa(offset), hex.EncodeToString(cmd),
		strconv.Itoa(win.statOff), strconv.Itoa(win.blkOff), strconv.Itoa(win.blkN))
	return t.cdbResult(r, err, win)
}

// eplCommand runs a firmware Write EPL block as one worker process: under one
// diag hold it writes epl to pages eplPage onward (128 bytes each), then runs
// the CDB conversation for cmd. Standalone writes stay refused (write); the EPL
// pages are only written as part of the command that names them.
func (t *cmisRegTransport) eplCommand(ctx context.Context, module, eplPage int, epl []byte, page, offset int, cmd []byte, win cdbWindows) ([]byte, []byte, error) {
	r, err := t.run(ctx, "eplcdb", t.controller(module), strconv.Itoa(page), strconv.Itoa(offset), hex.EncodeToString(cmd),
		strconv.Itoa(win.statOff), strconv.Itoa(win.blkOff), strconv.Itoa(win.blkN),
		strconv.Itoa(eplPage), hex.EncodeToString(epl))
	return t.cdbResult(r, err, win)
}

// cdbResult decodes a cdb / eplcdb worker reply into the status byte and block.
func (t *cmisRegTransport) cdbResult(r workerReply, err error, win cdbWindows) ([]byte, []byte, error) {
	if err != nil {
		return nil, nil, err
	}
	if r.Status == nil {
		return nil, nil, &transportError{"cmisreg worker: cdb reply missing status"}
	}
	b, err := hex.DecodeString(r.Data)
	if err != nil {
		return nil, nil, &transportError{"cmisreg worker: bad hex: " + err.Error()}
	}
	if len(b) != win.blkN {
		return nil, nil, &transportError{fmt.Sprintf("cmisreg worker: short cdb read %d/%d", len(b), win.blkN)}
	}
	return []byte{byte(*r.Status)}, b, nil
}
