package collector

import (
	"reflect"
	"testing"

	"github.com/credosemi/zf-gnmi/internal/model"
	"github.com/credosemi/zf-gnmi/internal/store"
)

func intp(n int) *int { return &n }

// TestModuleLinksMatching checks the module-level link planner: one link per
// module at each target, addressed at its representative dport, for a straight
// cable, a 1:2 breakout and an unknown fan-out, narrowed by target and module.
func TestModuleLinksMatching(t *testing.T) {
	straight := cableInfo{dportCount: 2, remoteCount: 1, dportsPerModule: 2}
	breakout := cableInfo{dportCount: 4, remoteCount: 2, dportsPerModule: 2}
	unknown := cableInfo{dportCount: 2}
	cases := []struct {
		name  string
		info  cableInfo
		scope model.EventScope
		want  []moduleLink
	}{
		{"straight", straight, model.EventScope{}, []moduleLink{
			{target: "Local", module: 0, dport: 0},
			{target: "Remote", module: 0, dport: 0, remote: true},
		}},
		{"breakout", breakout, model.EventScope{}, []moduleLink{
			{target: "Local", module: 0, dport: 0},
			{target: "Remote", module: 0, dport: 0, remote: true},
			{target: "Remote", module: 1, dport: 2, remote: true},
		}},
		{"breakout far module 1", breakout, model.EventScope{Target: "remote", Module: intp(1)}, []moduleLink{
			{target: "Remote", module: 1, dport: 2, remote: true},
		}},
		{"module 1 does not exist locally", breakout, model.EventScope{Target: "local", Module: intp(1)}, nil},
		{"unknown fan-out: every remote dport its own module", unknown, model.EventScope{Target: "remote"}, []moduleLink{
			{target: "Remote", module: 0, dport: 0, remote: true},
			{target: "Remote", module: 1, dport: 1, remote: true},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := New(stateStoreCfg(""), store.New())
			got := c.moduleLinksMatching(tc.info, tc.scope)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("moduleLinksMatching = %+v, want %+v", got, tc.want)
			}
			if reflect.DeepEqual(tc.scope, model.EventScope{}) && c.moduleLinksFor(tc.info) != len(tc.want) {
				t.Errorf("moduleLinksFor = %d, want %d", c.moduleLinksFor(tc.info), len(tc.want))
			}
		})
	}
}

// TestModuleLinksDportOverride: a configured dport list that leaves out a far
// end's representative dport leaves that far end out.
func TestModuleLinksDportOverride(t *testing.T) {
	cfg := stateStoreCfg("")
	cfg.Dports = []int{0, 1}
	c := New(cfg, store.New())
	breakout := cableInfo{dportCount: 4, remoteCount: 2, dportsPerModule: 2}
	got := c.moduleLinksMatching(breakout, model.EventScope{Target: "remote"})
	want := []moduleLink{{target: "Remote", module: 0, dport: 0, remote: true}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("moduleLinksMatching = %+v, want %+v", got, want)
	}
}

// TestModuleOf maps cable-wide dports to the module at each target's end.
func TestModuleOf(t *testing.T) {
	breakout := cableInfo{dportCount: 4, remoteCount: 2, dportsPerModule: 2}
	for dport, want := range []int{0, 0, 1, 1} {
		if got := moduleOf(breakout, "Remote", dport); got != want {
			t.Errorf("remote dport %d: module %d, want %d", dport, got, want)
		}
		if got := moduleOf(breakout, "Local", dport); got != 0 {
			t.Errorf("local dport %d: module %d, want 0", dport, got)
		}
	}
}

// TestDportLinksMatching: the rating-score mask addresses every dport, narrowed
// by module and dport, without collapsing to representatives.
func TestDportLinksMatching(t *testing.T) {
	c := New(stateStoreCfg(""), store.New())
	breakout := cableInfo{dportCount: 4, remoteCount: 2, dportsPerModule: 2}
	got := c.dportLinksMatching(breakout, model.ClearScope{Target: "remote", Module: intp(1)})
	want := []moduleLink{
		{target: "Remote", module: 1, dport: 2, remote: true},
		{target: "Remote", module: 1, dport: 3, remote: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("dportLinksMatching = %+v, want %+v", got, want)
	}
}

// TestModuleRepDport: the dport each module is reached through, shared by
// remote CMIS and the link-state position of module tasks.
func TestModuleRepDport(t *testing.T) {
	breakout := cableInfo{dportCount: 4, remoteCount: 2, dportsPerModule: 2}
	unknown := cableInfo{dportCount: 2}
	cases := []struct {
		name   string
		info   cableInfo
		target string
		module int
		dport  int
		ok     bool
	}{
		{"local", breakout, "Local", 0, 0, true},
		{"breakout far module 0", breakout, "Remote", 0, 0, true},
		{"breakout far module 1", breakout, "Remote", 1, 2, true},
		{"no far module 2", breakout, "Remote", 2, 0, false},
		{"unknown fan-out: module is the dport", unknown, "Remote", 1, 1, true},
	}
	for _, tc := range cases {
		dport, ok := moduleRepDport(tc.info, tc.target, tc.module)
		if dport != tc.dport || ok != tc.ok {
			t.Errorf("%s: moduleRepDport = (%d, %v), want (%d, %v)", tc.name, dport, ok, tc.dport, tc.ok)
		}
	}
}
