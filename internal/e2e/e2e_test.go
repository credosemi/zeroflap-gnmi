// Package e2e contains black-box end-to-end tests that run all three zf-gnmi
// binaries together: the mlxreg simulator (register backend), the zf-gnmi
// server (collector + gNMI), and the zfctl client — exercising the whole
// pipeline over a real gRPC socket without hardware.
//
// TestMain compiles the three binaries once. Each test starts a fresh server
// process wired to the simulator, then verifies behaviour either through the
// zfctl client (the user-facing path) or by speaking gNMI directly.
package e2e

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/credosemi/zf-gnmi/internal/lockfile"
)

// The default two-cable topology used by most tests: both modules advertise two
// datapaths via CMIS (App1 host-lane assignment).
const (
	simModulesDefault = "0:CFZ8D8S2M12BA1HW,1:CFZ4D4S1M12EA1OR"
	// module 0 (2 dports) + module 1 (2 dports) = 4 datapaths, ×2 sides ×2 targets.
	wantSamples = (2 + 2) * 2 * 2
)

// Metrics that must only appear on the media (line) side of a link.
var mediaOnlyKeys = []string{
	"optical-power-flag", "optical-laser-bias-flag", "mpi",
	"optical-rx-power-min", "optical-rx-power-max",
	"optical-tx-power-min", "optical-tx-power-max",
}

var (
	simBin, serverBin, ctlBin string
	buildErr                  error
	// serverWorkDir, when set, is the working directory test servers start in
	// (where they look for zf-gnmi-data/); otherwise each gets a fresh temp
	// dir, so a stray data folder can never leak in.
	serverWorkDir string

	// transport is the register path the server under test uses, from
	// CREDO_E2E_TRANSPORT: "mlxreg" (default) runs cmd/mlxreg-sim per op;
	// "sysfs" runs the sysfs transport against the in-process fake modules of a
	// simsysfs build. Both serve the same internal/fakemodule firmware.
	transport = "mlxreg"
)

// ---- build + process harness ----------------------------------------------

func TestMain(m *testing.M) {
	if v := os.Getenv("CREDO_E2E_TRANSPORT"); v != "" {
		transport = v
	}
	if transport != "mlxreg" && transport != "sysfs" {
		fmt.Fprintf(os.Stderr, "CREDO_E2E_TRANSPORT=%q: want mlxreg or sysfs\n", transport)
		os.Exit(2)
	}
	os.Exit(func() int {
		gt := findGo()
		if gt == "" {
			buildErr = fmt.Errorf("go tool not found")
			return m.Run()
		}
		dir, err := os.MkdirTemp("", "credo-e2e")
		if err != nil {
			buildErr = err
			return m.Run()
		}
		defer os.RemoveAll(dir)

		type build struct {
			dst       *string
			pkg, tags string
		}
		builds := []build{{&serverBin, "cmd/zf-gnmi", ""}, {&ctlBin, "cmd/zfctl", ""}}
		if transport == "sysfs" {
			builds[0].tags = "simsysfs"
		} else {
			builds = append(builds, build{&simBin, "cmd/mlxreg-sim", ""})
		}
		for _, spec := range builds {
			out := filepath.Join(dir, filepath.Base(spec.pkg))
			var stderr bytes.Buffer
			// Stamp a known version, as make build does from VERSION, so
			// TestVersion can check the flag and the system/version leaf.
			c := exec.Command(gt, "build", "-tags", spec.tags, "-ldflags", "-X main.version="+e2eVersion, "-o", out, "github.com/credosemi/zf-gnmi/"+spec.pkg)
			c.Stderr = &stderr
			if err := c.Run(); err != nil {
				buildErr = fmt.Errorf("build %s: %v: %s", spec.pkg, err, stderr.String())
				return m.Run()
			}
			*spec.dst = out
		}
		return m.Run()
	}())
}

func findGo() string {
	if cand := filepath.Join(runtime.GOROOT(), "bin", "go"); fileExists(cand) {
		return cand
	}
	if p, err := exec.LookPath("go"); err == nil {
		return p
	}
	return ""
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func requireStack(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping e2e test in -short mode")
	}
	if buildErr != nil {
		t.Skipf("skipping e2e test: %v", buildErr)
	}
}

// freePort reserves and releases a loopback port, returning host:port.
func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	defer l.Close()
	return l.Addr().String()
}

// syncBuffer is a bytes.Buffer safe to read while the server process is still
// writing its log into it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// startServer launches a server and promotes every interface to staging, so
// background collection runs as it would after an operator's bringup.
func startServer(t *testing.T, moduleRange, simModules string, extraArgs ...string) string {
	t.Helper()
	addr, _ := startServerEnv(t, nil, moduleRange, simModules, extraArgs...)
	return addr
}

// startServerEnv is startServer with extra environment entries for the server
// process, returning its live log so a test can assert on startup output.
func startServerEnv(t *testing.T, env []string, moduleRange, simModules string, extraArgs ...string) (string, *syncBuffer) {
	t.Helper()
	addr, log := startServerRawEnv(t, env, moduleRange, simModules, extraArgs...)
	var global []string
	for _, a := range extraArgs {
		if a == "-tls-cert" {
			global = []string{"--tls", "--tls-skip-verify"}
		}
	}
	promoteAll(t, addr, global...)
	return addr, log
}

// promoteAll sets every interface to staging, retrying until the server listens.
func promoteAll(t *testing.T, addr string, global ...string) {
	t.Helper()
	args := append(global, "state", "set-mode", "all", "staging", "--addr", addr, "--timeout", "3s")
	deadline := time.Now().Add(20 * time.Second)
	var out []byte
	var err error
	for time.Now().Before(deadline) {
		if out, err = exec.Command(ctlBin, args...).CombinedOutput(); err == nil {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("promote %s to staging: %v\n%s", addr, err, out)
}

// startServerRaw launches zf-gnmi against the simulator, unmanaged unless
// extraArgs has -managed=true, and registers cleanup, leaving every interface
// in its default (provisioning) mode. It does
// not wait for the first poll — use waitForSamples for that.
func startServerRaw(t *testing.T, moduleRange, simModules string, extraArgs ...string) string {
	t.Helper()
	addr, _ := startServerRawEnv(t, nil, moduleRange, simModules, extraArgs...)
	return addr
}

// startServerRawEnv is startServerRaw with extra environment entries for the
// server process, returning its live log. Every other launcher builds on it.
func startServerRawEnv(t *testing.T, env []string, moduleRange, simModules string, extraArgs ...string) (string, *syncBuffer) {
	t.Helper()
	requireStack(t)

	addr := freePort(t)
	backend := []string{"-mlxreg-bin", simBin, "-mst-dev", "sim0"}
	if transport == "sysfs" {
		backend = []string{"-access", "sysfs"}
	}
	args := append([]string{"-listen", addr}, backend...)
	args = append(args,
		"-module-range", moduleRange,
		"-poll-interval", "500ms",
		// The startup capture skips provisioning interfaces and promotion does not
		// trigger one, so a short interval lets capture resume soon after promotion.
		"-event-log-interval", "1s",
		"-event-log-max-batches", "8",
		// A private single-instance lock per server, so test servers never contend
		// for it; a later -lock-file in extraArgs overrides it.
		"-lock-file", filepath.Join(t.TempDir(), "zf-gnmi.pid"),
		// Unmanaged, so interfaces start in provisioning and keep the simulator's
		// seeded counters; a later -managed=true in extraArgs opts in.
		"-managed=false",
	)
	args = append(args, extraArgs...)

	cmd := exec.Command(serverBin, args...)
	cmd.Dir = serverWorkDir
	if cmd.Dir == "" {
		cmd.Dir = t.TempDir()
	}
	cmd.Env = append(os.Environ(),
		"CREDO_SIM_MODULES="+simModules,
		"CREDO_SIM_STATE="+filepath.Join(t.TempDir(), "sim-state.json"),
	)
	cmd.Env = append(cmd.Env, env...)
	// Own process group, so cleanup can kill the server together with any
	// in-flight mlxreg-sim child; an orphaned child writing its state file
	// races the test's temp-dir removal.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	log := &syncBuffer{}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatalf("start server: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // the whole group
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("server log (%s):\n%s", addr, log.String())
		}
	})
	return addr, log
}

// ---- zfctl client helpers ----------------------------------------------

type sample struct {
	Interface string                 `json:"name"`
	Module    int                    `json:"module"`
	Dport     int                    `json:"dport"`
	Side      string                 `json:"side"`
	Target    string                 `json:"target"`
	Metrics   map[string]interface{} `json:"metrics"`
	EyeHeight []int64                `json:"eye_height"`
	FecHist   []int64                `json:"fec_histogram"`
}

func (s sample) key() string {
	return fmt.Sprintf("%s/%d/%s/%s", s.Interface, s.Dport, s.Side, s.Target)
}

// moduleOf recovers the 0-based module index from a Cumulus swpN interface name
// (the simulator runs the default Cumulus platform).
func moduleOf(iface string) int {
	n, _ := strconv.Atoi(strings.TrimPrefix(iface, "swp"))
	return n - 1
}

func (s sample) num(t *testing.T, key string) (float64, bool) {
	t.Helper()
	v, ok := s.Metrics[key]
	if !ok {
		return 0, false
	}
	f, ok := v.(float64)
	if !ok {
		t.Errorf("%s: metric %q is %T, want number", s.key(), key, v)
		return 0, false
	}
	return f, true
}

// fetchSamples runs zfctl --json once and decodes the snapshot. extra carries
// either global transport flags (--tls / --tls-skip-verify, which must precede the
// subcommand) or subcommand filter flags; they are partitioned accordingly.
func fetchSamples(addr string, extra ...string) ([]sample, error) {
	var global, sub []string
	for _, f := range extra {
		if strings.HasPrefix(f, "--tls") {
			global = append(global, f)
		} else {
			sub = append(sub, f)
		}
	}
	args := append(global, "telemetry", "--addr", addr, "--json", "--timeout", "3s")
	args = append(args, sub...)
	out, err := exec.Command(ctlBin, args...).Output()
	if err != nil {
		return nil, err
	}
	var got []sample
	if err := json.Unmarshal(out, &got); err != nil {
		return nil, fmt.Errorf("decode zfctl json: %w (%s)", err, out)
	}
	return got, nil
}

// waitForSamples polls zfctl until exactly want samples are present.
func waitForSamples(t *testing.T, addr string, want int, extra ...string) []sample {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	last := -1
	for time.Now().Before(deadline) {
		got, err := fetchSamples(addr, extra...)
		if err == nil {
			last = len(got)
			if len(got) == want {
				return got
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d samples from %s (last saw %d)", want, addr, last)
	return nil
}

// dialGNMI connects to the server for direct-protocol tests.
func dialGNMI(t *testing.T, addr string) (gpb.GNMIClient, context.Context, func()) {
	t.Helper()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	return gpb.NewGNMIClient(conn), ctx, func() {
		cancel()
		_ = conn.Close()
	}
}

// ---- the telemetry pipeline suite -----------------------------------------

// TestTelemetryPipeline starts one server over the default two-cable topology,
// waits for the first poll, and asserts many properties of the same snapshot in
// focused subtests. Sharing one server keeps the suite fast while still giving
// each concern its own clearly-named, independently-failing check.
func TestTelemetryPipeline(t *testing.T) {
	addr := startServer(t, "0-1", simModulesDefault)
	samples := waitForSamples(t, addr, wantSamples)

	byKey := make(map[string]sample, len(samples))
	for _, s := range samples {
		byKey[s.key()] = s
	}

	// FanOut: the number of samples must equal the datapath fan-out advertised by
	// each cable via CMIS (both modules -> 2 dports), multiplied by the two sides
	// and two targets the collector reads. This proves CMIS-driven datapath
	// discovery flows end to end.
	t.Run("FanOut", func(t *testing.T) {
		perIface := map[string]int{}
		for _, s := range samples {
			perIface[s.Interface]++
		}
		if perIface["swp1"] != 2*2*2 {
			t.Errorf("swp1 has %d samples, want %d (2 dports ×2 sides ×2 targets)", perIface["swp1"], 2*2*2)
		}
		if perIface["swp2"] != 2*2*2 {
			t.Errorf("swp2 has %d samples, want %d (2 dports ×2 sides ×2 targets)", perIface["swp2"], 2*2*2)
		}
	})

	// Identity: every sample carries a well-formed, unique identity — a valid
	// interface, a datapath within that cable's range, a known side and target —
	// and the full cartesian product is present with no duplicates.
	t.Run("Identity", func(t *testing.T) {
		wantDports := map[string]int{"swp1": 2, "swp2": 2}
		seen := map[string]int{}
		for _, s := range samples {
			seen[s.key()]++
			if s.Interface != "swp1" && s.Interface != "swp2" {
				t.Errorf("unexpected interface %q", s.Interface)
			}
			if max := wantDports[s.Interface]; s.Dport < 0 || s.Dport >= max {
				t.Errorf("%s dport %d out of range [0,%d)", s.Interface, s.Dport, max)
			}
			if s.Side != "host" && s.Side != "media" {
				t.Errorf("%s: unexpected side %q", s.key(), s.Side)
			}
			if s.Target != "local" && s.Target != "remote" {
				t.Errorf("%s: unexpected target %q", s.key(), s.Target)
			}
		}
		for k, n := range seen {
			if n != 1 {
				t.Errorf("identity %s appears %d times, want 1", k, n)
			}
		}
		for _, side := range []string{"host", "media"} {
			for _, target := range []string{"local", "remote"} {
				k := fmt.Sprintf("swp1/0/%s/%s", side, target)
				if _, ok := byKey[k]; !ok {
					t.Errorf("missing expected combination %s", k)
				}
			}
		}
	})

	// LinkUp: the simulator reports healthy links, so every sample must decode
	// link-status = true. A false here would indicate the link-status bit or the
	// early-return path in the decoder is mis-wired.
	t.Run("LinkUp", func(t *testing.T) {
		for _, s := range samples {
			if up, ok := s.Metrics["link-status"].(bool); !ok || !up {
				t.Errorf("%s: link-status = %v, want true", s.key(), s.Metrics["link-status"])
			}
		}
	})

	// RatingHealthy: the simulator hard-codes a rating score of 95, which is
	// above the 60 threshold, so rating-score must be 95 and lowest-rating-
	// category must be omitted (only populated for degraded links).
	t.Run("RatingHealthy", func(t *testing.T) {
		for _, s := range samples {
			if rs, ok := s.num(t, "rating-score"); !ok || rs != 95 {
				t.Errorf("%s: rating-score = %v, want 95", s.key(), s.Metrics["rating-score"])
			}
			if _, ok := s.Metrics["lowest-rating-category"]; ok {
				t.Errorf("%s: lowest-rating-category present on a healthy link", s.key())
			}
		}
	})

	// MediaOptical: media-side samples carry the full optical picture. Values are
	// checked against the simulator's fixed/jittered ranges to confirm the decode
	// scaling (SNR/256, temp/256, volt/1e4, mW->dBm, BER mantissa/exponent).
	t.Run("MediaOptical", func(t *testing.T) {
		for _, s := range samples {
			if s.Side != "media" {
				continue
			}
			if v, ok := s.num(t, "snr"); ok && (v < 22 || v > 28) {
				t.Errorf("%s: snr = %v, want ~25", s.key(), v)
			}
			if v, ok := s.num(t, "temperature"); ok && (v < 40 || v > 50) {
				t.Errorf("%s: temperature = %v, want ~45", s.key(), v)
			}
			if v, ok := s.num(t, "voltage"); ok && (v < 3.0 || v > 3.6) {
				t.Errorf("%s: voltage = %v, want ~3.3", s.key(), v)
			}
			if v, ok := s.num(t, "optical-rx-power-min"); ok && v > 0 {
				t.Errorf("%s: optical-rx-power-min = %v dBm, want <= 0", s.key(), v)
			}
			if _, ok := s.num(t, "optical-tx-power-max"); !ok {
				t.Errorf("%s: optical-tx-power-max missing on media side", s.key())
			}
			if v, ok := s.num(t, "pre-fec-ber"); ok && (v <= 0 || v > 1e-3) {
				t.Errorf("%s: pre-fec-ber = %v, want small positive", s.key(), v)
			}
		}
	})

	// HostOmitsOptical: on the host (electrical) side the collector must not
	// emit optical-only leaves, while common leaves (SNR/temperature/voltage)
	// stay present. This guards the media-gated branches in the decoder.
	t.Run("HostOmitsOptical", func(t *testing.T) {
		for _, s := range samples {
			if s.Side != "host" {
				continue
			}
			for _, k := range mediaOnlyKeys {
				if _, ok := s.Metrics[k]; ok {
					t.Errorf("%s: host side unexpectedly has %q", s.key(), k)
				}
			}
			for _, k := range []string{"snr", "temperature", "voltage"} {
				if _, ok := s.Metrics[k]; !ok {
					t.Errorf("%s: host side missing common metric %q", s.key(), k)
				}
			}
		}
	})

	// SerialNumber: the simulator encodes the serial as CREDOSIM<mm><dd> (module,
	// datapath). Round-tripping it through the CDB reply, the store and gNMI must
	// preserve it exactly (after trimming the ASCII field padding).
	t.Run("SerialNumber", func(t *testing.T) {
		for _, s := range samples {
			raw, ok := s.Metrics["serial-number"].(string)
			if !ok {
				t.Errorf("%s: serial-number missing/not a string", s.key())
				continue
			}
			want := fmt.Sprintf("CREDOSIM%02d%02d", moduleOf(s.Interface), s.Dport)
			if got := strings.TrimSpace(raw); got != want {
				t.Errorf("%s: serial-number = %q, want %q", s.key(), got, want)
			}
		}
	})

	// Arrays: the eye-height and FEC-histogram leaves are keyed lists in gNMI.
	// zfctl reassembles them into dense arrays; verify the lengths (3 lanes,
	// 16 FEC bins) and that bin 0 holds the large frame count the sim writes.
	t.Run("Arrays", func(t *testing.T) {
		for _, s := range samples {
			if len(s.EyeHeight) != 3 {
				t.Errorf("%s: eye-height has %d levels, want 3", s.key(), len(s.EyeHeight))
			}
			if len(s.FecHist) != 16 {
				t.Errorf("%s: fec-histogram has %d bins, want 16", s.key(), len(s.FecHist))
			} else if s.FecHist[0] < 100_000 {
				t.Errorf("%s: fec-histogram[0] = %d, want the large bin-0 count", s.key(), s.FecHist[0])
			}
		}
	})

	// ErrorCounters: the simulator injects no uncorrectable errors, so
	// post-fec-errors must be 0 everywhere — a regression signal for the u32
	// decode at the post-FEC offset.
	t.Run("ErrorCounters", func(t *testing.T) {
		for _, s := range samples {
			if v, ok := s.num(t, "post-fec-errors"); ok && v != 0 {
				t.Errorf("%s: post-fec-errors = %v, want 0", s.key(), v)
			}
		}
	})

	// Shuffle: the detection-status byte (0x1f) and datapath id echoed by the
	// simulator must survive as shuffle-ib-detection-status / shuffle-data-path-id.
	t.Run("Shuffle", func(t *testing.T) {
		for _, s := range samples {
			if v, ok := s.Metrics["shuffle-ib-detection-status"].(string); !ok || v != "0x1f" {
				t.Errorf("%s: shuffle-ib-detection-status = %v, want 0x1f", s.key(), s.Metrics["shuffle-ib-detection-status"])
			}
			if v, ok := s.num(t, "shuffle-data-path-id"); ok && int(v) != s.Dport {
				t.Errorf("%s: shuffle-data-path-id = %v, want %d", s.key(), v, s.Dport)
			}
		}
	})
}

// ---- protocol- and topology-level tests -----------------------------------

// TestRuntimeLimits starts the server with conflicting GOMAXPROCS/GOMEMLIMIT in
// its environment plus explicit -threads/-mem-limit flags, and confirms the
// flags win, the env values are reported as ignored, and collection still works.
func TestRuntimeLimits(t *testing.T) {
	addr, log := startServerEnv(t, []string{"GOMAXPROCS=1", "GOMEMLIMIT=1GiB"},
		"0-1", simModulesDefault, "-threads", "3", "-mem-limit", "128MB")
	waitForSamples(t, addr, wantSamples) // healthy under the new limits

	out := log.String()
	for _, want := range []string{
		"threads=3",
		"memLimitBytes=134217728",
		"GOMAXPROCS was set in the environment (=1); ignored, using -threads=3",
		"GOMEMLIMIT was set in the environment (=1GiB); ignored, using -mem-limit=128MiB",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("server log missing %q", want)
		}
	}
}

// TestBadMemLimitRejected confirms an unparseable -mem-limit is a startup
// config error rather than a silently ignored setting.
func TestBadMemLimitRejected(t *testing.T) {
	requireStack(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, serverBin, "-listen", freePort(t), "-mem-limit", "10XB").CombinedOutput()
	if err == nil {
		t.Fatalf("server accepted -mem-limit=10XB; output:\n%s", out)
	}
	if ctx.Err() != nil {
		t.Fatalf("server did not exit on a bad -mem-limit; output:\n%s", out)
	}
	if !strings.Contains(string(out), "invalid mem-limit") {
		t.Errorf("error output = %q, want an invalid mem-limit message", out)
	}
}

// TestSingleInstance confirms one zf-gnmi per lock file: a second server
// sharing it exits naming the first's PID, and after the first is killed (no
// graceful release) a new server starts, because the kernel dropped the lock.
func TestSingleInstance(t *testing.T) {
	lock := filepath.Join(t.TempDir(), "zf-gnmi.pid")
	startServerEnv(t, nil, "0-1", simModulesDefault, "-lock-file", lock) // returns once it serves, lock held

	b, err := os.ReadFile(lock)
	if err != nil {
		t.Fatalf("read lock file: %v", err)
	}
	firstPID, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatalf("lock file %q does not hold a pid", b)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	second := exec.CommandContext(ctx, serverBin, "-listen", freePort(t),
		"-mlxreg-bin", simBin, "-mst-dev", "sim0", "-module-range", "0-1", "-lock-file", lock)
	second.Dir = t.TempDir()
	out, err := second.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("second server kept running instead of exiting; output:\n%s", out)
	}
	if err == nil || !strings.Contains(string(out), "already running") || !strings.Contains(string(out), "pid="+strconv.Itoa(firstPID)) {
		t.Fatalf("second server: err %v, want a non-zero exit naming pid %d; output:\n%s", err, firstPID, out)
	}

	p, err := os.FindProcess(firstPID)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Kill(); err != nil {
		t.Fatalf("kill first server: %v", err)
	}
	// Wait for the kernel to drop the dead process's lock, then hand it back.
	deadline := time.Now().Add(10 * time.Second)
	for {
		l, err := lockfile.Acquire(lock)
		if err == nil {
			l.Release()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("lock still held after killing pid %d: %v", firstPID, err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	startServerEnv(t, nil, "0-1", simModulesDefault, "-lock-file", lock) // no stale lock blocks a restart
	if b, _ := os.ReadFile(lock); strings.TrimSpace(string(b)) == strconv.Itoa(firstPID) {
		t.Errorf("lock file still names the killed pid %d", firstPID)
	}
}

// TestCapabilities verifies the gNMI Capabilities RPC advertises the Credo
// model and both encodings, spoken directly to the server (not via zfctl).
func TestCapabilities(t *testing.T) {
	addr := startServer(t, "0-1", simModulesDefault)
	waitForSamples(t, addr, wantSamples) // ensure the server is up

	client, ctx, done := dialGNMI(t, addr)
	defer done()

	resp, err := client.Capabilities(ctx, &gpb.CapabilityRequest{})
	if err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
	if resp.GNMIVersion != "0.10.0" {
		t.Errorf("gNMI version = %q, want 0.10.0", resp.GNMIVersion)
	}
	if len(resp.SupportedModels) == 0 || resp.SupportedModels[0].Name != "credo-telemetry" {
		t.Errorf("supported models = %+v, want credo-telemetry", resp.SupportedModels)
	}
	haveProto, haveJSON := false, false
	for _, e := range resp.SupportedEncodings {
		haveProto = haveProto || e == gpb.Encoding_PROTO
		haveJSON = haveJSON || e == gpb.Encoding_JSON
	}
	if !haveProto || !haveJSON {
		t.Errorf("encodings = %v, want PROTO and JSON", resp.SupportedEncodings)
	}
}

// TestSubscribeOnce drives a gNMI Subscribe in ONCE mode and confirms the
// server streams one notification per link, terminated by a sync_response,
// each notification carrying the keyed prefix and a link-status update.
func TestSubscribeOnce(t *testing.T) {
	addr := startServer(t, "0-1", simModulesDefault)
	waitForSamples(t, addr, wantSamples)

	client, ctx, done := dialGNMI(t, addr)
	defer done()

	stream, err := client.Subscribe(ctx)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	if err := stream.Send(&gpb.SubscribeRequest{
		Request: &gpb.SubscribeRequest_Subscribe{
			Subscribe: &gpb.SubscriptionList{Mode: gpb.SubscriptionList_ONCE},
		},
	}); err != nil {
		t.Fatalf("send subscribe: %v", err)
	}

	notifs, linkStatusSeen, synced := 0, 0, false
	for !synced {
		resp, err := stream.Recv()
		if err != nil {
			t.Fatalf("recv: %v", err)
		}
		switch r := resp.Response.(type) {
		case *gpb.SubscribeResponse_Update:
			if isEventNotif(r.Update) || isFirmwareNotif(r.Update) {
				continue // event-log and firmware readings stream alongside telemetry
			}
			notifs++
			if r.Update.GetPrefix().GetElem() == nil {
				t.Error("notification missing keyed prefix")
			}
			for _, u := range r.Update.GetUpdate() {
				elem := u.GetPath().GetElem()
				if len(elem) > 0 && elem[len(elem)-1].Name == "link-status" {
					linkStatusSeen++
				}
			}
		case *gpb.SubscribeResponse_SyncResponse:
			synced = true
		}
	}
	if notifs != wantSamples {
		t.Errorf("ONCE returned %d notifications, want %d", notifs, wantSamples)
	}
	if linkStatusSeen != wantSamples {
		t.Errorf("saw %d link-status updates, want %d", linkStatusSeen, wantSamples)
	}
}

// TestDiscoveryShowsUnpopulatedModule scans a wider module range than there are
// cables. Populated modules produce their full telemetry fan-out; every empty
// slot appears as a single placeholder row (dport 0) carrying a status reason
// instead of vanishing, so operators still see the interface.
func TestDiscoveryShowsUnpopulatedModule(t *testing.T) {
	addr := startServer(t, "0-3", simModulesDefault) // only 0 and 1 are populated
	samples := waitForSamples(t, addr, wantSamples+2)

	placeholders := map[string]bool{}
	for _, s := range samples {
		switch s.Interface {
		case "swp1", "swp2":
			if _, ok := s.Metrics["status"]; ok {
				t.Errorf("%s: populated cable rendered as a placeholder", s.key())
			}
		case "swp3", "swp4":
			placeholders[s.Interface] = true
			if s.Dport != 0 {
				t.Errorf("%s: placeholder dport = %d, want 0", s.key(), s.Dport)
			}
			if st, _ := s.Metrics["status"].(string); st != "absent" {
				t.Errorf("%s: placeholder status = %q, want \"absent\"", s.key(), st)
			}
			if _, ok := s.Metrics["link-status"]; ok {
				t.Errorf("%s: placeholder carries a link-status metric", s.key())
			}
		default:
			t.Errorf("sample from unexpected interface %q", s.Interface)
		}
	}
	for _, iface := range []string{"swp3", "swp4"} {
		if !placeholders[iface] {
			t.Errorf("missing placeholder row for empty module %s", iface)
		}
	}
}

// TestMixedTelemetryVersions runs a switch with one Credo telemetry 2.x cable and
// one 1.x cable. Both decode fully through zfctl; only the 2.x cable reports a
// laser temperature, and inventory shows each module's telemetry version.
func TestMixedTelemetryVersions(t *testing.T) {
	addr := startServer(t, "0-1", "0:CFZ8D8S2M12BA1HW@v2,1:CFZ4D4S1M12EA1OR")
	samples := waitForSamples(t, addr, wantSamples)

	for _, s := range samples {
		_, hasLaser := s.Metrics["laser-temperature"]
		media := strings.EqualFold(s.Side, "media")
		switch {
		case s.Interface == "swp1" && media && !hasLaser:
			t.Errorf("%s: 2.x media sample has no laser-temperature", s.key())
		case s.Interface == "swp2" && hasLaser:
			t.Errorf("%s: 1.x sample reports a laser-temperature", s.key())
		}
		if v, ok := s.num(t, "snr"); !ok || v < 20 || v > 30 {
			t.Errorf("%s: snr = %v (ok=%v), want ~25 for both versions", s.key(), v, ok)
		}
		want := 1.0
		if s.Interface == "swp1" {
			want = 2
		}
		if v, ok := s.num(t, "telemetry-version"); !ok || v != want {
			t.Errorf("%s: telemetry-version = %v (ok=%v), want %v", s.key(), v, ok, want)
		}
	}

	// Inventory is filled by the module check; give the first probe a moment.
	type invRow struct {
		Interface string `json:"interface"`
		Telemetry *int   `json:"telemetry_version"`
	}
	deadline := time.Now().Add(20 * time.Second)
	var rows []invRow
	for time.Now().Before(deadline) {
		out, err := exec.Command(ctlBin, "inventory", "--addr", addr, "--json", "--timeout", "3s").Output()
		if err == nil && json.Unmarshal(out, &rows) == nil {
			ready := 0
			for _, r := range rows {
				if r.Telemetry != nil {
					ready++
				}
			}
			if ready == 2 {
				break
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	want := map[string]int{"swp1": 2, "swp2": 1}
	for _, r := range rows {
		if w, ok := want[r.Interface]; ok && (r.Telemetry == nil || *r.Telemetry != w) {
			t.Errorf("%s telemetry_version = %v, want %d", r.Interface, r.Telemetry, w)
		}
	}
}

// TestTLSEndToEnd repeats the core happy path over a TLS-secured socket: the
// server loads a generated self-signed certificate and zfctl connects with
// -tls, confirming the encrypted transport path works the same as plaintext.
func TestTLSEndToEnd(t *testing.T) {
	requireStack(t)
	certPath, keyPath := genCert(t)
	addr := startServer(t, "0-1", simModulesDefault, "-tls-cert", certPath, "-tls-key", keyPath)

	samples := waitForSamples(t, addr, wantSamples, "--tls", "--tls-skip-verify")
	for _, s := range samples {
		if up, ok := s.Metrics["link-status"].(bool); !ok || !up {
			t.Errorf("%s: link-status = %v over TLS, want true", s.key(), s.Metrics["link-status"])
		}
	}
}

// TestTableOutput exercises the default (non-JSON) zfctl renderer to make
// sure the human-facing table has its header and one row per sample.
func TestTableOutput(t *testing.T) {
	addr := startServer(t, "0-1", simModulesDefault)
	waitForSamples(t, addr, wantSamples)

	out, err := exec.Command(ctlBin, "telemetry", "--addr", addr, "--timeout", "3s").Output()
	if err != nil {
		t.Fatalf("zfctl table: %v", err)
	}
	text := string(out)
	for _, col := range []string{"INTERFACE", "SIDE", "TARGET", "LINK", "SNR"} {
		if !strings.Contains(text, col) {
			t.Errorf("table output missing column %q\n%s", col, text)
		}
	}
	dataLines := 0
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "swp") {
			dataLines++
		}
	}
	if dataLines != wantSamples {
		t.Errorf("table has %d data rows, want %d", dataLines, wantSamples)
	}
}

// TestTelemetryFilters checks that the telemetry subcommand's -interface/-dport
// /-side/-target flags narrow the snapshot to matching links only.
func TestTelemetryFilters(t *testing.T) {
	addr := startServer(t, "0-1", simModulesDefault)
	waitForSamples(t, addr, wantSamples)

	cases := []struct {
		name  string
		flags []string
		want  int
		check func(s sample) bool
	}{
		{"interface", []string{"swp1"}, 2 * 2 * 2, func(s sample) bool { return s.Interface == "swp1" }},
		{"interface+side", []string{"swp1", "--side", "host"}, 2 * 2, func(s sample) bool { return s.Interface == "swp1" && s.Side == "host" }},
		{"interface+dport+target", []string{"swp2", "--dport", "0", "--target", "local"}, 2, func(s sample) bool {
			return s.Interface == "swp2" && s.Dport == 0 && s.Target == "local"
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := fetchSamples(addr, tc.flags...)
			if err != nil {
				t.Fatalf("fetch: %v", err)
			}
			if len(got) != tc.want {
				t.Fatalf("filtered snapshot has %d samples, want %d", len(got), tc.want)
			}
			for _, s := range got {
				if !tc.check(s) {
					t.Errorf("sample %s leaked past filter %v", s.key(), tc.flags)
				}
			}
		})
	}
}

// waitLinkDownCounters polls until every sample's link-down-counter satisfies
// pred, or fails after a deadline. It proves a clear propagated through the
// hardware CDB, the simulator state file, and the next collector sweep.
func waitLinkDownCounters(t *testing.T, addr string, pred func(s sample, v float64) bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		got, err := fetchSamples(addr)
		if err == nil && len(got) == wantSamples {
			all := true
			for _, s := range got {
				v, ok := s.num(t, "link-down-counter")
				if !ok || !pred(s, v) {
					all = false
					break
				}
			}
			if all {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("link-down-counter did not reach the expected state after clear")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// TestClearCounters clears every link through zfctl -clear and confirms the
// simulator's seeded link-down counters all fall to zero on the next poll.
func TestClearCounters(t *testing.T) {
	addr := startServer(t, "0-1", simModulesDefault)
	before := waitForSamples(t, addr, wantSamples)

	seeded := false
	for _, s := range before {
		if v, ok := s.num(t, "link-down-counter"); ok && v > 0 {
			seeded = true
		}
	}
	if !seeded {
		t.Fatal("no sample had a non-zero link-down-counter to clear")
	}

	if out, err := exec.Command(ctlBin, "telemetry", "clear", "all", "--addr", addr, "--timeout", "5s").CombinedOutput(); err != nil {
		t.Fatalf("zfctl telemetry clear: %v\n%s", err, out)
	}
	waitLinkDownCounters(t, addr, func(_ sample, v float64) bool { return v == 0 })
}

// TestClearCountersScoped clears only swp1 and confirms swp1 reaches zero
// while swp2's seeded counter is left untouched, proving scope filtering.
func TestClearCountersScoped(t *testing.T) {
	addr := startServer(t, "0-1", simModulesDefault)
	waitForSamples(t, addr, wantSamples)

	if out, err := exec.Command(ctlBin, "telemetry", "clear", "swp1", "--addr", addr, "--timeout", "5s").CombinedOutput(); err != nil {
		t.Fatalf("zfctl telemetry clear swp1: %v\n%s", err, out)
	}
	waitLinkDownCounters(t, addr, func(s sample, v float64) bool {
		if s.Interface == "swp1" {
			return v == 0
		}
		return v > 0 // swp2 keeps its seeded counter
	})
}

// TestJobPerInterface runs a clear across a down and a staging interface and
// confirms `jobs --id` reports each interface's outcome: swp1 blocked with the
// mode as the reason, swp2 succeeded. The job list itself carries no
// per-interface data.
func TestJobPerInterface(t *testing.T) {
	addr := startServer(t, "0-1", simModulesDefault)
	waitForSamples(t, addr, wantSamples)

	if out, err := exec.Command(ctlBin, "state", "set-mode", "swp1", "down", "--addr", addr, "--timeout", "5s").CombinedOutput(); err != nil {
		t.Fatalf("set-mode swp1 down: %v\n%s", err, out)
	}
	// clear is a user job queued behind set-mode, so swp1 is down by the time it runs.
	if out, err := exec.Command(ctlBin, "telemetry", "clear", "all", "--addr", addr, "--timeout", "10s").CombinedOutput(); err != nil {
		t.Fatalf("zfctl telemetry clear: %v\n%s", err, out)
	}

	type ifaceRow struct {
		Interface  string `json:"interface"`
		Planned    int    `json:"planned"`
		Succeeded  int    `json:"succeeded"`
		Blocked    int    `json:"blocked"`
		LastReason string `json:"last_reason"`
	}
	type jobJSON struct {
		ID         int64      `json:"id"`
		Kind       string     `json:"kind"`
		Interfaces []ifaceRow `json:"interfaces"`
	}

	out, err := exec.Command(ctlBin, "jobs", "--addr", addr, "--json", "--timeout", "5s").Output()
	if err != nil {
		t.Fatalf("zfctl jobs: %v", err)
	}
	var list []jobJSON
	if err := json.Unmarshal(out, &list); err != nil {
		t.Fatalf("decode jobs: %v (%s)", err, out)
	}
	var id int64
	for _, j := range list {
		if j.Kind == "clear-counters" {
			id = j.ID
		}
		if len(j.Interfaces) != 0 {
			t.Errorf("job list entry #%d carried per-interface results", j.ID)
		}
	}
	if id == 0 {
		t.Fatalf("no clear-counters job in %s", out)
	}

	idArg := strconv.FormatInt(id, 10)
	out, err = exec.Command(ctlBin, "jobs", "--id", idArg, "--addr", addr, "--json", "--timeout", "5s").Output()
	if err != nil {
		t.Fatalf("zfctl jobs --id: %v", err)
	}
	var job jobJSON
	if err := json.Unmarshal(out, &job); err != nil {
		t.Fatalf("decode job: %v (%s)", err, out)
	}
	got := map[string]ifaceRow{}
	for _, r := range job.Interfaces {
		got[r.Interface] = r
	}
	if r := got["swp1"]; r.Planned != 8 || r.Blocked != 8 || !strings.Contains(r.LastReason, "down") {
		t.Errorf("swp1 = %+v, want planned 8, blocked 8, reason naming mode down", r)
	}
	if r := got["swp2"]; r.Planned != 8 || r.Succeeded != 8 || r.Blocked != 0 {
		t.Errorf("swp2 = %+v, want planned 8, succeeded 8", r)
	}

	// The human table shows both interfaces.
	table, err := exec.Command(ctlBin, "jobs", "--id", idArg, "--interfaces", "--addr", addr, "--timeout", "5s").Output()
	if err != nil {
		t.Fatalf("zfctl jobs --interfaces: %v", err)
	}
	for _, want := range []string{"INTERFACE", "swp1", "swp2"} {
		if !strings.Contains(string(table), want) {
			t.Errorf("--interfaces output missing %q:\n%s", want, table)
		}
	}
}

// ---- event-log capture -----------------------------------------------------

// isEventNotif reports whether a notification carries an event-log entry (its
// prefix contains an "event-log" element) rather than a telemetry sample.
func isEventNotif(n *gpb.Notification) bool {
	for _, e := range n.GetPrefix().GetElem() {
		if e.Name == "event-log" {
			return true
		}
	}
	return false
}

// isFirmwareNotif reports whether a notification carries a firmware reading (its
// prefix contains a "firmware" element) rather than a telemetry sample.
func isFirmwareNotif(n *gpb.Notification) bool {
	for _, e := range n.GetPrefix().GetElem() {
		if e.Name == "firmware" {
			return true
		}
	}
	return false
}

// wantEvents is the seeded event count served end to end. Each module's log
// (interface, target, module) carries the 5 records seeded per cable by the
// simulator. Event logs are per module: one local module per cable, and both sim
// cables are straight (host==media lanes -> one far-end module each). So the
// logs are: local = 2 cables × 1 = 2, remote = 2 cables × 1 = 2.
const wantEvents = (2 + 2) * 5

type eventEntry struct {
	Interface        string `json:"name"`
	Target           string `json:"target"`
	Module           int    `json:"module"`
	UID              uint64 `json:"uid"`
	Timestamp        string `json:"timestamp"`
	CaptureTimestamp string `json:"capture_timestamp"`
	Event            string `json:"event"`
	EventID          int    `json:"event_id"`
	Detail1          string `json:"detail1"`
	Detail2          string `json:"detail2"`
}

func fetchEvents(addr string, extra ...string) ([]eventEntry, error) {
	args := append([]string{"eventlogs", "--addr", addr, "--json", "--timeout", "3s"}, extra...)
	out, err := exec.Command(ctlBin, args...).Output()
	if err != nil {
		return nil, err
	}
	var got []eventEntry
	if err := json.Unmarshal(out, &got); err != nil {
		return nil, fmt.Errorf("decode zfctl events json: %w (%s)", err, out)
	}
	return got, nil
}

// waitForEvents polls zfctl eventlogs until exactly want entries are present.
func waitForEvents(t *testing.T, addr string, want int) []eventEntry {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	last := -1
	for time.Now().Before(deadline) {
		if got, err := fetchEvents(addr); err == nil {
			last = len(got)
			if len(got) == want {
				return got
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d event-log entries (last saw %d)", want, last)
	return nil
}

// TestEventLogCapture verifies event-log records are read from module flash via
// CDB 0x8010, resumed per link, and served through zfctl -events. The
// collector captures once at startup, so the test polls until all seeded
// records have been drained.
func TestEventLogCapture(t *testing.T) {
	addr := startServer(t, "0-1", simModulesDefault)
	waitForSamples(t, addr, wantSamples)

	var events []eventEntry
	deadline := time.Now().Add(20 * time.Second)
	last := -1
	for time.Now().Before(deadline) {
		if got, err := fetchEvents(addr); err == nil {
			last = len(got)
			if len(got) == wantEvents {
				events = got
				break
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	if events == nil {
		t.Fatalf("timed out waiting for %d event-log entries (last saw %d)", wantEvents, last)
	}

	// Every link must carry the full seeded backlog (proving the drain loop
	// resumes past a full batch), and a known record must decode correctly.
	perLink := map[string]int{}
	var firmware *eventEntry
	for i, e := range events {
		perLink[fmt.Sprintf("%s/%s/%d", e.Interface, e.Target, e.Module)]++
		if e.EventID == 0x0200 {
			firmware = &events[i]
		}
		if e.Timestamp == "" {
			t.Errorf("entry uid %d has empty timestamp", e.UID)
		}
		if e.CaptureTimestamp == "" {
			t.Errorf("entry uid %d has empty capture timestamp", e.UID)
		}
		if e.Target != "local" && e.Target != "remote" {
			t.Errorf("entry uid %d has unexpected target %q", e.UID, e.Target)
		}
	}
	for k, n := range perLink {
		if n != 5 {
			t.Errorf("link %s has %d events, want 5 seeded", k, n)
		}
	}
	if firmware == nil {
		t.Fatal("no Firmware Update (0x0200) event decoded")
	}
	if firmware.Event != "Firmware Update" {
		t.Errorf("event 0x0200 name = %q, want Firmware Update", firmware.Event)
	}
}

// TestEventLogFilters checks that the eventlogs subcommand's interface,
// --target and --module flags narrow the captured backlog to matching modules
// only, and that --dport is not accepted (event logs are per module).
func TestEventLogFilters(t *testing.T) {
	addr := startServer(t, "0-1", simModulesDefault)
	waitForSamples(t, addr, wantSamples)

	// Wait for the full backlog to drain before filtering.
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if got, err := fetchEvents(addr); err == nil && len(got) == wantEvents {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}

	cases := []struct {
		name  string
		flags []string
		want  int
		check func(e eventEntry) bool
	}{
		{"interface", []string{"swp1"}, (1 + 1) * 5, func(e eventEntry) bool { return e.Interface == "swp1" }},
		{"interface+target", []string{"swp1", "--target", "local"}, 1 * 5, func(e eventEntry) bool { return e.Interface == "swp1" && e.Target == "local" }},
		{"interface+module+target", []string{"swp2", "--module", "0", "--target", "remote"}, 5, func(e eventEntry) bool {
			return e.Interface == "swp2" && e.Module == 0 && e.Target == "remote"
		}},
		{"module that does not exist", []string{"swp2", "-m", "1", "--target", "remote"}, 0, func(eventEntry) bool { return false }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := fetchEvents(addr, tc.flags...)
			if err != nil {
				t.Fatalf("fetch: %v", err)
			}
			if len(got) != tc.want {
				t.Fatalf("filtered events = %d, want %d", len(got), tc.want)
			}
			for _, e := range got {
				if !tc.check(e) {
					t.Errorf("event %s/%s/%d uid %d leaked past filter %v", e.Interface, e.Target, e.Module, e.UID, tc.flags)
				}
			}
		})
	}
	if _, err := fetchEvents(addr, "swp2", "--dport", "0"); err == nil {
		t.Error("eventlogs --dport was accepted; want an unknown-flag error")
	}
}

// TestBreakoutEventLogsPerModule runs a 1:2 breakout cable: its two far-end
// modules each have their own event log (tagged 0xFA00+module in the sim), read
// once per module, and served under module 0 and module 1. Remote telemetry on
// dports 2 and 3 belongs to far-end module 1.
func TestBreakoutEventLogsPerModule(t *testing.T) {
	addr := startServer(t, "0", "0:CFZ8D8S2M12BA1HW@bo2")
	// 4 dports × 2 sides × 2 targets.
	samples := waitForSamples(t, addr, 16)
	for _, s := range samples {
		want := 0
		if s.Target == "remote" {
			want = s.Dport / 2
		}
		if s.Module != want {
			t.Errorf("%s: module %d, want %d", s.key(), s.Module, want)
		}
	}

	const want = 5 + 3 + 3 // local log + two far-end logs
	var events []eventEntry
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if got, err := fetchEvents(addr); err == nil && len(got) == want {
			events = got
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if len(events) != want {
		t.Fatalf("timed out waiting for %d event-log entries", want)
	}
	far, err := fetchEvents(addr, "swp1", "--target", "remote", "-m", "1")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(far) != 3 {
		t.Fatalf("remote module 1 has %d entries, want 3", len(far))
	}
	for _, e := range far {
		if e.Module != 1 || !strings.EqualFold(e.Detail1, "0x0000FA01") {
			t.Errorf("remote module 1 entry uid %d: module %d detail1 %s, want module 1 tagged 0xFA01", e.UID, e.Module, e.Detail1)
		}
	}
}

// TestEventLogClear wipes event logs through zfctl eventlogs -clear and
// confirms the served snapshot empties for the wiped scope. A scoped clear
// (swp1) must leave swp2's entries intact.
func TestEventLogClear(t *testing.T) {
	addr := startServer(t, "0-1", simModulesDefault)
	waitForSamples(t, addr, wantSamples)
	waitForEvents(t, addr, wantEvents)

	// Scoped wipe: only swp1.
	if out, err := exec.Command(ctlBin, "eventlogs", "clear", "swp1", "--addr", addr, "--timeout", "5s").CombinedOutput(); err != nil {
		t.Fatalf("zfctl eventlogs clear swp1: %v\n%s", err, out)
	}
	got, err := fetchEvents(addr)
	if err != nil {
		t.Fatalf("fetch after scoped clear: %v", err)
	}
	for _, e := range got {
		if e.Interface == "swp1" {
			t.Errorf("swp1 event uid %d survived a scoped wipe", e.UID)
		}
	}
	if len(got) != (1+1)*5 { // swp2: local dport0 (1) + remote far-end module (1) = 2 links × 5 events
		t.Fatalf("after scoped clear: %d events, want %d (swp2 only)", len(got), (1+1)*5)
	}

	// Full wipe: everything.
	if out, err := exec.Command(ctlBin, "eventlogs", "clear", "all", "--addr", addr, "--timeout", "5s").CombinedOutput(); err != nil {
		t.Fatalf("zfctl eventlogs clear all: %v\n%s", err, out)
	}
	if got, err := fetchEvents(addr); err != nil {
		t.Fatalf("fetch after full clear: %v", err)
	} else if len(got) != 0 {
		t.Fatalf("after full clear: %d events, want 0", len(got))
	}
}

// TestEventLogSyncTime runs zfctl time sync and confirms the
// command drives the CDB path end to end and reports success.
func TestEventLogSyncTime(t *testing.T) {
	addr := startServer(t, "0-1", simModulesDefault)
	waitForSamples(t, addr, wantSamples)

	out, err := exec.Command(ctlBin, "time", "sync", "all", "--addr", addr, "--timeout", "5s").CombinedOutput()
	if err != nil {
		t.Fatalf("zfctl time sync: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "synced") {
		t.Errorf("sync-time output = %q, want confirmation", out)
	}
}

// scheduleRow mirrors the zfctl schedules --json shape.
type scheduleRow struct {
	Name     string `json:"name"`
	Interval string `json:"interval"`
	Enabled  bool   `json:"enabled"`
}

func fetchSchedules(t *testing.T, addr string) map[string]scheduleRow {
	t.Helper()
	out, err := exec.Command(ctlBin, "schedules", "--addr", addr, "--json", "--timeout", "3s").Output()
	if err != nil {
		t.Fatalf("zfctl schedules: %v", err)
	}
	var rows []scheduleRow
	if err := json.Unmarshal(out, &rows); err != nil {
		t.Fatalf("decode schedules json: %v (%s)", err, out)
	}
	byName := map[string]scheduleRow{}
	for _, r := range rows {
		byName[r.Name] = r
	}
	return byName
}

// TestConfigFileInWorkingDir starts the server in a directory holding
// zf-gnmi-data/config.yaml and confirms it loads it: the setting reaches the
// collector, and the log names the file.
func TestConfigFileInWorkingDir(t *testing.T) {
	requireStack(t)
	wd := t.TempDir()
	cfg := filepath.Join(wd, "zf-gnmi-data", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, []byte("time-sync-interval: 7m\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	serverWorkDir = wd
	t.Cleanup(func() { serverWorkDir = "" })
	addr, log := startServerEnv(t, nil, "0-1", simModulesDefault)

	sched := fetchSchedules(t, addr)
	if got := sched["time-sync"].Interval; got != (7 * time.Minute).String() {
		t.Errorf("time-sync interval = %q, want 7m0s from %s", got, cfg)
	}
	if !strings.Contains(log.String(), `msg="config file loaded" path=`+cfg) {
		t.Errorf("server log does not report loading %s:\n%s", cfg, log.String())
	}
}

func TestSchedulesListAndToggle(t *testing.T) {
	addr := startServer(t, "0-1", simModulesDefault)
	waitForSamples(t, addr, wantSamples)

	sched := fetchSchedules(t, addr)
	for _, name := range []string{"telemetry", "event-log", "time-sync", "auto-shutdown"} {
		if _, ok := sched[name]; !ok {
			t.Fatalf("schedule %q missing from %v", name, sched)
		}
	}
	if _, ok := sched["module-probe"]; ok || len(sched) != 4 { // there is no probe schedule: workers characterize on their own
		t.Errorf("schedules = %v, want exactly telemetry, event-log, time-sync and auto-shutdown (no probe schedule)", sched)
	}

	// Disable time-sync and confirm the change is reflected.
	if out, err := exec.Command(ctlBin, "schedules", "disable", "time-sync", "--addr", addr, "--timeout", "3s").CombinedOutput(); err != nil {
		t.Fatalf("zfctl schedules disable: %v\n%s", err, out)
	}
	if got := fetchSchedules(t, addr)["time-sync"]; got.Enabled {
		t.Errorf("time-sync still enabled after disable: %+v", got)
	}

	// Re-enable and confirm.
	if out, err := exec.Command(ctlBin, "schedules", "enable", "time-sync", "--addr", addr, "--timeout", "3s").CombinedOutput(); err != nil {
		t.Fatalf("zfctl schedules enable: %v\n%s", err, out)
	}
	if got := fetchSchedules(t, addr)["time-sync"]; !got.Enabled {
		t.Errorf("time-sync still disabled after enable: %+v", got)
	}

	// An unknown schedule name is rejected.
	if out, err := exec.Command(ctlBin, "schedules", "enable", "nope", "--addr", addr, "--timeout", "3s").CombinedOutput(); err == nil {
		t.Errorf("enable unknown schedule succeeded, want error\n%s", out)
	}
}

type stateRow struct {
	Interface string `json:"interface"`
	Mode      string `json:"mode"`
	Part      string `json:"part_number"`
}

func fetchState(addr string) (map[string]stateRow, error) {
	out, err := exec.Command(ctlBin, "state", "--addr", addr, "--json", "--timeout", "3s").Output()
	if err != nil {
		return nil, err
	}
	var rows []stateRow
	if err := json.Unmarshal(out, &rows); err != nil {
		return nil, fmt.Errorf("decode zfctl json: %w (%s)", err, out)
	}
	m := map[string]stateRow{}
	for _, r := range rows {
		m[r.Interface] = r
	}
	return m, nil
}

// TestFreshServerStartsProvisioning walks the bringup flow: a fresh server lists
// its interfaces as provisioning and collects nothing, but each module's worker
// characterizes it anyway so the inventory fills in; promoting to staging
// starts collection.
func TestFreshServerStartsProvisioning(t *testing.T) {
	addr := startServerRaw(t, "0-1", simModulesDefault)

	// The workers characterize their modules on their own, in provisioning.
	var state map[string]stateRow
	var err error
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if state, err = fetchState(addr); err == nil && len(state) == 2 && state["swp1"].Part != "" && state["swp2"].Part != "" {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	for _, iface := range []string{"swp1", "swp2"} {
		row, ok := state[iface]
		if !ok {
			t.Fatalf("state missing %s (err=%v, got %v)", iface, err, state)
		}
		if row.Mode != "provisioning" {
			t.Errorf("%s mode = %q, want provisioning", iface, row.Mode)
		}
		if row.Part == "" {
			t.Errorf("%s has no part number: the worker should characterize it in provisioning", iface)
		}
	}

	// Several 500ms poll intervals pass with no background collection: each
	// interface shows only a provisioning placeholder, with no metrics read.
	time.Sleep(1500 * time.Millisecond)
	if got, err := fetchSamples(addr); err != nil || len(got) != 2 {
		t.Errorf("samples while provisioning = %d (err=%v), want 2 placeholders", len(got), err)
	} else {
		for _, s := range got {
			if s.Metrics["status"] != "provisioning" || len(s.Metrics) != 2 {
				t.Errorf("%s metrics = %v, want only status and operation-mode (provisioning)", s.Interface, s.Metrics)
			}
		}
	}

	if got, err := fetchEvents(addr); err != nil || len(got) != 0 {
		t.Errorf("events while provisioning = %d (err=%v), want 0", len(got), err)
	}

	promoteAll(t, addr)
	waitForSamples(t, addr, wantSamples)
	waitForEvents(t, addr, wantEvents)
}

// routineRow is the per-interface last-routine outcome `zfctl state --json`
// reports for each of the worker's periodic routines.
type routineRow struct {
	LastAt string `json:"last_at"`
	OK     bool   `json:"ok"`
	Links  int    `json:"links"`
	Failed int    `json:"failed"`
	Reason string `json:"reason"`
}

type stateWithRoutines struct {
	Interface string      `json:"interface"`
	Telemetry *routineRow `json:"telemetry"`
	EventLog  *routineRow `json:"event_log"`
}

// waitForTelemetryRoutine polls link state until iface's last telemetry routine,
// newer than after, satisfies match, and returns it.
func waitForTelemetryRoutine(t *testing.T, addr, iface, after string, match func(routineRow) bool) routineRow {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		out, err := exec.Command(ctlBin, "state", iface, "--json", "--addr", addr, "--timeout", "3s").Output()
		if err == nil {
			var rows []stateWithRoutines
			if json.Unmarshal(out, &rows) == nil {
				for _, r := range rows {
					if r.Interface == iface && r.Telemetry != nil && r.Telemetry.LastAt > after && match(*r.Telemetry) {
						return *r.Telemetry
					}
				}
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("%s: no matching telemetry routine after %q within 30s", iface, after)
	return routineRow{}
}

// TestFailingInterfaceVisibleInState turns on the simulator's fault file for
// module 1 (swp2) on a running server and confirms the interface's worker
// reports its telemetry routine failing with the simulator's reason in link
// state, while swp1 keeps passing; and that swp2 recovers once the fault
// clears.
func TestFailingInterfaceVisibleInState(t *testing.T) {
	failFile := filepath.Join(t.TempDir(), "sim-fail")
	addr, _ := startServerEnv(t, []string{"CREDO_SIM_FAIL_FILE=" + failFile}, "0-1", simModulesDefault)
	waitForSamples(t, addr, wantSamples)
	healthy := waitForTelemetryRoutine(t, addr, "swp2", "", func(p routineRow) bool { return p.OK && p.Links == 8 })

	if err := os.WriteFile(failFile, []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	failed := waitForTelemetryRoutine(t, addr, "swp2", healthy.LastAt, func(p routineRow) bool { return !p.OK })
	if !strings.Contains(failed.Reason, "simulated failure") {
		t.Errorf("swp2 reason = %q, want the simulator's error", failed.Reason)
	}
	if swp1 := waitForTelemetryRoutine(t, addr, "swp1", healthy.LastAt, func(p routineRow) bool { return true }); !swp1.OK {
		t.Errorf("swp1 = %+v, want still passing while swp2 faults", swp1)
	}

	if err := os.Remove(failFile); err != nil {
		t.Fatal(err)
	}
	// swp2's transport failures expired its identity; its worker re-reads it,
	// holds a failed re-read for 10 s, then characterizes it again and the
	// periodic routine resumes.
	waitForTelemetryRoutine(t, addr, "swp2", failed.LastAt, func(p routineRow) bool { return p.OK && p.Links == 8 })
	waitForSamples(t, addr, wantSamples)
}

// ---- test-only TLS certificate --------------------------------------------

// genCert writes a throwaway self-signed cert/key for 127.0.0.1 and returns
// their paths.
func genCert(t *testing.T) (certPath, keyPath string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "zf-gnmi-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	dir := t.TempDir()
	certPath = filepath.Join(dir, "cert.pem")
	keyPath = filepath.Join(dir, "key.pem")

	writePEM(t, certPath, "CERTIFICATE", der)
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	writePEM(t, keyPath, "EC PRIVATE KEY", keyDER)
	return certPath, keyPath
}

func writePEM(t *testing.T, path, blockType string, der []byte) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create %s: %v", path, err)
	}
	defer f.Close()
	if err := pem.Encode(f, &pem.Block{Type: blockType, Bytes: der}); err != nil {
		t.Fatalf("encode pem: %v", err)
	}
}

// TestStateSurvivesRestart covers the on-disk state store end to end: interface
// modes and event-log cursors written by one server are restored by the next one
// sharing its zf-gnmi-data/, so after a restart the interfaces are still staged
// without a new set-mode and the drained event logs are not re-read.
func TestStateSurvivesRestart(t *testing.T) {
	home := t.TempDir()
	env := []string{"HOME=" + home}
	dir := filepath.Join(home, "zf-gnmi-data")
	lockPath := filepath.Join(dir, "zf-gnmi.pid")
	serverWorkDir = home
	t.Cleanup(func() { serverWorkDir = "" })

	addr, _ := startServerEnv(t, env, "0-1", simModulesDefault,
		"-lock-file", lockPath) // promotes swp1, swp2 to staging
	waitForEvents(t, addr, wantEvents)
	// The cursors are written at the end of the capture pass that drained them.
	const wantCursors = 4 // two modules × (local + remote)
	var dump stateDump
	waitFor(t, "cursors persisted", func() bool {
		d, err := fetchStateDump(addr)
		dump = d
		return err == nil && len(d.Cursors) == wantCursors && len(d.Modes) == 2
	})
	if dump.Path != filepath.Join(dir, "state.db") {
		t.Errorf("state store path = %q, want under %s", dump.Path, dir)
	}

	// Stop the first server the hard way: the state must already be on disk.
	b, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatalf("read lock file: %v", err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	if p, err := os.FindProcess(pid); err != nil || p.Kill() != nil {
		t.Fatalf("kill first server pid %d: %v", pid, err)
	}
	waitFor(t, "lock released", func() bool {
		l, err := lockfile.Acquire(lockPath)
		if err != nil {
			return false
		}
		l.Release()
		return true
	})

	addr, _ = startServerRawEnv(t, env, "0-1", simModulesDefault,
		"-lock-file", lockPath) // no promotion this time
	waitFor(t, "modes restored", func() bool {
		st, err := fetchState(addr)
		return err == nil && st["swp1"].Mode == "staging" && st["swp2"].Mode == "staging"
	})
	// Let a few capture passes run (1s interval): none may re-read the backlog.
	waitFor(t, "a capture pass after restart", func() bool {
		out, err := exec.Command(ctlBin, "state", "--addr", addr, "--json", "--timeout", "3s").Output()
		if err != nil {
			return false
		}
		var rows []stateWithRoutines
		if json.Unmarshal(out, &rows) != nil {
			return false
		}
		seen := map[string]bool{}
		for _, row := range rows {
			seen[row.Interface] = row.EventLog != nil
		}
		return seen["swp1"] && seen["swp2"]
	})
	if got, err := fetchEvents(addr); err != nil || len(got) != 0 {
		t.Errorf("after restart the capture re-read %d entries (err %v), want 0", len(got), err)
	}
}

type stateDump struct {
	Path    string            `json:"path"`
	Cursors []json.RawMessage `json:"cursors"`
	Modes   []json.RawMessage `json:"modes"`
}

func fetchStateDump(addr string) (stateDump, error) {
	out, err := exec.Command(ctlBin, "state", "dump", "--addr", addr, "--json", "--timeout", "3s").Output()
	if err != nil {
		return stateDump{}, err
	}
	var d stateDump
	if err := json.Unmarshal(out, &d); err != nil {
		return stateDump{}, fmt.Errorf("decode state dump: %w (%s)", err, out)
	}
	return d, nil
}

// waitFor polls cond for up to 20s, failing the test with what if it never holds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
