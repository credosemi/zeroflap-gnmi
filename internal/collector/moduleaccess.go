package collector

// Module access for an operator terminal: CMIS register reads and writes, on
// the local module or through it on the far end, and the self ESD diagnostic.
// Each runs as a user job on the interface's worker, so it waits behind
// collection instead of interleaving with it, and an interface whose mode
// blocks user jobs refuses it. A write and the ESD diagnostic are disruptive
// and need the interface in debug. The commands are the Credo CDB library's (cmdLocalCmisAccess,
// cmdRemoteCmisByteAccess, cmdRemoteCmisPageAccess, cmdEsdDiagnostic).

import (
	"context"
	"encoding/hex"
	"fmt"

	"github.com/credosemi/zf-gnmi/internal/jobs"
	"github.com/credosemi/zf-gnmi/internal/model"
)

const (
	cmdRemoteCMISByte = 0x8020 // remote CMIS byte read/write, both dialects
	cmdRemoteCMISPage = 0x8021 // remote CMIS page read, returned through the EPL pages
	cmdESDV1          = 0x8030 // self ESD detection on 0.8 (0x8030 on 1.0 is remote fw-info)
	cmdESDV2          = 0x8040 // self ESD detection on 1.0
	eplFirstPage      = 0xA0   // first extended-payload page a remote page read comes back on
	esdLanePage       = 0xEA   // 1.0: each lane's DSP slice/lane, for the ESD report
	remoteReadOffset  = 6      // remote byte read data starts at reg 142: six bytes into the RLP
)

// ReadCMIS reads the registers a describes and returns them.
func (c *Collector) ReadCMIS(ctx context.Context, a model.CMISAccess) ([]byte, error) {
	if err := a.Check(false); err != nil {
		return nil, err
	}
	var data []byte
	err := c.moduleTask(ctx, a.Interface, cmisOp(a, false), func(ctx context.Context, sess *cdbSession, info cableInfo) (string, error) {
		var e error
		dport, e := remoteModuleDport(info, a)
		if e != nil {
			return "", e
		}
		switch {
		case a.Remote && a.WholePage:
			data, e = sess.remotePageRead(ctx, dport, a.Bank, a.Page)
		case a.Remote:
			data, e = sess.remoteByteAccess(ctx, dport, a.Bank, a.Page, a.Address, a.Length, nil)
		default:
			data, e = sess.localAccess(ctx, a.Page, a.Address, a.Length, nil)
		}
		return cmisLabel(a) + ": read " + hex.EncodeToString(data), e
	})
	return data, err
}

// WriteCMIS writes a.Data to the registers a describes. A write can reach any
// register, local or far end (low-power control, datapath and lane settings),
// so it is disruptive: only an interface in debug accepts it.
func (c *Collector) WriteCMIS(ctx context.Context, a model.CMISAccess) error {
	if err := a.Check(true); err != nil {
		return err
	}
	return c.moduleTask(ctx, a.Interface, cmisOp(a, true), func(ctx context.Context, sess *cdbSession, info cableInfo) (string, error) {
		dport, e := remoteModuleDport(info, a)
		if e != nil {
			return "", e
		}
		if a.Remote {
			_, e = sess.remoteByteAccess(ctx, dport, a.Bank, a.Page, a.Address, a.Length, a.Data)
		} else {
			_, e = sess.localAccess(ctx, a.Page, a.Address, a.Length, a.Data)
		}
		return cmisLabel(a) + ": wrote " + hex.EncodeToString(a.Data), e
	})
}

// ESDDiagnostic runs the module's self ESD detection and returns the result.
// It is disruptive, so it runs only on an interface in debug: the CDB app
// notes describe 0x8030 (0.8) and 0x8040 (1.0) as querying the ESD status the
// DSP detected (about 2 s), but on hardware (0.8 ZFL and 1.0 ZFR modules) each
// run restarts the link, which drops for some seconds.
func (c *Collector) ESDDiagnostic(ctx context.Context, iface string) (model.ESDResult, error) {
	var res model.ESDResult
	op := moduleOp{kind: model.OpESDDiagnostic, target: "Local", disruptive: true}
	err := c.moduleTask(ctx, iface, op, func(ctx context.Context, sess *cdbSession, _ cableInfo) (string, error) {
		var e error
		res, e = sess.esdDiagnostic(ctx)
		return esdLine(res), e
	})
	return res, err
}

// moduleOp is what a module task does and where, for moduleTask.
type moduleOp struct {
	kind model.OpKind
	// target and module are where it works; the link-state view shows the
	// module's representative dport while it runs.
	target string
	module int
	// disruptive tasks run only on an interface in debug (AllowsDisruptive).
	disruptive bool
}

// cmisOp is a CMIS access's moduleOp: on one far-end module through the local
// module, or on the local module itself (module 0). A write is disruptive.
func cmisOp(a model.CMISAccess, write bool) moduleOp {
	op := moduleOp{kind: model.OpCMISAccess, target: "Local", disruptive: write}
	if a.Remote {
		op.target, op.module = "Remote", a.Module
	}
	return op
}

// remoteModuleDport is the dport a remote CMIS access reaches its far-end
// module through (the module's representative dport), or an error when the
// cable has no such far-end module. A local access returns 0.
func remoteModuleDport(info cableInfo, a model.CMISAccess) (int, error) {
	if !a.Remote {
		return 0, nil
	}
	if dport, ok := moduleRepDport(info, "Remote", a.Module); ok {
		return dport, nil
	}
	return 0, fmt.Errorf("remote module %d: the cable has %d far-end module(s)", a.Module, max(info.remoteCount, 1))
}

// moduleRepDport is the representative dport of module at target's end of the
// cable (see isModuleRep, moduleOf), and false when the cable has no such
// module. The local module is always 0, at dport 0.
func moduleRepDport(info cableInfo, target string, module int) (int, bool) {
	for _, dport := range moduleDports(info) {
		if isModuleRep(info, target, dport) && moduleOf(info, target, dport) == module {
			return dport, true
		}
	}
	return 0, false
}

// moduleDports is a cable's dense datapath range 0..dportCount-1.
func moduleDports(info cableInfo) []int {
	dports := make([]int, info.dportCount)
	for i := range dports {
		dports[i] = i
	}
	return dports
}

// cmisLabel names an access for the job log: "local p0x00 a0x80 len16", or
// "remote module1 p0x02 a0x80 len128" through the far end.
func cmisLabel(a model.CMISAccess) string {
	where := "local"
	if a.Remote {
		where = fmt.Sprintf("remote module%d", a.Module)
	}
	return fmt.Sprintf("%s p0x%02X a0x%02X len%d", where, a.Page, a.Address, a.Length)
}

// esdLine is an ESD result for the job log: the status and each lane's host
// and media codes, plus their DSP slice/lane bytes on 1.0.
func esdLine(r model.ESDResult) string {
	s := fmt.Sprintf("esd telemetry %s: status 0x%02X host [% x] media [% x]", model.TelemetryVersionName(r.TelemetryVersion), r.Status, r.Host, r.Media)
	if len(r.HostRx) > 0 || len(r.MediaRx) > 0 {
		s += fmt.Sprintf(" host-rx [% x] media-rx [% x]", r.HostRx, r.MediaRx)
	}
	return s
}

// moduleTask runs fn as a one-interface user job (op) on iface's worker and
// returns its error, or why the worker dropped it (the interface's mode, which
// for a disruptive op must be debug, or a module that is absent or not ready).
//
// fn runs under the worker's ctx, not the RPC's: once queued, the task runs
// even if the client goes away, and a CDB command already sent to the module
// is always seen through rather than abandoned mid-command. Each register op
// is still bounded by the transport's own timeout.
//
// fn returns a one-line summary of what it did (without the interface name),
// which becomes the job's stdout on success.
func (c *Collector) moduleTask(ctx context.Context, iface string, op moduleOp, fn func(ctx context.Context, sess *cdbSession, info cableInfo) (string, error)) error {
	modules := c.matchingModules(func(name string) bool { return name == iface })
	if len(modules) == 0 {
		return fmt.Errorf("%s is not in module-range", iface)
	}
	id := c.jobsReg.Start(op.kind, iface, model.OpQueued)
	var err error
	spec := fanOutSpec{job: id, op: op.kind, disruptive: op.disruptive, links: func(cableInfo) int { return 1 }}
	res := fanOut(ctx, c, spec, modules[:1], func(ctx context.Context, w *moduleWorker, info cableInfo) linkTally {
		tally := linkTally{w: w}
		var line string
		dport, _ := moduleRepDport(info, op.target, op.module) // 0 when the cable has no such module
		w.at(dport, op.target, "")
		err = w.tx(ctx, func() error {
			var e error
			line, e = fn(ctx, newModuleSession(w.transport(), w.module, info), info)
			return e
		})
		if err != nil {
			tally.fail(err)
			c.jobsReg.Record(id, jobs.Result{Iface: w.iface, Outcome: model.OutcomeFailed, Reason: err.Error(),
				Stdout: w.iface + ": failed: " + err.Error()})
			return tally
		}
		tally.ok++
		c.jobsReg.Record(id, jobs.Result{Iface: w.iface, Outcome: model.OutcomeSucceeded, Stdout: w.iface + " " + line})
		return tally
	})
	state := model.OpCompleted
	if r := res[0]; r.dropped && r.unavailable {
		err = c.recordUnavailable(id, true, iface, r.reason)
		state = model.OpFailed
	} else if r.dropped {
		// TODO: a client that disconnects while submit waits on a full task
		// queue also lands here (reason "canceled") and is recorded as blocked.
		// Record it as canceled if it ever shows up in practice.
		c.recordBlocked(id, 1, iface, r.reason)
		err = fmt.Errorf("%s: %s", iface, r.reason)
		state = model.OpBlocked
	} else if err != nil {
		state = model.OpFailed
	}
	detail := ""
	if err != nil {
		detail = err.Error()
	}
	c.jobsReg.Finish(id, state, detail)
	return err
}

// localAccess reads (data nil) or writes the module's own registers. Lower
// memory (below 128) is the same whatever the page, so a span across 128 goes
// out as two accesses, as cmdLocalCmisAccess does.
func (s *cdbSession) localAccess(ctx context.Context, page, address, length int, data []byte) ([]byte, error) {
	var out []byte
	for off, end := address, address+length; off < end; {
		pg, stop := page, end
		if off < 128 {
			pg, stop = 0, min(end, 128)
		}
		if data != nil {
			if err := s.t.write(ctx, s.module, pg, off, data[off-address:stop-address]); err != nil {
				return nil, err
			}
		} else {
			b, err := s.t.read(ctx, s.module, pg, off, stop-off)
			if err != nil {
				return nil, err
			}
			out = append(out, b...)
		}
		off = stop
	}
	return out, nil
}

// remoteByteAccess reads (data nil) or writes up to 114 bytes of the far-end
// module's registers on one datapath (CDB 0x8020). The payload is datapath,
// bank, page, address, length and operation, then a write's data.
func (s *cdbSession) remoteByteAccess(ctx context.Context, dport, bank, page, address, length int, data []byte) ([]byte, error) {
	s.page = cdbLPLPage
	write := data != nil
	cmd := make([]byte, 14+len(data))
	putCmdID(cmd, cmdRemoteCMISByte)
	cmd[4] = byte(len(cmd) - 8) // CMD length
	cmd[8], cmd[9], cmd[10], cmd[11], cmd[12] = byte(dport), byte(bank), byte(page), byte(address), byte(length)
	if write {
		cmd[13] = 0x01
		copy(cmd[14:], data)
	}
	cmd[5] = byte(chkcode(cmd, false))
	rlp, err := s.exchange(ctx, cmd, !write)
	if err != nil || write {
		return nil, err
	}
	if len(rlp) >= remoteReadOffset+length {
		return append([]byte(nil), rlp[remoteReadOffset:remoteReadOffset+length]...), nil
	}
	// A reply length short of the data: read it where the library does.
	return s.read(ctx, 136+remoteReadOffset, length)
}

// remotePageRead reads a whole page of the far-end module (CDB 0x8021): all of
// page 0, or the upper half of any other, back through the extended-payload
// pages from 0xA0, 128 bytes each.
func (s *cdbSession) remotePageRead(ctx context.Context, dport, bank, page int) ([]byte, error) {
	s.page = cdbLPLPage
	cmd := make([]byte, 13)
	putCmdID(cmd, cmdRemoteCMISPage)
	cmd[4] = 0x05 // CMD length
	cmd[8], cmd[9], cmd[10] = byte(dport), byte(bank), byte(page)
	// cmd[11] (the EPL check-code) and cmd[12] (the operation) stay 0 for a read.
	cmd[5] = byte(chkcode(cmd, false))
	if _, err := s.exchange(ctx, cmd, false); err != nil {
		return nil, err
	}
	n := 128
	if page == 0 {
		n = 256
	}
	var out []byte
	for epl := eplFirstPage; len(out) < n; epl++ {
		b, err := s.t.read(ctx, s.module, epl, 128, 128)
		if err != nil {
			return nil, err
		}
		out = append(out, b...)
	}
	return out, nil
}

// esdDiagnostic runs the self ESD detection: a status byte, then eight host
// and eight media lane codes. On 1.0 each lane's DSP slice/lane is read from
// page 0xEA first, as the library does.
func (s *cdbSession) esdDiagnostic(ctx context.Context) (model.ESDResult, error) {
	res := model.ESDResult{TelemetryVersion: s.dialect}
	cmdid := cmdESDV1
	if s.v2() {
		cmdid = cmdESDV2
		var err error
		if res.HostRx, err = s.t.read(ctx, s.module, esdLanePage, 136, 8); err != nil {
			return res, err
		}
		if res.MediaRx, err = s.t.read(ctx, s.module, esdLanePage, 152, 8); err != nil {
			return res, err
		}
	}
	s.page = cdbLPLPage
	cmd := make([]byte, 6)
	putCmdID(cmd, cmdid)
	cmd[5] = byte(chkcode(cmd, false))
	rlp, err := s.exchange(ctx, cmd, true)
	if err != nil {
		return res, err
	}
	if len(rlp) < 17 {
		return res, &cdbError{fmt.Sprintf("ESD reply too short (%d bytes, want 17)", len(rlp))}
	}
	res.Status = rlp[0]
	res.Host = append([]byte(nil), rlp[1:9]...)
	res.Media = append([]byte(nil), rlp[9:17]...)
	return res, nil
}
