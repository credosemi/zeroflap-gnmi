package e2e

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/credosemi/zf-gnmi/internal/fwimage"
)

// Firmware update end to end through zfctl: image check, gNOI upload, the
// mode switch to debug and back, the job, and the resulting firmware readings.
// Run on sysfs only: mlxreg (slated for deletion) spawns mlxreg-sim per
// 32-byte write, which makes a download take about a minute there.

func ctlRun(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command(ctlBin, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("zfctl %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func writeImage(t *testing.T, build, size int) string {
	t.Helper()
	p := make([]byte, size)
	for i := range p {
		p[i] = byte(i * 7)
	}
	b := fwimage.Build(fwimage.ProductID{Major: 30, Minor: 31}, fwimage.Version{Major: 0, Minor: 5, Build: build}, p)
	path := filepath.Join(t.TempDir(), "module_fw_test.bin")
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

type fwRowJSON struct {
	Name           string `json:"name"`
	Target         string `json:"target"`
	ImageA         string `json:"image_a"`
	ImageB         string `json:"image_b"`
	Operational    string `json:"operational"`
	Administrative string `json:"administrative"`
	Uncommitted    bool   `json:"uncommitted"`
}

func localFw(t *testing.T, addr, iface string) fwRowJSON {
	t.Helper()
	var rows []fwRowJSON
	out := ctlRun(t, "firmware", iface, "--json", "--addr", addr, "--timeout", "5s")
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatalf("firmware --json: %v\n%s", err, out)
	}
	for _, r := range rows {
		if r.Name == iface && strings.EqualFold(r.Target, "local") {
			return r
		}
	}
	t.Fatalf("no local firmware row for %s in %s", iface, out)
	return fwRowJSON{}
}

func modeOf(t *testing.T, addr, iface string) string {
	t.Helper()
	var states []map[string]any
	out := ctlRun(t, "state", iface, "--json", "--addr", addr, "--timeout", "5s")
	if err := json.Unmarshal([]byte(out), &states); err != nil {
		t.Fatalf("state --json: %v\n%s", err, out)
	}
	for _, s := range states {
		if s["interface"] == iface {
			m, _ := s["mode"].(string)
			return m
		}
	}
	return ""
}

func TestFirmwareUpdateZfctl(t *testing.T) {
	if transport != "sysfs" {
		t.Skip("firmware e2e runs on sysfs only (see the file comment)")
	}
	addr := startServer(t, "0-1", "0:CFZ8D8S2M12AA1HW@fw0.5.15,1:CFZ8D8S2M12AA1HW@fw0.5.15")
	img := writeImage(t, 19, 4000)

	// Download, run and commit on swp1: zfctl uploads, switches swp1 to debug
	// for the job and back to staging after.
	out := ctlRun(t, "firmware", "update", "swp1", img, "--commit", "--yes", "--addr", addr, "--timeout", "60s")
	for _, want := range []string{"version 0.5.19", "uploaded", "operation-mode debug on swp1",
		"downloaded 0.5.19 (was running 0.5.15)", "committed", "operation-mode staging restored on swp1", "completed"} {
		if !strings.Contains(out, want) {
			t.Fatalf("update output lacks %q:\n%s", want, out)
		}
	}
	if fw := localFw(t, addr, "swp1"); fw.ImageB != "0.5.19" || fw.Operational != "b" || fw.Administrative != "b" || fw.Uncommitted {
		t.Fatalf("swp1 after update %+v", fw)
	}
	if m := modeOf(t, addr, "swp1"); m != "staging" {
		t.Fatalf("swp1 mode %q after update, want staging restored", m)
	}

	// Download only on swp2: the image is already cached; no mode change, the
	// running image is untouched.
	out = ctlRun(t, "firmware", "update", "swp2", img, "--addr", addr, "--timeout", "60s")
	if !strings.Contains(out, "image already on the switch") || strings.Contains(out, "operation-mode debug") {
		t.Fatalf("download-only output:\n%s", out)
	}
	if fw := localFw(t, addr, "swp2"); fw.ImageB != "0.5.19" || fw.Operational != "a" {
		t.Fatalf("swp2 after download-only %+v", fw)
	}

	// Then run it and see the uncommitted marker, then commit.
	ctlRun(t, "firmware", "run", "swp2", "--yes", "--addr", addr, "--timeout", "60s")
	if fw := localFw(t, addr, "swp2"); fw.Operational != "b" || !fw.Uncommitted {
		t.Fatalf("swp2 after run %+v", fw)
	}
	ctlRun(t, "firmware", "commit", "swp2", "--yes", "--addr", addr, "--timeout", "60s")
	if fw := localFw(t, addr, "swp2"); fw.Uncommitted || fw.Administrative != "b" {
		t.Fatalf("swp2 after commit %+v", fw)
	}

	// The cached image is listed with what is in it.
	out = ctlRun(t, "firmware", "images", "--addr", addr, "--timeout", "5s")
	if !strings.Contains(out, "product 30/31 version 0.5.19") {
		t.Fatalf("images:\n%s", out)
	}
}

func TestFirmwareUpdateRefusesBadImage(t *testing.T) {
	if transport != "sysfs" {
		t.Skip("firmware e2e runs on sysfs only")
	}
	addr := startServer(t, "0-0", "0:CFZ8D8S2M12AA1HW@fw0.5.15")
	img := writeImage(t, 19, 1000)
	b, _ := os.ReadFile(img)
	b[600] ^= 0xFF
	_ = os.WriteFile(img, b, 0o644)
	out, err := exec.Command(ctlBin, "firmware", "update", "swp1", img, "--addr", addr, "--timeout", "10s").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "CRC") {
		t.Fatalf("corrupt image accepted: %v\n%s", err, out)
	}
}
