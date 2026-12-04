package main

import (
	"slices"
	"strings"
	"testing"
)

func TestExpandPortIDs(t *testing.T) {
	for in, want := range map[string][]int{
		"3":         {3},
		"0-3":       {0, 1, 2, 3},
		"0,4,8":     {0, 4, 8},
		"6-7,2,6":   {6, 7, 2},
		" 1 , 2-3 ": {1, 2, 3},
	} {
		got, err := expandPortIDs(in)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("expandPortIDs(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "x", "3-1", "-1", "swp1", "0-99999"} {
		if _, err := expandPortIDs(bad); err == nil {
			t.Errorf("expandPortIDs(%q): want an error", bad)
		}
	}
}

func TestMatchPortIDs(t *testing.T) {
	byID := map[int]string{0: "swp1", 1: "swp2", 2: "swp3"}
	for _, tc := range []struct {
		names   string
		ids     []int
		want    string
		wantErr string
	}{
		{"", []int{1}, "swp2", ""},
		{"", []int{2, 0}, "swp3,swp1", ""},
		{"swp2", []int{1}, "swp2", ""},
		{"swp1,swp3", []int{2, 0}, "swp1,swp3", ""},
		{"swp1", []int{2}, "", "swp1 is port_id 0; port_id 2 is swp3"},
		{"swp9", []int{0}, "", "swp9 has no port_id"},
		{"", []int{7}, "", "no interface has port_id 7"},
	} {
		got, err := matchPortIDs(tc.names, tc.ids, byID)
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("matchPortIDs(%q, %v): err %v, want %q", tc.names, tc.ids, err, tc.wantErr)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("matchPortIDs(%q, %v) = %q, %v; want %q", tc.names, tc.ids, got, err, tc.want)
		}
	}
}

func TestIfaceArgsWithPortID(t *testing.T) {
	defer func(old string) { common.portIDs = old }(common.portIDs)

	common.portIDs = ""
	if err := ifaceArgs(2)(nil, []string{"staging"}); err == nil {
		t.Error("set-mode without an interface or --port-id: want an error")
	}
	common.portIDs = "3"
	if err := ifaceArgs(2)(nil, []string{"staging"}); err != nil {
		t.Errorf("set-mode -p 3 staging: %v", err)
	}
	if iface, rest := splitIfaceArg([]string{"staging"}, 2); iface != "all" || !slices.Equal(rest, []string{"staging"}) {
		t.Errorf("splitIfaceArg(-p, [staging]) = %q, %v; want all, [staging]", iface, rest)
	}
	if iface, rest := splitIfaceArg([]string{"swp4", "staging"}, 2); iface != "swp4" || !slices.Equal(rest, []string{"staging"}) {
		t.Errorf("splitIfaceArg([swp4 staging]) = %q, %v", iface, rest)
	}
}

func TestPortIDOnlyOnInterfaceCommands(t *testing.T) {
	defer func(old string) { common.portIDs = old }(common.portIDs)

	// newRootCmd binds --port-id to common.portIDs, which resets it to the
	// flag default (""), so set it only after building the command tree.
	root := newRootCmd()
	common.portIDs = "3"
	accepts := map[string]bool{
		"telemetry": true, "telemetry clear": true,
		"eventlogs": true, "eventlogs clear": true,
		"time sync": true,
		"state": true, "state set-mode": true,
		"inventory": true, "firmware": true,
		"time": false, "jobs": false, "jobs cancel": false, "schedules": false,
	}
	for path, want := range accepts {
		cmd, _, err := root.Find(strings.Fields(path))
		if err != nil || cmd == root {
			t.Fatalf("command %q not found: %v", path, err)
		}
		err = checkPortIDUse(cmd)
		if want && err != nil {
			t.Errorf("%s -p 3: %v, want accepted", path, err)
		}
		if !want && (err == nil || !strings.Contains(err.Error(), "--port-id is not used")) {
			t.Errorf("%s -p 3: err %v, want rejected", path, err)
		}
	}

	common.portIDs = ""
	jobs, _, _ := root.Find([]string{"jobs"})
	if err := checkPortIDUse(jobs); err != nil {
		t.Errorf("jobs without -p: %v", err)
	}
}
