package collector

// SONiC: bringing a module back after a firmware Run.
//
// A CMIS module that resets onto a new image comes back in low power until the
// host writes its control registers. On SONiC that is xcvrd's CMIS manager,
// which re-runs its init on a port admin change but not on a firmware reset
// (seen on hardware: STATE_DB said ModuleLowPwr while cmis_state stayed READY).
// So after Run the daemon admin-toggles the module's ports through CONFIG_DB,
// exactly what `config interface shutdown/startup` writes:
//
//  1. record each port that is admin up in state.db (pending restore);
//  2. set those ports admin down;
//  3. put each back, only if it still reads the value we set (an operator who
//     changed it meanwhile wins);
//  4. clear the record; then the caller waits for the module to be ready.
//
// Ports the operator had admin down are never touched. Pending restores left
// by a crash are applied at startup. Only running config (CONFIG_DB) changes;
// the saved config is not touched. sonic-firmware-port-toggle=off disables all
// of this: the job then stops after Run.

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/credosemi/zf-gnmi/internal/model"
	"github.com/credosemi/zf-gnmi/internal/persist"
)

// fwToggleSettle is how long a port stays admin down so xcvrd sees it, and
// fwSonicReadyTimeout bounds xcvrd's re-initialisation after the toggle (about
// 45 s on a 7060X6). Variables so tests can shorten them.
var (
	fwToggleSettle      = 3 * time.Second
	fwSonicReadyTimeout = 120 * time.Second
	fwSonicReadyPoll    = time.Second
)

// cfgPort is one CONFIG_DB PORT entry.
type cfgPort struct {
	name    string
	index   int
	subport int
	admin   string
}

// sonicPortDB is what the toggle needs from SONiC's redis: CONFIG_DB PORT
// entries and their admin_status, and STATE_DB's view of the module.
type sonicPortDB interface {
	ports(ctx context.Context) ([]cfgPort, error)
	admin(ctx context.Context, port string) (string, error)
	setAdmin(ctx context.Context, port, status string) error
	// moduleStatus is STATE_DB TRANSCEIVER_STATUS|port module_state and
	// TRANSCEIVER_STATUS_SW|port cmis_state.
	moduleStatus(ctx context.Context, port string) (moduleState, cmisState string, err error)
	// field, setField and delField read and change any CONFIG_DB PORT|port
	// field (dom_polling); ok reports whether the field exists.
	field(ctx context.Context, port, name string) (val string, ok bool, err error)
	setField(ctx context.Context, port, name, val string) error
	delField(ctx context.Context, port, name string) error
}

// redisPortDB is sonicPortDB over the shared RESP client.
type redisPortDB struct{ config, state *sonicDB }

func newRedisPortDB() *redisPortDB {
	csock, cdb := sonicDBConfig(sonicDBConfigPath, "CONFIG_DB")
	ssock, sdb := sonicDBConfig(sonicDBConfigPath, "STATE_DB")
	return &redisPortDB{config: newSonicDB(csock, cdb), state: newSonicDB(ssock, sdb)}
}

func (r *redisPortDB) ports(ctx context.Context) ([]cfgPort, error) {
	v, err := r.config.call(ctx, "KEYS", "PORT|*")
	if err != nil {
		return nil, err
	}
	keys, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("redis: KEYS PORT|*: unexpected reply %T", v)
	}
	var out []cfgPort
	for _, k := range keys {
		key, ok := k.(string)
		if !ok {
			continue
		}
		vals, found, err := r.config.hmget(ctx, key, "index", "subport", "admin_status")
		if err != nil {
			return nil, err
		}
		if !found[0] {
			continue
		}
		idx, err := strconv.Atoi(vals[0])
		if err != nil {
			continue
		}
		sub, _ := strconv.Atoi(vals[1])
		out = append(out, cfgPort{name: strings.TrimPrefix(key, "PORT|"), index: idx, subport: sub, admin: vals[2]})
	}
	return out, nil
}

func (r *redisPortDB) admin(ctx context.Context, port string) (string, error) {
	v, _, err := r.config.hget(ctx, "PORT|"+port, "admin_status")
	return v, err
}

func (r *redisPortDB) setAdmin(ctx context.Context, port, status string) error {
	_, err := r.config.call(ctx, "HSET", "PORT|"+port, "admin_status", status)
	return err
}

func (r *redisPortDB) moduleStatus(ctx context.Context, port string) (string, string, error) {
	ms, _, err := r.state.hget(ctx, "TRANSCEIVER_STATUS|"+port, "module_state")
	if err != nil {
		return "", "", err
	}
	cs, _, err := r.state.hget(ctx, "TRANSCEIVER_STATUS_SW|"+port, "cmis_state")
	return ms, cs, err
}

func (r *redisPortDB) field(ctx context.Context, port, name string) (string, bool, error) {
	return r.config.hget(ctx, "PORT|"+port, name)
}

func (r *redisPortDB) setField(ctx context.Context, port, name, val string) error {
	_, err := r.config.call(ctx, "HSET", "PORT|"+port, name, val)
	return err
}

func (r *redisPortDB) delField(ctx context.Context, port, name string) error {
	_, err := r.config.call(ctx, "HDEL", "PORT|"+port, name)
	return err
}

func (r *redisPortDB) Close() {
	r.config.Close()
	r.state.Close()
}

// portDB returns the SONiC port database, opening it on first use.
func (c *Collector) portDB() sonicPortDB {
	c.fwMu.Lock()
	defer c.fwMu.Unlock()
	if c.sonicPorts == nil {
		c.sonicPorts = newRedisPortDB()
	}
	return c.sonicPorts
}

// cagePorts lists the CONFIG_DB ports of module's cage, by subport.
func (c *Collector) cagePorts(ctx context.Context, module int) ([]cfgPort, error) {
	all, err := c.portDB().ports(ctx)
	if err != nil {
		return nil, fmt.Errorf("read CONFIG_DB ports: %w", err)
	}
	want := module + c.sonicPortBase()
	var out []cfgPort
	for _, p := range all {
		if p.index == want {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no CONFIG_DB port has index %d", want)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].subport < out[j].subport })
	return out, nil
}

// sonicRecover is fwRecover on SONiC: admin-toggle the module's ports, then
// wait for xcvrd to have the module ready again.
func (c *Collector) sonicRecover(ctx context.Context, p *fwPipeline) error {
	if !c.cfg.SonicFirmwarePortToggle {
		return fmt.Errorf("the new image is running, but the module stays in low power until xcvrd re-initialises it: " +
			"admin-toggle its ports (sonic-firmware-port-toggle is off); not committed")
	}
	ports, err := c.cagePorts(ctx, p.w.module)
	if err != nil {
		return err
	}
	var up []string
	recs := map[string]persist.PortRestore{}
	for _, pt := range ports {
		if pt.admin == "up" {
			up = append(up, pt.name)
			recs[pt.name] = persist.PortRestore{Was: "up", SetTo: "down", Module: p.w.module, Job: p.id, At: time.Now().UTC()}
		}
	}
	if len(up) == 0 {
		return fmt.Errorf("the module's ports are admin down, so xcvrd will not re-initialise it until they are enabled; not committed")
	}
	if err := c.persistPortRestores(recs); err != nil {
		return fmt.Errorf("record port restore: %w", err)
	}
	db := c.portDB()
	var setErr error
	for _, name := range up {
		if err := db.setAdmin(ctx, name, "down"); err != nil && setErr == nil {
			setErr = fmt.Errorf("admin down %s: %w", name, err)
		}
	}
	if setErr == nil && !sleepCtx(ctx, fwToggleSettle) {
		setErr = ctx.Err()
	}
	// Restore even if a step above failed: never leave a port down.
	if err := c.restorePorts(context.WithoutCancel(ctx), recs); err != nil && setErr == nil {
		setErr = err
	}
	if setErr != nil {
		return setErr
	}
	p.log("ports %s admin-toggled so xcvrd re-initialises the module", strings.Join(up, " "))
	return c.sonicWaitReady(ctx, p, ports[0].name)
}

// restorePorts puts back each port whose admin_status still reads the value
// the job set, then drops the records. A port changed meanwhile is left as the
// operator set it.
func (c *Collector) restorePorts(ctx context.Context, recs map[string]persist.PortRestore) error {
	db := c.portDB()
	var firstErr error
	var done []string
	for key, r := range recs {
		port, field := persist.SplitRestoreKey(key)
		var cur string
		var err error
		if field == "admin_status" {
			cur, err = db.admin(ctx, port)
		} else {
			cur, _, err = db.field(ctx, port, field)
		}
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("read %s %s: %w", port, field, err)
			}
			continue
		}
		if cur == r.SetTo {
			switch {
			case field == "admin_status":
				err = db.setAdmin(ctx, port, r.Was)
			case r.Was == "":
				err = db.delField(ctx, port, field) // it was absent
			default:
				err = db.setField(ctx, port, field, r.Was)
			}
			if err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("restore %s %s %q: %w", port, field, r.Was, err)
				}
				continue
			}
		} else if cur != r.Was {
			c.log.Warn("firmware: port field changed while the job held it; left as set", "port", port, "field", field,
				"now", cur, "was", r.Was)
		}
		// cur == r.Was: never changed (the job stopped before reaching it) or
		// already put back; nothing to do.
		done = append(done, key)
	}
	c.deletePortRestores(done...)
	return firstErr
}

// fwDOMSettle is how long the job waits after pausing DOM polling, so a pass
// of xcvrd's DOM loop already past its check for the port finishes first.
// A variable so tests can shorten it.
var fwDOMSettle = 2 * time.Second

// pauseDOMPolling stops xcvrd reading the module's firmware during a download
// and returns the function that turns it back on.
//
// xcvrd's DOM loop sends Get FW Info (CDB 0x0100) to every module once a
// minute. Landing between a firmware block's command and its reply read, it
// replaces the reply (seen on SONiC: "CMDID changed under us: wrote 0x0104,
// read 0x0100"), failing the download. xcvrd skips a port whose CONFIG_DB
// dom_polling is "disabled", which is also how SONiC's own firmware download is
// protected. The job sets it on the cage's ports, recorded in state.db first
// and put back only if it still reads "disabled" (an operator's change wins),
// as the admin toggle does. Ports already disabled are left alone.
//
// It is paused around the download only: the same DOM loop keeps STATE_DB's
// module_state current, which the post-Run wait reads.
func (c *Collector) pauseDOMPolling(ctx context.Context, p *fwPipeline) (resume func(), err error) {
	ports, err := c.cagePorts(ctx, p.w.module)
	if err != nil {
		return nil, err
	}
	db := c.portDB()
	recs := map[string]persist.PortRestore{}
	var names []string
	for _, pt := range ports {
		cur, _, err := db.field(ctx, pt.name, "dom_polling")
		if err != nil {
			return nil, fmt.Errorf("read %s dom_polling: %w", pt.name, err)
		}
		if cur == "disabled" {
			continue
		}
		recs[persist.RestoreKey(pt.name, "dom_polling")] = persist.PortRestore{Field: "dom_polling", Was: cur, SetTo: "disabled",
			Module: p.w.module, Job: p.id, At: time.Now().UTC()}
		names = append(names, pt.name)
	}
	resume = func() {
		if len(recs) == 0 {
			return
		}
		if err := c.restorePorts(context.WithoutCancel(ctx), recs); err != nil {
			// The record stays; startup puts it back.
			c.log.Error("firmware: turning DOM polling back on", "interface", p.w.iface, "err", err)
			p.log("could not turn xcvrd DOM polling back on for %s: %v", strings.Join(names, " "), err)
		}
	}
	if len(recs) == 0 {
		return resume, nil
	}
	if err := c.persistPortRestores(recs); err != nil {
		return nil, fmt.Errorf("record dom_polling restore: %w", err)
	}
	for _, name := range names {
		if err := db.setField(ctx, name, "dom_polling", "disabled"); err != nil {
			resume()
			return nil, fmt.Errorf("disable dom_polling on %s: %w", name, err)
		}
	}
	p.log("xcvrd DOM polling paused on %s for the download", strings.Join(names, " "))
	if !sleepCtx(ctx, fwDOMSettle) {
		resume()
		return nil, ctx.Err()
	}
	return resume, nil
}

// sonicWaitReady waits for xcvrd to report the module ready and its CMIS init
// done, and for the module itself to read ready.
func (c *Collector) sonicWaitReady(ctx context.Context, p *fwPipeline, port string) error {
	deadline := time.Now().Add(fwSonicReadyTimeout)
	var last string
	for {
		ms, cs, err := c.portDB().moduleStatus(ctx, port)
		if err == nil {
			last = fmt.Sprintf("module_state %s, cmis_state %s", ms, cs)
			if ms == "ModuleReady" && cs == "READY" {
				var st model.ModuleState
				if p.tx(ctx, func() error {
					var e error
					st, e = p.sess.fwModuleState(ctx)
					return e
				}) == nil && st == model.ModuleReady {
					return nil
				}
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("xcvrd did not have the module ready within %s of the port toggle (%s)", fwSonicReadyTimeout, last)
		}
		if !sleepCtx(ctx, fwSonicReadyPoll) {
			return ctx.Err()
		}
	}
}

// fwRestoreRetry is the first wait before retrying a failed startup restore
// (redis may not be up yet early in boot); it doubles up to fwRestoreRetryMax.
var (
	fwRestoreRetry    = 5 * time.Second
	fwRestoreRetryMax = time.Minute
)

// applyPendingPortRestores puts back ports a firmware job left admin down when
// the daemon stopped mid-toggle. Called at startup on SONiC. If it fails it
// keeps retrying in the background until it succeeds or the daemon stops.
// Only the records found at startup are retried: a firmware job started since
// writes records of its own, and restoring those would end its toggle early.
func (c *Collector) applyPendingPortRestores(ctx context.Context) {
	recs := c.pendingPortRestores(nil)
	if len(recs) == 0 {
		return
	}
	startup := make(map[string]bool, len(recs))
	for name := range recs {
		startup[name] = true
	}
	err := c.restorePorts(ctx, recs)
	if err == nil {
		c.log.Info("firmware: restored ports left admin down by an interrupted job", "ports", len(recs))
		return
	}
	c.log.Error("firmware: restoring ports left admin down by an interrupted job; retrying", "err", err)
	go func() {
		wait := fwRestoreRetry
		for {
			if !sleepCtx(ctx, wait) {
				return
			}
			left := c.pendingPortRestores(startup)
			if len(left) == 0 {
				return
			}
			err := c.restorePorts(ctx, left)
			if err == nil {
				c.log.Info("firmware: restored ports left admin down by an interrupted job", "ports", len(left))
				return
			}
			c.log.Warn("firmware: restoring ports left admin down by an interrupted job; retrying", "err", err, "in", wait)
			wait = min(2*wait, fwRestoreRetryMax)
		}
	}()
}

// pendingPortRestores returns the recorded port restores; with a non-nil
// only, just the ports it names.
func (c *Collector) pendingPortRestores(only map[string]bool) map[string]persist.PortRestore {
	c.persistMu.Lock()
	ps := c.persist
	c.persistMu.Unlock()
	recs := ps.PortRestores()
	if only != nil {
		for name := range recs {
			if !only[name] {
				delete(recs, name)
			}
		}
	}
	return recs
}

func (c *Collector) persistPortRestores(recs map[string]persist.PortRestore) error {
	c.persistMu.Lock()
	defer c.persistMu.Unlock()
	return c.persist.SetPortRestores(recs)
}

func (c *Collector) deletePortRestores(ports ...string) {
	c.persistMu.Lock()
	defer c.persistMu.Unlock()
	if err := c.persist.DeletePortRestores(ports...); err != nil {
		c.log.Warn("firmware: clearing port restore records", "err", err)
	}
}
