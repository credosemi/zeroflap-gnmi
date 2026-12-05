package main

import "testing"

func TestASDSettled(t *testing.T) {
	yes := true
	ready := func(desired, actual, lastAt string, ok bool) linkState {
		l := linkState{Mode: "staging", Present: &yes, Credo: &yes, Module: "ready",
			ASDDesired: desired, ASDActual: actual}
		if lastAt != "" {
			l.AutoShutdown = &routineResult{LastAt: lastAt, OK: ok}
		}
		return l
	}
	const before = "2026-11-30T10:00:00Z"
	const after = "2026-11-30T10:00:05Z"

	cases := []struct {
		name string
		l    linkState
		want bool
	}{
		{"applied", ready("enabled", "enabled", before, true), true},
		{"no check since the set", ready("enabled", "disabled", before, true), false},
		{"never checked", ready("enabled", "", "", false), false},
		{"a check since failed", ready("enabled", "disabled", after, false), true},
		{"unsupported, checked since", ready("disabled", "unsupported", after, true), true},
		{"provisioning", linkState{Mode: "provisioning", ASDDesired: "enabled"}, true},
	}
	for _, c := range cases {
		if got := asdSettled(c.l, before); got != c.want {
			t.Errorf("%s: asdSettled = %v, want %v", c.name, got, c.want)
		}
	}
}
