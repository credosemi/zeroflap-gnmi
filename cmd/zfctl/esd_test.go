package main

import (
	"testing"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
)

func esdNotif(updates map[string]*gpb.TypedValue) []*gpb.Notification {
	n := &gpb.Notification{}
	for name, v := range updates {
		n.Update = append(n.Update, &gpb.Update{Path: &gpb.Path{Elem: []*gpb.PathElem{{Name: name}}}, Val: v})
	}
	return []*gpb.Notification{n}
}

func TestESDDecodeFail(t *testing.T) {
	var r esdResult
	err := r.decode(esdNotif(map[string]*gpb.TypedValue{
		"telemetry-version": {Value: &gpb.TypedValue_StringVal{StringVal: "1.0"}},
		"status":            {Value: &gpb.TypedValue_IntVal{IntVal: 0}},
		"host":              {Value: &gpb.TypedValue_StringVal{StringVal: "0101040101010140"}},
		"media":             {Value: &gpb.TypedValue_StringVal{StringVal: "0101010101100101"}},
		"host-rx":           {Value: &gpb.TypedValue_StringVal{StringVal: "0001020304050607"}},
	}))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if r.TelemetryVersion != "1.0" || r.Pass == nil || *r.Pass || r.ok() {
		t.Fatalf("result = %+v, want a 1.0 fail", r)
	}
	if got := laneSummary(r.Host, hostLaneOK); got != "2:vss-err 7:pll-timeout" {
		t.Errorf("host summary = %q", got)
	}
	if got := laneSummary(r.Media, mediaLaneOK); got != "5:input-signal-err" {
		t.Errorf("media summary = %q", got)
	}
	if r.Host[3].DSP == nil || *r.Host[3].DSP != 3 || r.Media[0].DSP != nil {
		t.Errorf("DSP slice/lane: host[3] = %v, media[0] = %v", r.Host[3].DSP, r.Media[0].DSP)
	}
	if r.verdict() != "FAIL" {
		t.Errorf("verdict = %q, want FAIL", r.verdict())
	}
}

// What a module on a working link reports: a fail status and input-signal-err
// on every host lane (the check restarts the link), every media lane success.
// That is a pass.
func TestESDHostInputSignalPasses(t *testing.T) {
	var r esdResult
	err := r.decode(esdNotif(map[string]*gpb.TypedValue{
		"telemetry-version": {Value: &gpb.TypedValue_IntVal{IntVal: 1}},
		"status":            {Value: &gpb.TypedValue_IntVal{IntVal: 0}},
		"host":              {Value: &gpb.TypedValue_StringVal{StringVal: "1010101010101001"}},
		"media":             {Value: &gpb.TypedValue_StringVal{StringVal: "0101010101010101"}},
	}))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !r.ok() || r.verdict() != "pass" || *r.Status != 0 {
		t.Fatalf("result = %+v (verdict %s), want a pass with module status 0", r, r.verdict())
	}
	// An older server sends the raw register value; zfctl names it.
	if r.TelemetryVersion != "0.9" {
		t.Errorf("telemetry version = %q, want 0.9 from int_val 1", r.TelemetryVersion)
	}
	if h, m := laneSummary(r.Host, hostLaneOK), laneSummary(r.Media, mediaLaneOK); h != "ok" || m != "ok" {
		t.Errorf("summaries = %q / %q, want ok / ok", h, m)
	}
}

// input-signal-err is expected only on the host side: on a media lane it fails.
func TestESDMediaInputSignalFails(t *testing.T) {
	var r esdResult
	err := r.decode(esdNotif(map[string]*gpb.TypedValue{
		"status": {Value: &gpb.TypedValue_IntVal{IntVal: 0}},
		"host":   {Value: &gpb.TypedValue_StringVal{StringVal: "1010101010101010"}},
		"media":  {Value: &gpb.TypedValue_StringVal{StringVal: "0101100101010101"}},
	}))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if r.ok() || laneSummary(r.Media, mediaLaneOK) != "2:input-signal-err" {
		t.Errorf("ok = %v, media %q; want a fail on media lane 2", r.ok(), laneSummary(r.Media, mediaLaneOK))
	}
}

// The status byte doesn't decide the verdict: a pass status with a host lane
// that reports something other than success or input-signal-err fails.
func TestESDPassStatusWithBadLane(t *testing.T) {
	var r esdResult
	err := r.decode(esdNotif(map[string]*gpb.TypedValue{
		"status": {Value: &gpb.TypedValue_IntVal{IntVal: 1}},
		"host":   {Value: &gpb.TypedValue_StringVal{StringVal: "0001010101010101"}},
		"media":  {Value: &gpb.TypedValue_StringVal{StringVal: "0101010101010101"}},
	}))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if h, m := laneSummary(r.Host, hostLaneOK), laneSummary(r.Media, mediaLaneOK); r.ok() || h != "0:uninit" || m != "ok" {
		t.Errorf("ok = %v, host %q, media %q", r.ok(), h, m)
	}
}

func TestESDDecodeEmpty(t *testing.T) {
	var r esdResult
	if err := r.decode(nil); err == nil {
		t.Fatal("decode of no notifications succeeded")
	}
}

func TestESDCodeNameUnknown(t *testing.T) {
	if got := esdCodeName(0x03); got != "0x03" {
		t.Errorf("esdCodeName(0x03) = %q, want 0x03", got)
	}
}

func TestESDAppliesOnlyInDebug(t *testing.T) {
	yes, no := true, false
	ready := linkState{Mode: "debug", Present: &yes, Credo: &yes, Module: "ready"}
	if !esdApplies(ready) {
		t.Error("a ready Credo module in debug is skipped")
	}
	for name, l := range map[string]linkState{
		"staging":   {Mode: "staging", Present: &yes, Credo: &yes, Module: "ready"},
		"down":      {Mode: "down", Present: &yes, Credo: &yes, Module: "ready"},
		"absent":    {Mode: "debug", Present: &no, Credo: &yes, Module: "ready"},
		"non-credo": {Mode: "debug", Present: &yes, Credo: &no, Module: "ready"},
		"low-power": {Mode: "debug", Present: &yes, Credo: &yes, Module: "low-power"},
	} {
		if esdApplies(l) {
			t.Errorf("%s: included in all", name)
		}
	}
}
