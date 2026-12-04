package config

import (
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

// writeDataConfig writes config.yaml into workDir's zf-gnmi-data folder,
// creating it, and returns its path.
func writeDataConfig(t *testing.T, workDir, body string) string {
	t.Helper()
	dir := filepath.Join(workDir, DataDirName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return writeConfig(t, dir, ConfigFileName, body)
}

// writeConfig writes a config file with owner-only write permission, the mode
// the ownership check accepts.
func writeConfig(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestConfigFileNoneFound(t *testing.T) {
	c, err := load(nil, testDeps(t.TempDir()))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if c.ConfigFile != "" || c.PollInterval != 15*time.Second {
		t.Errorf("ConfigFile = %q, PollInterval = %v; want none and the 15s default", c.ConfigFile, c.PollInterval)
	}
}

// TestConfigFilePrecedence: default < file < command-line test flag.
func TestConfigFilePrecedence(t *testing.T) {
	exe := t.TempDir()
	writeDataConfig(t, exe, "attempts: 7\npoll-interval: 45s\n")
	c, err := load([]string{"-poll-interval", "20s"}, testDeps(exe))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if c.Attempts != 7 {
		t.Errorf("Attempts = %d, want 7 (file over default)", c.Attempts)
	}
	if c.PollInterval != 20*time.Second {
		t.Errorf("PollInterval = %v, want 20s (flag over file)", c.PollInterval)
	}
}

// TestConfigFileValues: values keep their raw text and go through the flags'
// own parsing, so YAML coercion never applies; lists join into the CSV form.
func TestConfigFileValues(t *testing.T) {
	exe := t.TempDir()
	writeDataConfig(t, exe, strings.Join([]string{
		"sides: [Media]",
		"target:",
		"  - Local",
		"  - Remote",
		"mem-limit: off",
		"listen: 127.0.0.1:9440",
		"",
	}, "\n"))
	c, err := load(nil, testDeps(exe))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !reflect.DeepEqual(c.Sides, []string{"Media"}) || !reflect.DeepEqual(c.Targets, []string{"Local", "Remote"}) {
		t.Errorf("Sides = %v, Targets = %v; want [Media], [Local Remote]", c.Sides, c.Targets)
	}
	if c.MemLimit != math.MaxInt64 || c.ListenAddr != "127.0.0.1:9440" {
		t.Errorf("MemLimit = %d, ListenAddr = %q", c.MemLimit, c.ListenAddr)
	}
}

func TestConfigFilePlatform(t *testing.T) {
	exe := t.TempDir()
	writeDataConfig(t, exe, "platform: arista\n")
	c, err := load(nil, testDeps(exe))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if c.Platform != "eos" || c.PlatformSource != "config" {
		t.Errorf("Platform = %q, PlatformSource = %q; want eos from config", c.Platform, c.PlatformSource)
	}
}

func TestConfigFileEmpty(t *testing.T) {
	exe := t.TempDir()
	p := writeDataConfig(t, exe, "# nothing set yet\n")
	c, err := load(nil, testDeps(exe))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if c.ConfigFile != p || c.PollInterval != 15*time.Second {
		t.Errorf("ConfigFile = %q, PollInterval = %v; want %s and the default", c.ConfigFile, c.PollInterval, p)
	}
}

// TestConfigFileRejected: a bad file stops startup with an error naming the file
// and what is wrong with it.
func TestConfigFileRejected(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"unknown key", "poll-intervl: 45s\n", `unknown setting "poll-intervl"`},
		{"bad duration", "poll-interval: banana\n", "poll-interval"},
		{"bad mem-limit", "mem-limit: lots\n", "mem-limit"},
		{"bad side", "sides: Sideways\n", "invalid side"},
		{"malformed yaml", "poll-interval: [45s\n", "config file"},
		{"not a mapping", "- poll-interval\n", "want a mapping"},
		{"nested value", "poll-interval:\n  value: 45s\n", "nested mapping"},
		{"duplicate key", "attempts: 2\nattempts: 4\n", "more than once"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exe := t.TempDir()
			p := writeDataConfig(t, exe, tc.body)
			_, err := load(nil, testDeps(exe))
			if err == nil {
				t.Fatal("load succeeded, want an error")
			}
			if !strings.Contains(err.Error(), p) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q, want it to name %s and contain %q", err, p, tc.want)
			}
		})
	}
}

func TestConfigFileWritableByOthersRefused(t *testing.T) {
	exe := t.TempDir()
	p := writeDataConfig(t, exe, "attempts: 2\n")
	if err := os.Chmod(p, 0o666); err != nil {
		t.Fatal(err)
	}
	_, err := load(nil, testDeps(exe))
	if err == nil || !strings.Contains(err.Error(), "writable by group or others") {
		t.Errorf("load error = %v, want a refusal for a world-writable file", err)
	}
}

// TestConfigFileUnreadable: a file that exists but cannot be read is an error,
// not a reason to start on the defaults.
func TestConfigFileUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	exe := t.TempDir()
	p := writeDataConfig(t, exe, "attempts: 2\n")
	if err := os.Chmod(p, 0o200); err != nil {
		t.Fatal(err)
	}
	if _, err := load(nil, testDeps(exe)); err == nil || !strings.Contains(err.Error(), p) {
		t.Errorf("load error = %v, want an error naming %s", err, p)
	}
}

// fakeInfo is a FileInfo with a chosen mode and owner.
type fakeInfo struct {
	mode fs.FileMode
	uid  uint32
}

func (f fakeInfo) Name() string       { return "config.yaml" }
func (f fakeInfo) Size() int64        { return 0 }
func (f fakeInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeInfo) ModTime() time.Time { return time.Time{} }
func (f fakeInfo) IsDir() bool        { return false }
func (f fakeInfo) Sys() any           { return &syscall.Stat_t{Uid: f.uid} }

func TestCheckOwnership(t *testing.T) {
	const euid = 1000
	for _, tc := range []struct {
		name string
		info fakeInfo
		ok   bool
	}{
		{"root, 0644", fakeInfo{0o644, 0}, true},
		{"self, 0600", fakeInfo{0o600, euid}, true},
		{"other user", fakeInfo{0o644, 1001}, false},
		{"group-writable", fakeInfo{0o664, 0}, false},
		{"world-writable", fakeInfo{0o646, euid}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkOwnership(tc.info, euid)
			if (err == nil) != tc.ok {
				t.Errorf("checkOwnership = %v, want ok=%v", err, tc.ok)
			}
		})
	}
}

// TestDeployExampleConfigLoads keeps deploy/zf-gnmi-data/config.yaml in step
// with the settings: the file as shipped must load as the defaults, and so must
// every example setting in it once uncommented, so a renamed or removed flag
// cannot leave a broken example behind.
func TestDeployExampleConfigLoads(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("..", "..", "deploy", DataDirName, ConfigFileName))
	if err != nil {
		t.Fatal(err)
	}
	exe := t.TempDir()
	p := writeDataConfig(t, exe, string(body))
	c, err := load(nil, testDeps(exe))
	if err != nil {
		t.Fatalf("load deploy/zf-gnmi-data/config.yaml: %v", err)
	}
	if c.ConfigFile != p || c.PollInterval != 15*time.Second || c.Access != "auto" {
		t.Errorf("as shipped: ConfigFile = %q, PollInterval = %v, Access = %q; want the defaults", c.ConfigFile, c.PollInterval, c.Access)
	}

	example := regexp.MustCompile(`(?m)^# ([a-z-]+: )`)
	uncommented := example.ReplaceAllString(string(body), "$1")
	if n := len(example.FindAllString(string(body), -1)); n == 0 {
		t.Fatal("no commented example settings found")
	}
	writeDataConfig(t, exe, uncommented)
	if _, err := load(nil, testDeps(exe)); err != nil {
		t.Fatalf("load with the examples uncommented: %v\n%s", err, uncommented)
	}
}
