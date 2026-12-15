package e2e

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	bolt "go.etcd.io/bbolt"

	"github.com/credosemi/zf-gnmi/internal/lockfile"
)

type onboardRow struct {
	Interface  string `json:"interface"`
	Mode       string `json:"mode"`
	Onboarding *struct {
		State  string `json:"state"`
		Serial string `json:"serial"`
		Reason string `json:"reason"`
		Job    int64  `json:"job"`
	} `json:"onboarding"`
}

func fetchOnboarding(addr string) (map[string]onboardRow, error) {
	out, err := exec.Command(ctlBin, "state", "--addr", addr, "--json", "--timeout", "3s").Output()
	if err != nil {
		return nil, err
	}
	var rows []onboardRow
	if err := json.Unmarshal(out, &rows); err != nil {
		return nil, err
	}
	m := map[string]onboardRow{}
	for _, r := range rows {
		m[r.Interface] = r
	}
	return m, nil
}

type managedJob struct {
	ID     int64  `json:"id"`
	Kind   string `json:"kind"`
	Scope  string `json:"scope"`
	State  string `json:"state"`
	Origin string `json:"origin"`
}

// onboardJobs lists the server's onboard jobs.
func onboardJobs(t *testing.T, addr string) []managedJob {
	t.Helper()
	out, err := exec.Command(ctlBin, "jobs", "--addr", addr, "--json", "--timeout", "5s").Output()
	if err != nil {
		t.Fatalf("zfctl jobs: %v", err)
	}
	var all, onboard []managedJob
	if err := json.Unmarshal(out, &all); err != nil {
		t.Fatalf("decode jobs: %v (%s)", err, out)
	}
	for _, j := range all {
		if j.Kind == "onboard" {
			onboard = append(onboard, j)
		}
	}
	return onboard
}

// TestManagedOnboarding: a managed server needs no operator. Its interfaces
// start in staging, each new module is onboarded (time synced, counters
// cleared) before it is collected, and the onboarding shows as one completed
// automatic job per module. A restart sharing zf-gnmi-data/ knows the serials
// and onboards nothing again.
func TestManagedOnboarding(t *testing.T) {
	home := t.TempDir()
	env := []string{"HOME=" + home}
	lockPath := filepath.Join(home, "zf-gnmi-data", "zf-gnmi.pid")
	serverWorkDir = home
	t.Cleanup(func() { serverWorkDir = "" })

	addr, _ := startServerRawEnv(t, env, "0-1", simModulesDefault,
		"-lock-file", lockPath, "-managed=true") // no promotion

	var state map[string]onboardRow
	waitFor(t, "both modules onboarded", func() bool {
		s, err := fetchOnboarding(addr)
		state = s
		if err != nil {
			return false
		}
		for _, iface := range []string{"swp1", "swp2"} {
			if o := s[iface].Onboarding; o == nil || o.State != "done" {
				return false
			}
		}
		return true
	})
	for _, iface := range []string{"swp1", "swp2"} {
		row := state[iface]
		if row.Mode != "staging" {
			t.Errorf("%s mode = %q, want staging (the managed default)", iface, row.Mode)
		}
		if row.Onboarding.Serial == "" || row.Onboarding.Job == 0 {
			t.Errorf("%s onboarding = %+v, want a serial and a job", iface, *row.Onboarding)
		}
	}

	// The simulator seeds non-zero link-down counters; collection starts only
	// after onboarding cleared them, so every collected sample reads 0.
	waitForSamples(t, addr, wantSamples)
	waitLinkDownCounters(t, addr, func(_ sample, v float64) bool { return v == 0 })

	jobs := onboardJobs(t, addr)
	scopes := map[string]bool{}
	for _, j := range jobs {
		if j.State != "completed" || j.Origin != "automatic" {
			t.Errorf("onboard job %+v, want completed and automatic", j)
		}
		scopes[j.Scope] = true
	}
	if len(jobs) != 2 || !scopes["swp1"] || !scopes["swp2"] {
		t.Fatalf("onboard jobs = %+v, want one per module (swp1, swp2)", jobs)
	}

	// Stop the first server the hard way: the ledger is written on success.
	killServer(t, lockPath)

	addr, _ = startServerRawEnv(t, env, "0-1", simModulesDefault,
		"-lock-file", lockPath, "-managed=true")
	waitFor(t, "known modules marked onboarded", func() bool {
		s, err := fetchOnboarding(addr)
		if err != nil {
			return false
		}
		for _, iface := range []string{"swp1", "swp2"} {
			if o := s[iface].Onboarding; o == nil || o.State != "done" {
				return false
			}
		}
		return true
	})
	waitForSamples(t, addr, wantSamples)
	if jobs := onboardJobs(t, addr); len(jobs) != 0 {
		t.Errorf("onboard jobs after restart = %+v, want none (serials are in the ledger)", jobs)
	}
}

// TestManagedUpgradeAdoptsModules (D14): a state.db from a version without the
// onboarding ledger is an upgrade, so the modules in place are adopted: no
// onboard jobs, no counter clears (the simulator's seeded link-down counters
// stay non-zero), operator modes kept, and each module shown as skipped
// (adopted).
func TestManagedUpgradeAdoptsModules(t *testing.T) {
	home := t.TempDir()
	env := []string{"HOME=" + home}
	dataDir := filepath.Join(home, "zf-gnmi-data")
	lockPath := filepath.Join(dataDir, "zf-gnmi.pid")
	serverWorkDir = home
	t.Cleanup(func() { serverWorkDir = "" })

	// The old install: unmanaged, swp1 set to production by its operator.
	addr, _ := startServerRawEnv(t, env, "0-1", simModulesDefault, "-lock-file", lockPath)
	waitFor(t, "server up", func() bool { _, err := fetchState(addr); return err == nil })
	if out, err := exec.Command(ctlBin, "state", "set-mode", "swp1", "production", "--addr", addr,
		"--timeout", "5s").CombinedOutput(); err != nil {
		t.Fatalf("set-mode: %v\n%s", err, out)
	}
	killServer(t, lockPath)

	// Strip the ledger, as a version without managed mode left the store.
	db, err := bolt.Open(filepath.Join(dataDir, "state.db"), 0o644, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Update(func(tx *bolt.Tx) error { return tx.DeleteBucket([]byte("onboarded")) }); err != nil {
		t.Fatal(err)
	}
	db.Close()

	addr, _ = startServerRawEnv(t, env, "0-1", simModulesDefault, "-lock-file", lockPath, "-managed=true")
	var state map[string]onboardRow
	waitFor(t, "both modules adopted", func() bool {
		s, err := fetchOnboarding(addr)
		state = s
		if err != nil {
			return false
		}
		for _, iface := range []string{"swp1", "swp2"} {
			if o := s[iface].Onboarding; o == nil || o.State != "skipped" || o.Reason != "adopted" {
				return false
			}
		}
		return true
	})
	if state["swp1"].Mode != "production" || state["swp2"].Mode != "staging" {
		t.Errorf("modes swp1=%q swp2=%q, want production (kept) and staging (managed default)",
			state["swp1"].Mode, state["swp2"].Mode)
	}
	waitForSamples(t, addr, wantSamples)
	waitLinkDownCounters(t, addr, func(_ sample, v float64) bool { return v > 0 }) // nothing cleared
	if jobs := onboardJobs(t, addr); len(jobs) != 0 {
		t.Errorf("onboard jobs %+v after an upgrade, want none", jobs)
	}
}

// killServer stops the server holding lockPath the hard way and waits for the
// lock to be free.
func killServer(t *testing.T, lockPath string) {
	t.Helper()
	b, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatalf("read lock file: %v", err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	if p, err := os.FindProcess(pid); err != nil || p.Kill() != nil {
		t.Fatalf("kill server pid %d: %v", pid, err)
	}
	waitFor(t, "lock released", func() bool {
		l, err := lockfile.Acquire(lockPath)
		if err != nil {
			return false
		}
		l.Release()
		return true
	})
}
