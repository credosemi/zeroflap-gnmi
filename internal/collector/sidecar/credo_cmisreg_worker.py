#!/usr/bin/env python3
"""One-shot CDB worker for the Go gNMI agent on EOS, built on Arista's
supported ``CmisSmbus`` library (the library behind ``cmisReg.py``).

One process per operation: the operation is argv, the result is one JSON
object on stdout, then the process exits. The worker enters diagnostic mode,
does the whole job, and exits diagnostic mode in a ``finally`` -- diag never
spans a process boundary, and SIGTERM is turned into an exception so the
finally still runs when the Go side times the worker out.

    cdb  <controller> <page> <offset> <cmdhex> <status_reg> <blk_off> <blk_n>
        -> {"status": int, "data": hex}
    eplcdb <controller> <page> <offset> <cmdhex> <status_reg> <blk_off> <blk_n> <epl_page> <eplhex>
        -> {"status": int, "data": hex}
    read <controller> <page|-> <offset> <length>
        -> {"data": hex}
    asd1 <controller> <pwcmdhex> <0|1>
        -> {"status": int, "data": hex}
    any failure
        -> {"error": str}, exit 1

``cdb`` is a whole CDB conversation: write the command block, poll the status
byte until the in-progress bit clears, read the reply block. ``eplcdb`` is the
same conversation preceded, inside the same diag hold, by writing the EPL
payload to pages <epl_page>, <epl_page>+1, ... (128 bytes each): a firmware
Write EPL block, one worker run per block. ``read``
serves the module-identity probe. ``asd1`` is the telemetry 1.x auto-shutdown
write, under one diag hold: the Enter Password command (a whole command block
from the Go side), then bit 0 of lower page byte 65 set or cleared with its
other bits kept; it returns the password status and byte 65 read back. Byte 65
is the only lower-page byte this worker writes.
"""

import json
import signal
import sys
import time

from CmisSmbus import SmbusBroker

# CMIS lower memory is bytes 0..127 (page-independent); upper memory is
# 128..255, selected by writing the page number to byte 127.
_UPPER_BASE = 128
_PAGE_SELECT_REG = 127
# CDB completion: poll the status byte until the in-progress bit clears. The
# reg-8 block-complete flag is clear-on-read and XcvrAgent reads it, so it is
# not used.
_CDB_CIP = 0x80
_CDB_TIMEOUT = 10.0
_CDB_POLL = 0.02
# Block reads go through the diag SM's request object in one transaction
# (~70 ms for 128 bytes) instead of twi_rr's one RPC per byte (~15-30 ms each).
_BLOCK_MIN_LEN = 8
_BLOCK_TIMEOUT = 2.0
_BLOCK_POLL = 0.002
# asd1: CDB Enter Password, the command page and status register, and the 1.x
# auto-shutdown control (lower page byte 65, bit 0).
_CMD_ENTER_PASSWORD = b"\x00\x01"
_CDB_PAGE = 0x9F
_CDB_STATUS_REG = 37
_CDB_SUCCESS = 0x01
_ASD_REG = 65
_ASD_BIT = 0x01


class Worker:
    def __init__(self, controller):
        self._b = SmbusBroker(controller, False, False)
        self._funcs_ready = False
        # Per-cage name for the agent-side helpers (see _block_read).
        self._ns = "_credo_zf_" + "".join(ch if ch.isalnum() else "_" for ch in controller)

    # -- diagnostic mode ------------------------------------------------
    def _enter_diag(self):
        self._b.enterDiag()
        if hasattr(self._b, "diagMode") and not self._b.diagMode:
            raise RuntimeError("failed to enter diagnostic mode")
        # Arista's own knob: delay after every write so the module has
        # executed the command before the status read. 50 ms is the largest
        # supported value and covers Credo CDB execution.
        try:
            self._b.setWriteDelay("50ms")
        except Exception:
            pass

    def _exit_diag(self):
        try:
            self._b.exitDiag()
        except Exception:
            pass  # best effort; a failed exit is logged by XcvrAgent itself

    # -- register access (diag must be held) ----------------------------
    def _select_page(self, page):
        # twi_msbw, not twi_sbw: the single-byte path issues an empty
        # doRawBlockWrite that crashes XcvrAgent on this platform.
        self._b.twi_msbw(_PAGE_SELECT_REG, [page & 0xFF])

    def _read(self, page, offset, length):
        if offset >= _UPPER_BASE and page is not None:
            self._select_page(int(page))
        if length >= _BLOCK_MIN_LEN:
            data = self._block_read(offset, length)
            if data is not None:
                return data
        return bytes(self._b.twi_srr(offset, length))

    def _write(self, page, offset, data):
        if offset >= _UPPER_BASE and page is not None:
            self._select_page(int(page))
        self._b.twi_msbw(offset, list(data))

    # -- ops ------------------------------------------------------------
    def cdb(self, page, offset, cmd, status_reg, blk_off, blk_n, epl=b"", epl_page=0):
        """Run one CDB command under a short diag hold; return (status, block).

        A non-empty epl is written to the EPL pages first, under the same hold,
        so a firmware block and the command that names it are one conversation.
        """
        self._enter_diag()
        try:
            return self._cdb_held(page, offset, cmd, status_reg, blk_off, blk_n, epl, epl_page)
        finally:
            self._exit_diag()

    def _cdb_held(self, page, offset, cmd, status_reg, blk_off, blk_n, epl=b"", epl_page=0):
        """The CDB conversation itself; diag must be held."""
        for i in range(0, len(epl), _UPPER_BASE):
            self._write(epl_page + i // _UPPER_BASE, _UPPER_BASE, epl[i:i + _UPPER_BASE])
        self._write(page, offset, cmd)
        deadline = time.time() + _CDB_TIMEOUT
        while True:
            status = self._b.twi_rr(status_reg)
            if not (status & _CDB_CIP) or time.time() > deadline:
                break
            time.sleep(_CDB_POLL)
        return status, self._read(page, blk_off, blk_n)

    def read(self, page, offset, length):
        self._enter_diag()
        try:
            return self._read(page, offset, length)
        finally:
            self._exit_diag()

    def asd1(self, pw_cmd, enable):
        """1.x auto-shutdown write under one diag hold; return (password
        status, byte 65 after)."""
        if pw_cmd[:2] != _CMD_ENTER_PASSWORD:
            raise ValueError("asd1 takes an Enter Password command")
        self._enter_diag()
        try:
            status, _ = self._cdb_held(_CDB_PAGE, _UPPER_BASE, pw_cmd, _CDB_STATUS_REG, _UPPER_BASE, 8)
            if status != _CDB_SUCCESS:
                return status, b""
            cur = self._read(None, _ASD_REG, 1)[0]
            nxt = (cur | _ASD_BIT) if enable else (cur & ~_ASD_BIT & 0xFF)
            if nxt != cur:
                self._write(None, _ASD_REG, bytes([nxt]))
            return status, self._read(None, _ASD_REG, 1)
        finally:
            self._exit_diag()

    # -- block-read fast path (agent-side, via the diag SM's request) ----
    # XcvrAgent's interpreter namespace is shared by every PyClient connection,
    # so the helpers are keyed by controller: one worker per cage may be
    # running concurrently, and a fixed global name would let cage A's read
    # return cage B's buffer.
    def _block_read(self, offset, length):
        try:
            sm = self._b.ctrlSm.activeSm
            pc = sm.pyclient_
            se = sm.selfExpr_
        except Exception:
            return None
        try:
            if not self._funcs_ready:
                self._define_funcs(pc, se)
            pc.eval("%s_submit(%d,%d)" % (self._ns, offset, length))
            deadline = time.time() + _BLOCK_TIMEOUT
            while sm.eval(".smbusRequest.state") != "finished":
                if time.time() > deadline:
                    return None
                time.sleep(_BLOCK_POLL)
            hexdata = pc.eval("%s_read()" % self._ns)
            if isinstance(hexdata, str) and len(hexdata) == 2 * length:
                return bytes.fromhex(hexdata)
        except Exception:
            self._funcs_ready = False
            return None
        return None

    def _define_funcs(self, pc, se):
        # Submit one block-read op on the diag SM's own request, then copy the
        # raw buffer out via ctypes (the bridge's UTF-8 decode corrupts bytes
        # >= 0x80). stride=0 matches qRead; the Aham asserts on a mismatch
        # when it fuses a write and a read at one address.
        ns = self._ns
        pc.execute(
            "def %(ns)s_submit(_regoff,_n):\n"
            "    _addr=(0x50<<32)|_regoff\n"
            "    _R=%(se)s.smbusRequest\n"
            "    _R.state='opened'\n"
            "    _R.doMakeBlobletOp('read',_addr,'')\n"
            "    _op=_R.opq[list(_R.opq.keys())[-1]]\n"
            "    _op.count=_n; _op.addr=_addr\n"
            "    _op.accessSize=min(_n,32); _op.elementSize=1; _op.stride=0\n"
            "    _R.state='started'\n"
            "def %(ns)s_read():\n"
            "    import ctypes\n"
            "    _bf=%(se)s.smbusRequest.buf\n"
            "    return ctypes.string_at(_bf.address,int(_bf.size)).hex()\n" % {"ns": ns, "se": se}
        )
        self._funcs_ready = True


class _Terminated(Exception):
    pass


def _on_term(signum, _frame):
    # Go ends the worker with SIGTERM on timeout. Turn it into an exception so
    # an in-flight request's finally runs and the module leaves diag.
    raise _Terminated("terminated by signal %d" % signum)


def _run(argv):
    op = argv[0]
    if op == "cdb":
        if len(argv) != 8:
            raise ValueError("usage: cdb <controller> <page> <offset> <cmdhex> <status_reg> <blk_off> <blk_n>")
        w = Worker(argv[1])
        status, block = w.cdb(int(argv[2]), int(argv[3]), bytes.fromhex(argv[4]), int(argv[5]), int(argv[6]), int(argv[7]))
        return {"status": int(status), "data": bytes(block).hex()}
    if op == "eplcdb":
        if len(argv) != 10:
            raise ValueError("usage: eplcdb <controller> <page> <offset> <cmdhex> <status_reg> <blk_off> <blk_n> <epl_page> <eplhex>")
        epl = bytes.fromhex(argv[9])
        if not epl or len(epl) > 16 * _UPPER_BASE:
            raise ValueError("EPL payload of %d bytes (want 1-2048)" % len(epl))
        w = Worker(argv[1])
        status, block = w.cdb(int(argv[2]), int(argv[3]), bytes.fromhex(argv[4]), int(argv[5]), int(argv[6]), int(argv[7]),
                              epl=epl, epl_page=int(argv[8]))
        return {"status": int(status), "data": bytes(block).hex()}
    if op == "read":
        if len(argv) != 5:
            raise ValueError("usage: read <controller> <page|-> <offset> <length>")
        w = Worker(argv[1])
        page = None if argv[2] == "-" else int(argv[2])
        return {"data": bytes(w.read(page, int(argv[3]), int(argv[4]))).hex()}
    if op == "asd1":
        if len(argv) != 4 or argv[3] not in ("0", "1"):
            raise ValueError("usage: asd1 <controller> <pwcmdhex> <0|1>")
        w = Worker(argv[1])
        status, data = w.asd1(bytes.fromhex(argv[2]), argv[3] == "1")
        return {"status": int(status), "data": bytes(data).hex()}
    raise ValueError("unknown op %r" % (op,))


def main():
    signal.signal(signal.SIGTERM, _on_term)
    if len(sys.argv) < 2:
        print(json.dumps({"error": "usage: cdb|eplcdb|read ..."}), flush=True)
        return 2
    try:
        resp = _run(sys.argv[1:])
    except SystemExit:
        # SmbusBroker calls sys.exit on an unknown slot; report it as JSON so
        # the Go side logs a reason instead of a bare non-zero exit.
        print(json.dumps({"error": "cannot open controller %r" % sys.argv[2:3]}), flush=True)
        return 2
    except _Terminated:
        return 143
    except Exception as exc:
        print(json.dumps({"error": str(exc)[:300]}), flush=True)
        return 1
    print(json.dumps(resp), flush=True)
    return 0


if __name__ == "__main__":
    sys.exit(main())
