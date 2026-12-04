package collector

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeCmisRegPython stands in for python3 running credo_cmisreg_worker.py: it
// logs its argv and prints the JSON the real worker would. The script path is
// argv[1]; the op follows.
func fakeCmisRegPython(t *testing.T) (python, logPath string) {
	t.Helper()
	dir := t.TempDir()
	logPath = filepath.Join(dir, "calls.log")
	python = filepath.Join(dir, "python3")
	script := `#!/bin/sh
shift                       # drop the script path
echo "$@" >> "` + logPath + `"
case "$1" in
  cdb|eplcdb)
    # $2 ctl $3 page $4 offset $5 cmdhex $6 status_reg $7 blk_off $8 blk_n
    cmdid=$(printf %s "$5" | cut -c1-4)
    # block: CMDID, 4 zero bytes, rlplen=4, chk=~(1+2+3+4)=0xf5, rlp 01020304, zero fill
    blk="${cmdid}00000000""04f5""01020304"
    n=$(( $8 * 2 - ${#blk} )); pad=$(printf '%*s' "$n" '' | tr ' ' 0)
    echo "{\"status\": 1, \"data\": \"${blk}${pad}\"}" ;;
  read)
    n=$5; out=""; i=0; while [ $i -lt $n ]; do out="${out}ab"; i=$((i+1)); done
    echo "{\"data\": \"$out\"}" ;;
  busy)
    echo '{"error": "controller busy: activeSm=diagSm"}'; exit 1 ;;
  ports)
    # sonic: index 1 has an optoe EEPROM path ($OPTOE_PATH), index 16 does not;
    # $PORTS_FAIL makes the lookup fail as a missing sonic_platform would
    if [ -n "$PORTS_FAIL" ]; then echo '{"error": "No module named sonic_platform"}'; exit 1; fi
    echo '{"paths": {"1": "'"$OPTOE_PATH"'", "16": null}}' ;;
  *) echo "bad op" >&2; exit 3 ;;
esac
`
	if err := os.WriteFile(python, []byte(script), 0o755); err != nil {
		t.Fatalf("write stub: %v", err)
	}
	return python, logPath
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

func newTestCmisReg(t *testing.T) (*cmisRegTransport, string) {
	t.Helper()
	python, logPath := fakeCmisRegPython(t)
	tr, err := newCmisRegTransport(python, "", 10*time.Second)
	if err != nil {
		t.Fatalf("newCmisRegTransport: %v", err)
	}
	t.Cleanup(tr.Close)
	return tr, logPath
}

// TestCmisRegCDBRoundTrip runs a conversation as one worker process and checks
// the status byte and reply block satisfy the CDB layer.
func TestCmisRegCDBRoundTrip(t *testing.T) {
	tr, logPath := newTestCmisReg(t)
	cmd := []byte{0x80, 0x00, 0, 0, 3, 0x7b, 0, 0, 0, 0, 0}
	win := cdbWindows{statOff: cdbStatOff, statN: cdbStatN, blkOff: cdbBlkOff, blkN: cdbBlkN}

	st, blk, err := tr.cdbCommand(context.Background(), 15, cdbLPLPage, 128, cmd, win)
	if err != nil {
		t.Fatalf("cdbCommand: %v", err)
	}
	if len(st) != 1 || st[0] != cdbSuccess {
		t.Fatalf("status = %x, want 0x01", st)
	}
	if rlp, err := newCDBSession(tr, 15).validateReply(cmd, blk); err != nil || len(rlp) != 4 {
		t.Fatalf("validateReply: %v (rlp %x)", err, rlp)
	}
	lines := readLines(t, logPath)
	if len(lines) != 1 {
		t.Fatalf("want exactly one worker run per conversation, got %d: %v", len(lines), lines)
	}
	want := "cdb Ethernet16 159 128 8000000003" // op, cage, page, offset, cmd prefix
	if !strings.HasPrefix(lines[0], want) || !strings.HasSuffix(lines[0], " 37 128 128") {
		t.Errorf("worker argv = %q, want prefix %q and status/blk window 37 128 128", lines[0], want)
	}
}

// TestCmisRegReadIdentityShape asserts the identity probe's lower-page read is
// one process with the page omitted ("-"), and an upper-page read includes it.
func TestCmisRegReadIdentityShape(t *testing.T) {
	tr, logPath := newTestCmisReg(t)
	ctx := context.Background()
	if b, err := tr.read(ctx, 0, 0, 0, 90); err != nil || len(b) != 90 {
		t.Fatalf("lower read: %v (%d bytes)", err, len(b))
	}
	if b, err := tr.read(ctx, 0, 0, 129, 53); err != nil || len(b) != 53 {
		t.Fatalf("upper read: %v (%d bytes)", err, len(b))
	}
	lines := readLines(t, logPath)
	if len(lines) != 2 || lines[0] != "read Ethernet1 - 0 90" || lines[1] != "read Ethernet1 0 129 53" {
		t.Errorf("argv = %v", lines)
	}
}

// TestCmisRegWorkerErrorIsTransportError asserts a worker that reports an
// error (JSON on stdout, non-zero exit) surfaces as a retryable transportError
// carrying the worker's message.
func TestCmisRegWorkerErrorIsTransportError(t *testing.T) {
	tr, _ := newTestCmisReg(t)
	_, err := tr.run(context.Background(), "busy")
	var te *transportError
	if err == nil || !asTransportError(err, &te) || !strings.Contains(te.msg, "controller busy") {
		t.Fatalf("want transportError with worker message, got %v", err)
	}
}

func TestCmisRegWriteUnsupported(t *testing.T) {
	tr, logPath := newTestCmisReg(t)
	if err := tr.write(context.Background(), 0, cdbLPLPage, 128, []byte{1}); err == nil {
		t.Fatal("write: want error")
	}
	if _, err := os.Stat(logPath); err == nil {
		t.Error("write must not spawn a worker")
	}
}

func TestCmisRegControllerName(t *testing.T) {
	if got := (&cmisRegTransport{}).controller(15); got != "Ethernet16" {
		t.Errorf("fixed controller(15) = %q", got)
	}
	if got := (&cmisRegTransport{linecard: "6"}).controller(15); got != "Ethernet6/16" {
		t.Errorf("modular controller(15) = %q", got)
	}
}

func asTransportError(err error, target **transportError) bool {
	te, ok := err.(*transportError)
	if ok {
		*target = te
	}
	return ok
}

// A firmware block is ONE worker run (one diag hold): its EPL pages and
// the Write EPL command that names them go together as eplcdb.
func TestCmisRegEPLOneWorkerRunPerBlock(t *testing.T) {
	tr, logPath := newTestCmisReg(t)
	s := newCDBSession(tr, 4)
	for i, addr := range []int{0x800, 0x1000} {
		if err := s.fwWriteEPL(context.Background(), fwTarget{}, addr, bytes.Repeat([]byte{byte(i + 1)}, fwBlockSize), 0); err != nil {
			t.Fatalf("block %d: %v", i, err)
		}
	}
	lines := readLines(t, logPath)
	if len(lines) != 2 {
		t.Fatalf("%d worker runs, want one per block", len(lines))
	}
	for i, l := range lines {
		f := strings.Fields(l)
		if len(f) != 10 || f[0] != "eplcdb" || f[1] != "Ethernet5" || !strings.HasPrefix(f[4], "01040800") ||
			f[8] != "160" || len(f[9]) != 2*fwBlockSize {
			t.Fatalf("run %d argv %.120q", i, l)
		}
	}
}
