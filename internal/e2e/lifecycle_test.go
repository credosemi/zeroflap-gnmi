package e2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"

	"github.com/credosemi/zf-gnmi/internal/lockfile"
)

// e2eVersion is the version TestMain stamps into the server it builds.
const e2eVersion = "0.0.0-e2e"

// TestVersion: -version prints the build version and exits without reading a
// data folder or taking the lock, and a running server reports the same
// version at credo:/system/version. An installer relies on both: the first to
// check a staged binary while another copy runs, the second to confirm what is
// running.
func TestVersion(t *testing.T) {
	requireStack(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, serverBin, "-version")
	cmd.Dir = t.TempDir() // no zf-gnmi-data here; -version must not need one
	// stdout only: the simsysfs build logs a "simulated modules" warning to
	// stderr from init, before main runs.
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("-version: %v\n%s%s", err, out, stderr.String())
	}
	if got := strings.TrimSpace(string(out)); got != e2eVersion {
		t.Errorf("-version printed %q, want %q", got, e2eVersion)
	}

	addr := startServerRaw(t, "0-1", simModulesDefault)
	client, gctx, done := dialGNMI(t, addr)
	defer done()
	var resp *gpb.GetResponse
	deadline := time.Now().Add(20 * time.Second)
	for {
		resp, err = client.Get(gctx, &gpb.GetRequest{Path: []*gpb.Path{{
			Origin: "credo", Elem: []*gpb.PathElem{{Name: "system"}, {Name: "version"}},
		}}})
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond) // not listening yet
	}
	if err != nil {
		t.Fatalf("Get system/version: %v", err)
	}
	var got string
	for _, n := range resp.GetNotification() {
		for _, u := range n.GetUpdate() {
			if elems := u.GetPath().GetElem(); len(elems) > 0 && elems[len(elems)-1].GetName() == "version" {
				got = u.GetVal().GetStringVal()
			}
		}
	}
	if got != e2eVersion {
		t.Errorf("system/version = %q, want %q", got, e2eVersion)
	}
}

// TestCheckConfig: -check-config validates zf-gnmi-data/config.yaml in the
// working directory the way a start would, without starting: exit 0 for no
// file or a good one, exit 2 naming the problem otherwise. An installer can run
// it on a staged binary before stopping the running daemon.
func TestCheckConfig(t *testing.T) {
	requireStack(t)
	run := func(dir string) (int, string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, serverBin, "-check-config")
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if ctx.Err() != nil {
			t.Fatalf("-check-config did not exit: %s", out)
		}
		code := 0
		if exitErr, ok := err.(*exec.ExitError); ok {
			code = exitErr.ExitCode()
		} else if err != nil {
			t.Fatalf("-check-config: %v", err)
		}
		return code, string(out)
	}
	writeConfig := func(body string, mode os.FileMode) string {
		t.Helper()
		dir := t.TempDir()
		data := filepath.Join(dir, "zf-gnmi-data")
		if err := os.Mkdir(data, 0o755); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(data, "config.yaml")
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil { // WriteFile's mode is masked by umask
			t.Fatal(err)
		}
		return dir
	}

	if code, out := run(t.TempDir()); code != 0 || !strings.Contains(out, "config ok") {
		t.Errorf("no config file: exit %d, %q; want 0 and config ok", code, out)
	}
	if code, out := run(writeConfig("module-range: 0-3\n# an operator note\n", 0o644)); code != 0 || !strings.Contains(out, "config.yaml") {
		t.Errorf("valid config: exit %d, %q; want 0 naming the file", code, out)
	}
	if code, out := run(writeConfig("no-such-setting: 1\n", 0o644)); code != 2 || !strings.Contains(out, "no-such-setting") {
		t.Errorf("unknown key: exit %d, %q; want 2 naming the key", code, out)
	}
	if code, out := run(writeConfig("module-range: 0-3\n", 0o666)); code != 2 {
		t.Errorf("group/world-writable config: exit %d, %q; want 2", code, out)
	}
}

// TestSIGTERMWithOpenStream: a SIGTERM ends the server promptly even while a
// client holds a Subscribe stream open, instead of waiting for the client to
// leave. The client sees its stream end, and the process exits (its
// single-instance lock is released) well within stop-timeout.
func TestSIGTERMWithOpenStream(t *testing.T) {
	lock := filepath.Join(t.TempDir(), "zf-gnmi.pid")
	addr := startServer(t, "0-1", simModulesDefault, "-lock-file", lock, "-stop-timeout", "20s")
	waitForSamples(t, addr, wantSamples)

	b, err := os.ReadFile(lock)
	if err != nil {
		t.Fatalf("read lock file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatalf("lock file %q does not hold a pid", b)
	}

	client, _, done := dialGNMI(t, addr)
	defer done()
	sctx, scancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer scancel()
	stream, err := client.Subscribe(sctx)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	if err := stream.Send(&gpb.SubscribeRequest{Request: &gpb.SubscribeRequest_Subscribe{Subscribe: &gpb.SubscriptionList{
		Mode:         gpb.SubscriptionList_STREAM,
		Subscription: []*gpb.Subscription{{Path: &gpb.Path{Origin: "credo", Elem: []*gpb.PathElem{{Name: "interfaces"}}}}},
	}}}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	for synced := false; !synced; {
		resp, err := stream.Recv()
		if err != nil {
			t.Fatalf("Recv before sync: %v", err)
		}
		synced = resp.GetSyncResponse()
	}
	ended := make(chan error, 1)
	go func() {
		for {
			if _, err := stream.Recv(); err != nil {
				ended <- err
				return
			}
		}
	}()

	start := time.Now()
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM %d: %v", pid, err)
	}
	// stop-timeout is 20 s, so finishing well inside it means the stream did
	// not hold shutdown open. The collector wait adds at most 15 s on a wedged
	// device; the simulator exits at once.
	const limit = 10 * time.Second
	select {
	case <-ended:
	case <-time.After(limit):
		t.Fatalf("stream still open %v after SIGTERM", limit)
	}
	for {
		// The kernel drops the flock when the process exits.
		if l, err := lockfile.Acquire(lock); err == nil {
			l.Release()
			break
		}
		if time.Since(start) > limit {
			t.Fatalf("server still running %v after SIGTERM", limit)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
