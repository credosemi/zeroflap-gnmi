package config

import (
	"bytes"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/credosemi/zf-gnmi/internal/lockfile"
)

// loadWith runs load with args and an empty working directory, so a stray
// zf-gnmi-data folder cannot leak in.
func loadWith(t *testing.T, args ...string) (*Config, error) {
	t.Helper()
	return load(args, testDeps(t.TempDir()))
}

// loadWithFile runs load with a zf-gnmi-data/config.yaml holding body in the
// working directory.
func loadWithFile(t *testing.T, body string, args ...string) (*Config, error) {
	t.Helper()
	exe := t.TempDir()
	writeDataConfig(t, exe, body)
	return load(args, testDeps(exe))
}

// auto-shutdown-default takes the values the gNMI Set takes, normalized.
func TestAutoShutdownDefault(t *testing.T) {
	for in, want := range map[string]string{"on": "enabled", "Disabled": "disabled", "true": "enabled"} {
		c, err := loadWithFile(t, "auto-shutdown-default: "+in+"\n")
		if err != nil || c.AutoShutdownDefault != want {
			t.Errorf("auto-shutdown-default %q = %q, %v; want %q", in, c.AutoShutdownDefault, err, want)
		}
	}
	if _, err := loadWithFile(t, "auto-shutdown-default: maybe\n"); err == nil {
		t.Error("auto-shutdown-default maybe accepted")
	}
}

// testDeps makes workDir the working directory.
func testDeps(workDir string) loadDeps {
	return loadDeps{
		workDir:  func() (string, error) { return workDir, nil },
		hostname: func() (string, error) { return "test-host", nil },
		euid:     os.Geteuid(),
		stderr:   io.Discard,
	}
}

func TestLoadDefaults(t *testing.T) {
	c, err := loadWith(t)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.ListenAddr != ":9339" {
		t.Errorf("ListenAddr = %q, want :9339", c.ListenAddr)
	}
	if !reflect.DeepEqual(c.Sides, []string{"Media", "Host"}) {
		t.Errorf("Sides = %v, want [Media Host]", c.Sides)
	}
	if !reflect.DeepEqual(c.Targets, []string{"Local", "Remote"}) {
		t.Errorf("Targets = %v, want [Local Remote]", c.Targets)
	}
	if c.Concurrency != 32 || c.Attempts != 3 {
		t.Errorf("numeric defaults wrong: %+v", c)
	}
	if c.PollInterval != 15*time.Second {
		t.Errorf("PollInterval = %v, want 15s", c.PollInterval)
	}
}

func TestLoadFileAndTestFlags(t *testing.T) {
	c, err := loadWithFile(t, "sides: Media\ntarget: Local\ndports: 0,1,2\nconcurrency: 2\n",
		"-listen", "127.0.0.1:1",
		"-module-range", "0-3",
	)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.ListenAddr != "127.0.0.1:1" {
		t.Errorf("ListenAddr = %q", c.ListenAddr)
	}
	if !reflect.DeepEqual(c.Sides, []string{"Media"}) {
		t.Errorf("Sides = %v, want [Media]", c.Sides)
	}
	if !reflect.DeepEqual(c.Dports, []int{0, 1, 2}) {
		t.Errorf("Dports = %v, want [0 1 2]", c.Dports)
	}
	if c.Concurrency != 2 {
		t.Errorf("Concurrency = %d, want 2", c.Concurrency)
	}
}

func TestLoadCSVTrim(t *testing.T) {
	c, err := loadWithFile(t, "sides: \" Media , Host \"\n")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !reflect.DeepEqual(c.Sides, []string{"Media", "Host"}) {
		t.Errorf("Sides = %v, want trimmed [Media Host]", c.Sides)
	}
}

func TestLoadInvalidInputs(t *testing.T) {
	for _, body := range []string{
		"sides: Bogus\n",
		"target: Nowhere\n",
		"dports: 1,x\n",
		"sides: \"\"\n",
	} {
		if _, err := loadWithFile(t, body); err == nil {
			t.Errorf("Load(%q) expected an error", body)
		}
	}
	for _, args := range [][]string{
		{"-threads", "-1"},
		{"-mem-limit", "10XB"},
	} {
		if _, err := loadWith(t, args...); err == nil {
			t.Errorf("Load(%v) expected an error", args)
		}
	}
}

// Only the test flags exist on the command line; every other setting is a
// config-file key.
func TestNonTestFlagRejected(t *testing.T) {
	for _, args := range [][]string{{"-sides", "Media"}, {"-platform", "eos"}, {"-concurrency", "2"}} {
		if _, err := loadWith(t, args...); err == nil || !strings.Contains(err.Error(), "not defined") {
			t.Errorf("Load(%v) = %v, want an undefined-flag error", args, err)
		}
	}
	for _, name := range testFlags {
		args := []string{"-" + name + "=" + testFlagValue(name)}
		if name == "dial-out" { // dial-out alone has no security mode
			args = append(args, "-dial-out-insecure")
		}
		if _, err := loadWith(t, args...); err != nil {
			t.Errorf("test flag -%s rejected: %v", name, err)
		}
	}
}

// testFlagValue is a valid value for a test flag.
func testFlagValue(name string) string {
	switch name {
	case "poll-interval", "event-log-interval", "presence-interval", "stop-timeout", "auto-shutdown-interval":
		return "1s"
	case "auto-shutdown-default":
		return "enabled"
	case "event-log-max-batches", "threads", "firmware-concurrency":
		return "2"
	case "sonic-firmware-port-toggle", "sonic-firmware-pause-dom", "cumulus-firmware-commit-before-reset", "managed", "onboard-far-end":
		return "false"
	case "dial-out-insecure":
		return "true"
	case "dial-out":
		return "127.0.0.1:57401"
	case "mem-limit":
		return "64MiB"
	case "log-level":
		return "debug"
	case "log-format":
		return "json"
	case "module-range":
		return "0-1"
	case "access":
		return "sysfs"
	}
	return "x"
}

// -h lists no flags: the flags are for our own testing, not operators.
func TestHelpListsNoFlags(t *testing.T) {
	var out bytes.Buffer
	d := testDeps(t.TempDir())
	d.stderr = &out
	if _, err := load([]string{"-h"}, d); err == nil {
		t.Fatal("-h returned no error, want flag.ErrHelp")
	}
	if !strings.Contains(out.String(), filepath.Join(DataDirName, ConfigFileName)) {
		t.Errorf("help = %q, want it to point at %s/%s", out.String(), DataDirName, ConfigFileName)
	}
	for _, name := range testFlags {
		if strings.Contains(out.String(), "-"+name) {
			t.Errorf("help mentions -%s:\n%s", name, out.String())
		}
	}
}

// The data folder comes from the working directory; the state file defaults
// into it and the lock to /var/lock, and relative paths in either resolve
// against the data folder.
func TestDataDirStateAndLockFiles(t *testing.T) {
	wd := t.TempDir()
	c, err := load(nil, testDeps(wd))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	data := filepath.Join(wd, DataDirName)
	if c.DataDir != data || c.StateFile != filepath.Join(data, StateFileName) || c.LockFile != lockfile.DefaultPath {
		t.Errorf("DataDir = %q, StateFile = %q, LockFile = %q; want %s, %s/%s, %s",
			c.DataDir, c.StateFile, c.LockFile, data, data, StateFileName, lockfile.DefaultPath)
	}

	wd = t.TempDir()
	writeDataConfig(t, wd, "state-file: sub/s.db\nlock-file: /tmp/x.pid\n")
	if c, err = load(nil, testDeps(wd)); err != nil {
		t.Fatalf("Load: %v", err)
	}
	data = filepath.Join(wd, DataDirName)
	if c.StateFile != filepath.Join(data, "sub", "s.db") || c.LockFile != "/tmp/x.pid" {
		t.Errorf("StateFile = %q, LockFile = %q; want relative resolved in %s, absolute kept", c.StateFile, c.LockFile, data)
	}

	if c, err = loadWith(t, "-lock-file", "my.pid"); err != nil || filepath.Base(filepath.Dir(c.LockFile)) != DataDirName {
		t.Errorf("-lock-file my.pid: LockFile = %q, err %v; want it inside the data folder", c.LockFile, err)
	}
}

// Relative tls-cert / tls-key resolve in the data folder, so a certificate
// moves with it; absolute ones are kept; unset stays unset (TLS off).
func TestDataDirTLSFiles(t *testing.T) {
	wd := t.TempDir()
	c, err := load(nil, testDeps(wd))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.CertFile != "" || c.KeyFile != "" || c.TLSEnabled() {
		t.Errorf("unset: CertFile = %q, KeyFile = %q; want both empty, TLS off", c.CertFile, c.KeyFile)
	}

	wd = t.TempDir()
	writeDataConfig(t, wd, "tls-cert: server.crt\ntls-key: /etc/zf-gnmi/server.key\n")
	if c, err = load(nil, testDeps(wd)); err != nil {
		t.Fatalf("Load: %v", err)
	}
	data := filepath.Join(wd, DataDirName)
	if c.CertFile != filepath.Join(data, "server.crt") || c.KeyFile != "/etc/zf-gnmi/server.key" {
		t.Errorf("CertFile = %q, KeyFile = %q; want relative resolved in %s, absolute kept", c.CertFile, c.KeyFile, data)
	}
}

func TestRuntimeKnobDefaults(t *testing.T) {
	c, err := loadWith(t)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.Threads != 0 {
		t.Errorf("Threads = %d, want 0 (auto)", c.Threads)
	}
	if c.MemLimit != 256<<20 {
		t.Errorf("MemLimit = %d, want %d (256MiB)", c.MemLimit, 256<<20)
	}
}

func TestRuntimeKnobFlags(t *testing.T) {
	c, err := loadWith(t, "-threads", "3", "-mem-limit", "1GB")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.Threads != 3 || c.MemLimit != 1<<30 {
		t.Errorf("flags: Threads=%d MemLimit=%d, want 3 and %d", c.Threads, c.MemLimit, 1<<30)
	}
	c, err = loadWith(t, "-mem-limit", "off")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.MemLimit != math.MaxInt64 {
		t.Errorf("MemLimit = %d, want MaxInt64 for off", c.MemLimit)
	}
}

func TestParseByteSize(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int64
	}{
		{"256MB", 256 << 20},
		{"256MiB", 256 << 20},
		{"256mib", 256 << 20},
		{" 512 KiB ", 512 << 10},
		{"1GB", 1 << 30},
		{"2GiB", 2 << 30},
		{"1073741824", 1 << 30},
		{"4096B", 4096},
		{"0", math.MaxInt64},
		{"off", math.MaxInt64},
		{"OFF", math.MaxInt64},
	} {
		got, err := ParseByteSize(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("ParseByteSize(%q) = %d, %v; want %d", tc.in, got, err, tc.want)
		}
	}
	for _, bad := range []string{"", "abc", "-1", "10XB", "1.5GB", "MB", "9999999999GiB"} {
		if got, err := ParseByteSize(bad); err == nil {
			t.Errorf("ParseByteSize(%q) = %d, want error", bad, got)
		}
	}
}

func TestTLSEnabled(t *testing.T) {
	if (&Config{}).TLSEnabled() {
		t.Error("no cert/key -> TLS disabled")
	}
	if !(&Config{CertFile: "c", KeyFile: "k"}).TLSEnabled() {
		t.Error("cert+key -> TLS enabled")
	}
	if (&Config{CertFile: "c"}).TLSEnabled() {
		t.Error("cert only -> TLS disabled")
	}
}

// box fakes markerExists for a machine where exactly the given markers exist.
func box(markers ...string) func(string) bool {
	return func(p string) bool {
		for _, m := range markers {
			if p == m {
				return true
			}
		}
		return false
	}
}

func TestDetectPlatform(t *testing.T) {
	cases := []struct {
		name             string
		exists           func(string) bool
		platform, source string
	}{
		{"EOS marker", box(eosMarker), "eos", "detected"},
		{"SONiC marker", box(sonicMarker), "sonic", "detected"},
		{"Cumulus marker", box(cumulusMarker), "cumulus", "detected"},
		{"no marker falls back", box(), "cumulus", "default"},
	}
	for _, tc := range cases {
		if p, s := detectPlatform(tc.exists); p != tc.platform || s != tc.source {
			t.Errorf("%s: got %s/%s, want %s/%s", tc.name, p, s, tc.platform, tc.source)
		}
	}
}

// An unset or "auto" platform is detected (or defaulted); an explicit setting
// in the config file wins over detection and is normalised as before.
func TestLoadPlatform(t *testing.T) {
	cases := []struct {
		name         string
		exists       func(string) bool
		body         string
		want, source string
	}{
		{"unset on an EOS box", box(eosMarker), "", "eos", "detected"},
		{"unset on a Cumulus box", box(cumulusMarker), "", "cumulus", "detected"},
		{"unset on a SONiC box", box(sonicMarker), "", "sonic", "detected"},
		{"explicit sonic", box(), "platform: sonic\n", "sonic", "config"},
		{"unset, no marker", box(), "", "cumulus", "default"},
		{"explicit auto", box(eosMarker), "platform: auto\n", "eos", "detected"},
		{"setting beats detection", box(eosMarker), "platform: cumulus\n", "cumulus", "config"},
		{"setting alias", box(cumulusMarker), "platform: arista\n", "eos", "config"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orig := markerExists
			markerExists = tc.exists
			t.Cleanup(func() { markerExists = orig })

			c, err := loadWithFile(t, tc.body)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if c.Platform != tc.want || c.PlatformSource != tc.source {
				t.Errorf("got %s/%s, want %s/%s", c.Platform, c.PlatformSource, tc.want, tc.source)
			}
		})
	}

	if _, err := loadWithFile(t, "platform: junos\n"); err == nil {
		t.Error("an unknown platform must still be a config error")
	}
}

func TestManaged(t *testing.T) {
	c, err := loadWith(t)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Managed {
		t.Fatal("managed must default to true")
	}
	c, err = loadWithFile(t, "managed: false\n")
	if err != nil {
		t.Fatal(err)
	}
	if c.Managed {
		t.Fatal("managed: false in the config file was ignored")
	}
	if _, err := loadWithFile(t, "managed: sometimes\n"); err == nil {
		t.Fatal("a non-boolean managed must be a config error")
	}
	if !c.OnboardFarEnd {
		t.Fatal("onboard-far-end must default to true")
	}
	c, err = loadWithFile(t, "onboard-far-end: false\n")
	if err != nil {
		t.Fatal(err)
	}
	if c.OnboardFarEnd {
		t.Fatal("onboard-far-end: false in the config file was ignored")
	}
}

func TestFirmwareSettings(t *testing.T) {
	c, err := loadWith(t)
	if err != nil {
		t.Fatal(err)
	}
	if c.FirmwareConcurrency != 4 || !c.SonicFirmwarePortToggle || !c.SonicFirmwarePauseDOM || !c.CumulusFirmwareCommitBeforeReset ||
		c.FirmwarePassword != 0x00001011 || c.FirmwareCacheSize != 64<<20 || filepath.Base(c.FirmwareDir) != "firmware" {
		t.Fatalf("firmware defaults %+v", c)
	}
	for _, args := range [][]string{
		{"-firmware-concurrency", "0"},
	} {
		if _, err := loadWith(t, args...); err == nil {
			t.Errorf("Load(%v) expected an error", args)
		}
	}
}

func TestDialOutDefaults(t *testing.T) {
	c, err := loadWith(t)
	if err != nil {
		t.Fatal(err)
	}
	if c.DialOutEnabled() || c.DialOutTargetID != "" || c.DialOutKeepalive != 5*time.Minute {
		t.Fatalf("dial-out defaults: %+v", c)
	}
}

func TestDialOutModes(t *testing.T) {
	wd := t.TempDir()
	writeDataConfig(t, wd, "dial-out: [tunnel1:57401, \"10.0.0.9:57401\"]\n"+
		"dial-out-ca: ca.pem\ndial-out-cert: client.crt\ndial-out-key: /etc/zf-gnmi/client.key\n")
	c, err := load(nil, testDeps(wd))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	data := filepath.Join(wd, DataDirName)
	if !reflect.DeepEqual(c.DialOut, []string{"tunnel1:57401", "10.0.0.9:57401"}) {
		t.Errorf("DialOut = %v", c.DialOut)
	}
	if c.DialOutCA != filepath.Join(data, "ca.pem") || c.DialOutCert != filepath.Join(data, "client.crt") ||
		c.DialOutKey != "/etc/zf-gnmi/client.key" || !c.DialOutMutualTLS() {
		t.Errorf("mTLS files: ca %q cert %q key %q", c.DialOutCA, c.DialOutCert, c.DialOutKey)
	}
	if c.DialOutTargetID != "test-host" {
		t.Errorf("DialOutTargetID = %q, want the hostname", c.DialOutTargetID)
	}

	c, err = loadWith(t, "-dial-out", "t:1", "-dial-out-ca", "ca.pem", "-dial-out-target-id", "sw1")
	if err != nil || c.DialOutMutualTLS() || c.DialOutTargetID != "sw1" {
		t.Errorf("TLS only: %+v, %v", c, err)
	}
	c, err = loadWith(t, "-dial-out", "t:1", "-dial-out-insecure", "-listen", "")
	if err != nil || c.ListenAddr != "" || !c.DialOutInsecure {
		t.Errorf("plaintext, dial-in off: %+v, %v", c, err)
	}
}

func TestDialOutInvalid(t *testing.T) {
	for _, args := range [][]string{
		{"-dial-out", "t:1"},                          // no security mode
		{"-dial-out", "nohost", "-dial-out-insecure"}, // not host:port
		{"-dial-out", "t:1", "-dial-out-insecure", "-dial-out-ca", "ca.pem"},
		{"-dial-out", "t:1", "-dial-out-ca", "ca.pem", "-dial-out-cert", "c.crt"}, // cert without key
		{"-dial-out", "t:1", "-dial-out-cert", "c.crt", "-dial-out-key", "c.key"}, // mTLS without CA
		{"-listen", ""}, // no dial-in and no dial-out
	} {
		if _, err := loadWith(t, args...); err == nil {
			t.Errorf("Load(%v) expected an error", args)
		}
	}
	if _, err := loadWithFile(t, "dial-out: t:1\ndial-out-insecure: true\ndial-out-keepalive: 1s\n"); err == nil {
		t.Error("a keepalive below 10s must be rejected")
	}
	d := testDeps(t.TempDir())
	d.hostname = func() (string, error) { return "", nil }
	if _, err := load([]string{"-dial-out", "t:1", "-dial-out-insecure"}, d); err == nil {
		t.Error("no hostname and no dial-out-target-id must be rejected")
	}
}
