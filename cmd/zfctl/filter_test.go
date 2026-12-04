package main

import "testing"

func TestFilterMatchesIfaceList(t *testing.T) {
	rows := []row{
		{Interface: "swp1"}, {Interface: "swp2"}, {Interface: "swp3"},
	}
	tests := []struct {
		iface string
		want  []string
	}{
		{"", []string{"swp1", "swp2", "swp3"}},
		{"swp2", []string{"swp2"}},
		{"swp1,swp3", []string{"swp1", "swp3"}},
		{"swp1, swp2 ", []string{"swp1", "swp2"}},
		{"swp9", nil},
	}
	for _, tt := range tests {
		got := filterRows(rows, filter{iface: tt.iface, dport: -1})
		if len(got) != len(tt.want) {
			t.Errorf("iface=%q: got %d rows, want %d", tt.iface, len(got), len(tt.want))
			continue
		}
		for i, name := range tt.want {
			if got[i].Interface != name {
				t.Errorf("iface=%q: row[%d] = %q, want %q", tt.iface, i, got[i].Interface, name)
			}
		}
	}
}

func TestFilterEventMatchesIfaceList(t *testing.T) {
	events := []eventRow{
		{Interface: "swp1"}, {Interface: "swp2"},
	}
	got := filterEvents(events, filter{iface: "swp2", dport: -1, eventID: -1})
	if len(got) != 1 || got[0].Interface != "swp2" {
		t.Fatalf("got %+v, want only swp2", got)
	}
}
