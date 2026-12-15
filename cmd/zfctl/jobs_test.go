package main

import (
	"testing"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
)

func jobLeaf(name string) *gpb.Path {
	return &gpb.Path{Elem: []*gpb.PathElem{{Name: name}}}
}

func jobIfaceLeafPath(iface, name string) *gpb.Path {
	return &gpb.Path{Elem: []*gpb.PathElem{
		{Name: "interfaces"}, {Name: "interface", Key: map[string]string{"name": iface}}, {Name: name},
	}}
}

func intV(v int64) *gpb.TypedValue {
	return &gpb.TypedValue{Value: &gpb.TypedValue_IntVal{IntVal: v}}
}

func strV(v string) *gpb.TypedValue {
	return &gpb.TypedValue{Value: &gpb.TypedValue_StringVal{StringVal: v}}
}

// TestParseJobsPerInterface decodes a single-job notification carrying
// per-interface leaves, the shape the server sends for jobs --id.
func TestParseJobsPerInterface(t *testing.T) {
	n := &gpb.Notification{
		Prefix: &gpb.Path{Origin: "credo", Elem: []*gpb.PathElem{
			{Name: "jobs"}, {Name: "job", Key: map[string]string{"id": "7"}},
		}},
		Update: []*gpb.Update{
			{Path: jobLeaf("state"), Val: strV("completed")},
			{Path: jobLeaf("succeeded"), Val: intV(8)},
			{Path: jobLeaf("blocked"), Val: intV(8)},
			{Path: jobIfaceLeafPath("swp10", "planned"), Val: intV(8)},
			{Path: jobIfaceLeafPath("swp10", "succeeded"), Val: intV(8)},
			{Path: jobIfaceLeafPath("swp2", "planned"), Val: intV(8)},
			{Path: jobIfaceLeafPath("swp2", "blocked"), Val: intV(8)},
			{Path: jobIfaceLeafPath("swp2", "last-reason"), Val: strV("interface mode down blocks user jobs")},
		},
	}
	jobs := parseJobs([]*gpb.Notification{n})
	if len(jobs) != 1 {
		t.Fatalf("jobs = %d, want 1", len(jobs))
	}
	j := jobs[0]
	// Job-level leaves are unaffected by the interface leaves.
	if j.ID != 7 || j.State != "completed" || j.Succeeded != 8 || j.Blocked != 8 {
		t.Errorf("job = %+v", j)
	}
	if len(j.Interfaces) != 2 {
		t.Fatalf("interfaces = %+v, want 2", j.Interfaces)
	}
	// Natural order: swp2 before swp10.
	if j.Interfaces[0].Interface != "swp2" || j.Interfaces[1].Interface != "swp10" {
		t.Errorf("order = %s, %s; want swp2, swp10", j.Interfaces[0].Interface, j.Interfaces[1].Interface)
	}
	want := jobIfaceRow{Interface: "swp2", Planned: 8, Blocked: 8, LastReason: "interface mode down blocks user jobs"}
	if j.Interfaces[0] != want {
		t.Errorf("swp2 = %+v, want %+v", j.Interfaces[0], want)
	}
	if got := jobProblemSummary(j.Interfaces); got != "swp2 (blocked 8)" {
		t.Errorf("problem summary = %q, want %q", got, "swp2 (blocked 8)")
	}
}

func TestParseJobsListHasNoInterfaces(t *testing.T) {
	n := &gpb.Notification{
		Prefix: &gpb.Path{Elem: []*gpb.PathElem{{Name: "jobs"}, {Name: "job", Key: map[string]string{"id": "1"}}}},
		Update: []*gpb.Update{{Path: jobLeaf("state"), Val: strV("running")}},
	}
	if j := parseJobs([]*gpb.Notification{n})[0]; j.Interfaces != nil || jobProblemSummary(j.Interfaces) != "" {
		t.Errorf("job without interface leaves decoded interfaces %+v", j.Interfaces)
	}
}

func TestWrapScope(t *testing.T) {
	cases := []struct {
		scope string
		width int
		want  []string
	}{
		{"all", 10, []string{"all"}},
		{"swp1,swp2", 40, []string{"swp1,swp2"}},
		{"swp1,swp2,swp3,swp4", 8, []string{"swp1,", "swp2,", "swp3,", "swp4"}},
		{"swp1,swp2,swp3,swp4", 10, []string{"swp1,swp2,", "swp3,swp4"}},
		{"averyveryverylongname,swp1", 5, []string{"averyveryverylongname,", "swp1"}},
	}
	for _, tc := range cases {
		got := wrapScope(tc.scope, tc.width)
		if len(got) != len(tc.want) {
			t.Errorf("wrapScope(%q, %d) = %q, want %q", tc.scope, tc.width, got, tc.want)
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("wrapScope(%q, %d)[%d] = %q, want %q", tc.scope, tc.width, i, got[i], tc.want[i])
			}
		}
	}
}

func TestParseJobsOrigin(t *testing.T) {
	n := &gpb.Notification{
		Prefix: &gpb.Path{Elem: []*gpb.PathElem{{Name: "jobs"}, {Name: "job", Key: map[string]string{"id": "2"}}}},
		Update: []*gpb.Update{
			{Path: jobLeaf("kind"), Val: strV("onboard")},
			{Path: jobLeaf("origin"), Val: strV("automatic")},
		},
	}
	j := parseJobs([]*gpb.Notification{n})[0]
	if j.Origin != "automatic" || jobOrigin(j) != "automatic" {
		t.Errorf("origin = %q (cell %q), want automatic", j.Origin, jobOrigin(j))
	}
	// A server that predates the leaf sends none: the cell shows "-".
	if got := jobOrigin(jobRow{}); got != "-" {
		t.Errorf("origin cell without the leaf = %q, want -", got)
	}
}

func TestParseLinkStatesOnboarding(t *testing.T) {
	n := &gpb.Notification{
		Prefix: &gpb.Path{Elem: []*gpb.PathElem{
			{Name: "link-state"}, {Name: "interface", Key: map[string]string{"name": "swp1"}},
		}},
		Update: []*gpb.Update{
			{Path: jobLeaf("onboarding-state"), Val: strV("skipped")},
			{Path: jobLeaf("onboarding-at"), Val: strV("2026-12-11T08:00:00Z")},
			{Path: jobLeaf("onboarding-serial"), Val: strV("SN1")},
			{Path: jobLeaf("onboarding-reason"), Val: strV("canceled")},
			{Path: jobLeaf("onboarding-job"), Val: strV("4")},
		},
	}
	ls := parseLinkStates([]*gpb.Notification{n})
	if len(ls) != 1 || ls[0].Onboarding == nil {
		t.Fatalf("link states = %+v, want one with onboarding", ls)
	}
	want := onboarding{State: "skipped", At: "2026-12-11T08:00:00Z", Serial: "SN1", Reason: "canceled", Job: 4}
	if *ls[0].Onboarding != want {
		t.Errorf("onboarding = %+v, want %+v", *ls[0].Onboarding, want)
	}
	if got := onboardColumn(ls[0]); got != "skipped (canceled)" {
		t.Errorf("ONBOARD cell = %q, want %q", got, "skipped (canceled)")
	}
	// An unmanaged server sends no onboarding leaves.
	if got := onboardColumn(linkState{}); got != "-" {
		t.Errorf("ONBOARD cell without onboarding = %q, want -", got)
	}
	if got := onboardColumn(linkState{Onboarding: &onboarding{State: "done", Reason: "x"}}); got != "done" {
		t.Errorf("ONBOARD cell for done = %q, want done", got)
	}
}
