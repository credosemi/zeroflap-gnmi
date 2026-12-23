package e2e

import (
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
	"testing"
)

// TestESDCheck: the check is disruptive, so an interface in staging refuses it;
// in debug, zfctl esd runs it through the gNMI Get on both dialects, decodes a
// pass and a failure lane by lane, and exits non-zero when any interface fails.
func TestESDCheck(t *testing.T) {
	addr := startServer(t, "0-1", "0:CFZ8D8S2M12BA1HW@v2,1:CFZ4D4S1M12EA1OR@esdfail")
	waitForSamples(t, addr, wantSamples)

	out, err := exec.Command(ctlBin, "esd", "swp1", "--addr", addr).CombinedOutput()
	if err == nil || !strings.Contains(string(out), "set mode debug first") {
		t.Fatalf("zfctl esd swp1 in staging: err = %v, want refused (blocks disruptive)\n%s", err, out)
	}
	if out, err := exec.Command(ctlBin, "esd", "all", "--addr", addr).CombinedOutput(); err == nil ||
		!strings.Contains(string(out), "no interface in debug mode") {
		t.Fatalf("zfctl esd all with nothing in debug: err = %v\n%s", err, out)
	}
	if out, err := exec.Command(ctlBin, "state", "set-mode", "swp1,swp2", "debug", "--addr", addr).CombinedOutput(); err != nil {
		t.Fatalf("set-mode debug: %v\n%s", err, out)
	}

	type lane struct {
		Lane   int    `json:"lane"`
		Code   int    `json:"code"`
		Result string `json:"result"`
		DSP    *int   `json:"dsp"`
	}
	type row struct {
		Interface        string `json:"interface"`
		TelemetryVersion string `json:"telemetry_version"`
		Pass             *bool  `json:"pass"`
		Host             []lane `json:"host"`
		Media            []lane `json:"media"`
		Error            string `json:"error"`
	}

	out, err = exec.Command(ctlBin, "esd", "all", "--addr", addr, "--json").Output()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("zfctl esd all: err = %v, want a non-zero exit (swp2 fails)", err)
	}
	var rows []row
	if err := json.Unmarshal(out, &rows); err != nil {
		t.Fatalf("decode zfctl esd output: %v\n%s", err, out)
	}
	byIface := map[string]row{}
	for _, r := range rows {
		byIface[r.Interface] = r
	}
	if len(byIface) != 2 {
		t.Fatalf("checked %d interfaces, want 2: %s", len(byIface), out)
	}

	pass := byIface["swp1"]
	if pass.Error != "" || pass.TelemetryVersion != "1.0" || pass.Pass == nil || !*pass.Pass {
		t.Errorf("swp1 = %+v, want a 1.0 pass", pass)
	}
	if len(pass.Host) != 8 || len(pass.Media) != 8 {
		t.Fatalf("swp1 lanes = %d host / %d media, want 8 / 8", len(pass.Host), len(pass.Media))
	}
	for _, l := range pass.Host {
		if l.Result != "input-signal-err" || l.DSP == nil {
			t.Errorf("swp1 host lane %+v, want input-signal-err (expected) with a DSP slice/lane", l)
		}
	}
	for _, l := range pass.Media {
		if l.Result != "success" || l.DSP == nil {
			t.Errorf("swp1 media lane %+v, want success with a DSP slice/lane", l)
		}
	}

	fail := byIface["swp2"]
	if fail.Error != "" || fail.TelemetryVersion != "0.9" || fail.Pass == nil || *fail.Pass {
		t.Errorf("swp2 = %+v, want a 0.9 fail", fail)
	}
	if len(fail.Host) != 8 || len(fail.Media) != 8 {
		t.Fatalf("swp2 lanes = %d host / %d media, want 8 / 8", len(fail.Host), len(fail.Media))
	}
	if fail.Host[2].Result != "vss-err" || fail.Media[5].Result != "input-signal-err" {
		t.Errorf("swp2 host lane 2 = %q, media lane 5 = %q; want vss-err, input-signal-err",
			fail.Host[2].Result, fail.Media[5].Result)
	}
	if fail.Host[0].DSP != nil {
		t.Errorf("swp2 (0.9) reports a DSP slice/lane: %d", *fail.Host[0].DSP)
	}

	if out, err := exec.Command(ctlBin, "esd", "swp1", "--addr", addr).CombinedOutput(); err != nil {
		t.Errorf("zfctl esd swp1 (a pass): %v\n%s", err, out)
	}
}
