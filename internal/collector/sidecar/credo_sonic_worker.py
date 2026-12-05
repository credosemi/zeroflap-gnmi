#!/usr/bin/env python3
"""One-shot CDB worker for the Go gNMI agent on SONiC.

Register access goes through the platform API every SONiC platform must
implement -- ``SfpBase.read_eeprom`` / ``write_eeprom``, the same calls
``sfputil read-eeprom`` / ``write-eeprom`` make. Page and bank selection, the
I2C path and locking against the platform's own transceiver daemon (xcvrd) are
the platform driver's job (optoe does it in-kernel, under the device mutex,
per call); this worker never opens an I2C or sysfs path of its own.

One process per operation: the operation is argv, the result is one JSON
object on stdout, then the process exits.

    ports
        -> {"paths": {"<index>": "<eeprom path>" | null, ...}}
    cdb  <sfp> <page> <offset> <cmdhex> <status_reg> <blk_off> <blk_n>
        -> {"status": int, "data": hex}
    eplcdb <sfp> <page> <offset> <cmdhex> <status_reg> <blk_off> <blk_n> <epl_page> <eplhex>
        -> {"status": int, "data": hex}
    read <sfp> <page|-> <offset> <length>
        -> {"data": hex}
    asd1 <sfp> <pwcmdhex> <0|1>
        -> {"status": int, "data": hex}
    any failure
        -> {"error": str}, exit 1

``<sfp>`` is either the platform's SFP index as ``ChassisBase.get_sfp`` numbers it
or an EEPROM path previously returned by ``ports``.

Importing ``sonic_platform`` costs ~0.7 s of CPU (it loads every platform
definition, redis, yaml, ...) and dominates a per-op process. On platforms
whose Sfp is a ``SfpOptoeBase`` (sonic-platform-base's own optoe
implementation of read_eeprom / write_eeprom), the only platform-specific
piece is ``get_eeprom_path()``. ``ports`` resolves those once through the full
platform API and the Go side then accesses those files directly, so this
worker only runs per op for modules without a path (the full-import fallback).
A path argument is still accepted: it imports only ``sonic_platform_base``
(~90 ms) and runs the same inherited read_eeprom / write_eeprom code.

``cdb`` is a whole CDB conversation: wait for any command another tenant has
in flight to finish, write the command block, poll the status byte until the
in-progress bit clears, read the reply block. ``eplcdb`` is a firmware Write EPL
block: the same conversation with the block's data written first to the EPL
pages 0xA0..0xAF (upper half), the only pages this worker ever writes outside a
command. ``read`` serves the module-identity probe. ``asd1`` is the telemetry
1.x auto-shutdown write: the Enter Password command (a whole command block
from the Go side), then bit 0 of lower page byte 65 set or cleared with its
other bits kept; it returns the password status and byte 65 read back. Byte
65 is a Credo vendor control, not one of xcvrd's CMIS control registers, and
the only lower-page byte this worker writes.
"""

import json
import signal
import sys
import time

# Firmware EPL staging pages: the only pages written outside a command block.
_EPL_FIRST_PAGE = 0xA0
_EPL_PAGES = 16

# CMIS lower memory is bytes 0..127 (page-independent); upper memory is
# 128..255, addressed to the platform API linearly as page*128 + offset.
_UPPER_BASE = 128
_PAGE_SIZE = 128
# CDB completion: poll the status byte until the in-progress bit clears. The
# reg-8 block-complete flag is clear-on-read and xcvrd consumes it, so it is
# not used.
_CDB_CIP = 0x80
_CDB_SETTLE = 0.005
_CDB_TIMEOUT = 10.0
_CDB_POLL = 0.02
# Before writing, a command already in progress belongs to another tenant
# (xcvrd's firmware-info read, sfputil firmware ...). Wait for it rather than
# clobber it.
_BUSY_WAIT = 2.0
_CMDID_LEN = 2
# asd1: CDB Enter Password, the command page and status register, and the 1.x
# auto-shutdown control (lower page byte 65, bit 0).
_CMD_ENTER_PASSWORD = b"\x00\x01"
_CDB_PAGE = 0x9F
_CDB_STATUS_REG = 37
_CDB_SUCCESS = 0x01
_ASD_REG = 65
_ASD_BIT = 0x01


def _linear(page, offset):
    if offset < _UPPER_BASE or page is None:
        return offset
    return int(page) * _PAGE_SIZE + offset


def _chassis():
    from sonic_platform.platform import Platform
    return Platform().get_chassis()


def _open_sfp(arg):
    """An SfpBase for <sfp>: a cached EEPROM path (light import) or an index."""
    if arg.startswith("/"):
        from sonic_platform_base.sonic_xcvr.sfp_optoe_base import SfpOptoeBase

        class _PathSfp(SfpOptoeBase):
            def __init__(self, path):
                SfpOptoeBase.__init__(self)
                self._path = path

            def get_eeprom_path(self):
                return self._path

        return _PathSfp(arg)
    index = int(arg)
    sfp = _chassis().get_sfp(index)
    if sfp is None:
        raise ValueError("no SFP at index %d" % index)
    return sfp


def _ports():
    """EEPROM path per SFP, keyed by the index get_sfp takes for it (the same
    index the per-op path and xcvrd use), or null where the platform's Sfp is
    not optoe-based (those take the full-import path per op).

    get_sfp counts from 0 on some platforms and from 1 on others (and a list
    position in get_all_sfps() matches neither everywhere), so every index from
    0 to the SFP count is asked; the daemon picks the base from CONFIG_DB.
    """
    try:
        from sonic_platform_base.sonic_xcvr.sfp_optoe_base import SfpOptoeBase
    except Exception:
        SfpOptoeBase = None
    chassis = _chassis()
    out = {}
    for i in range(len(chassis.get_all_sfps()) + 1):
        try:
            sfp = chassis.get_sfp(i)
        except Exception:
            continue
        if sfp is None:
            continue
        path = None
        if SfpOptoeBase is not None and isinstance(sfp, SfpOptoeBase):
            try:
                p = sfp.get_eeprom_path()
                if isinstance(p, str) and p.startswith("/"):
                    path = p
            except Exception:
                path = None
        out[str(i)] = path
    return {"paths": out}


class Worker:
    def __init__(self, sfp_arg):
        self._sfp = _open_sfp(sfp_arg)

    # -- register access ---------------------------------------------------
    def _read(self, page, offset, length):
        data = self._sfp.read_eeprom(_linear(page, offset), length)
        if data is None or len(data) != length:
            raise RuntimeError("read_eeprom(page=%s, offset=%d, n=%d) failed" % (page, offset, length))
        return bytes(data)

    def _write(self, page, offset, data):
        if not self._sfp.write_eeprom(_linear(page, offset), len(data), bytearray(data)):
            raise RuntimeError("write_eeprom(page=%s, offset=%d, n=%d) failed" % (page, offset, len(data)))

    def _status(self, status_reg):
        return self._read(None, status_reg, 1)[0]

    # -- ops ---------------------------------------------------------------
    def cdb(self, page, offset, cmd, status_reg, blk_off, blk_n, epl=b"", epl_page=_EPL_FIRST_PAGE):
        """Run one CDB command; return (status, block). A non-empty epl is a
        firmware block's data, written to the EPL pages before the command."""
        if epl and (epl_page < _EPL_FIRST_PAGE or epl_page + (len(epl) + _PAGE_SIZE - 1) // _PAGE_SIZE > _EPL_FIRST_PAGE + _EPL_PAGES):
            raise ValueError("EPL data must stay within pages 0xA0..0xAF")
        deadline = time.time() + _BUSY_WAIT
        while self._status(status_reg) & _CDB_CIP:
            if time.time() > deadline:
                raise RuntimeError("CDB busy: another tenant's command is in flight")
            time.sleep(_CDB_POLL)
        for i in range(0, len(epl), _PAGE_SIZE):
            self._write(epl_page + i // _PAGE_SIZE, _UPPER_BASE, epl[i:i + _PAGE_SIZE])
        # Payload first, CMDID last: the module starts executing when byte 129
        # is written, and platform drivers may split a multi-byte write into
        # single-byte transactions (optoe write_max=1), so a one-shot write
        # of the whole block would trigger the command before its payload
        # had landed.
        if len(cmd) > _CMDID_LEN:
            self._write(page, offset + _CMDID_LEN, cmd[_CMDID_LEN:])
        self._write(page, offset, cmd[:_CMDID_LEN])
        time.sleep(_CDB_SETTLE)
        deadline = time.time() + _CDB_TIMEOUT
        while True:
            status = self._status(status_reg)
            if not (status & _CDB_CIP) or time.time() > deadline:
                break
            time.sleep(_CDB_POLL)
        return status, self._read(page, blk_off, blk_n)

    def read(self, page, offset, length):
        return self._read(page, offset, length)

    def asd1(self, pw_cmd, enable):
        """1.x auto-shutdown write; return (password status, byte 65 after)."""
        if pw_cmd[:_CMDID_LEN] != _CMD_ENTER_PASSWORD:
            raise ValueError("asd1 takes an Enter Password command")
        status, _ = self.cdb(_CDB_PAGE, _UPPER_BASE, pw_cmd, _CDB_STATUS_REG, _UPPER_BASE, 8)
        if status != _CDB_SUCCESS:
            return status, b""
        cur = self._read(None, _ASD_REG, 1)[0]
        nxt = (cur | _ASD_BIT) if enable else (cur & ~_ASD_BIT & 0xFF)
        if nxt != cur:
            self._write(None, _ASD_REG, bytes([nxt]))
        return status, self._read(None, _ASD_REG, 1)


class _Terminated(Exception):
    pass


def _on_term(signum, _frame):
    raise _Terminated("terminated by signal %d" % signum)


def _run(argv):
    op = argv[0]
    if op == "ports":
        return _ports()
    if op == "cdb":
        if len(argv) != 8:
            raise ValueError("usage: cdb <sfp> <page> <offset> <cmdhex> <status_reg> <blk_off> <blk_n>")
        w = Worker(argv[1])
        status, block = w.cdb(int(argv[2]), int(argv[3]), bytes.fromhex(argv[4]), int(argv[5]), int(argv[6]), int(argv[7]))
        return {"status": int(status), "data": block.hex()}
    if op == "eplcdb":
        if len(argv) != 10:
            raise ValueError("usage: eplcdb <sfp> <page> <offset> <cmdhex> <status_reg> <blk_off> <blk_n> <epl_page> <eplhex>")
        w = Worker(argv[1])
        status, block = w.cdb(int(argv[2]), int(argv[3]), bytes.fromhex(argv[4]), int(argv[5]), int(argv[6]), int(argv[7]),
                              epl=bytes.fromhex(argv[9]), epl_page=int(argv[8]))
        return {"status": int(status), "data": block.hex()}
    if op == "read":
        if len(argv) != 5:
            raise ValueError("usage: read <sfp> <page|-> <offset> <length>")
        w = Worker(argv[1])
        page = None if argv[2] == "-" else int(argv[2])
        return {"data": w.read(page, int(argv[3]), int(argv[4])).hex()}
    if op == "asd1":
        if len(argv) != 4 or argv[3] not in ("0", "1"):
            raise ValueError("usage: asd1 <sfp> <pwcmdhex> <0|1>")
        w = Worker(argv[1])
        status, data = w.asd1(bytes.fromhex(argv[2]), argv[3] == "1")
        return {"status": int(status), "data": data.hex()}
    raise ValueError("unknown op %r" % (op,))


def main():
    signal.signal(signal.SIGTERM, _on_term)
    if len(sys.argv) < 2:
        print(json.dumps({"error": "usage: cdb|eplcdb|read ..."}), flush=True)
        return 2
    try:
        resp = _run(sys.argv[1:])
    except _Terminated:
        return 143
    except Exception as exc:
        print(json.dumps({"error": str(exc)[:300]}), flush=True)
        return 1
    print(json.dumps(resp), flush=True)
    return 0


if __name__ == "__main__":
    sys.exit(main())
