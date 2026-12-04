package model

import "testing"

func TestScopeMatchesInterface(t *testing.T) {
	tests := []struct {
		name   string
		single string
		list   []string
		iface  string
		want   bool
	}{
		{"empty selection matches all", "", nil, "swp7", true},
		{"single match", "swp1", nil, "swp1", true},
		{"single mismatch", "swp1", nil, "swp2", false},
		{"list match", "", []string{"swp1", "swp2"}, "swp2", true},
		{"list mismatch", "", []string{"swp1", "swp2"}, "swp3", false},
		{"single and list, list hit", "swp1", []string{"swp2"}, "swp2", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cs := ClearScope{Interface: tt.single, Interfaces: tt.list}
			if got := cs.MatchesInterface(tt.iface); got != tt.want {
				t.Errorf("ClearScope.MatchesInterface(%q) = %v, want %v", tt.iface, got, tt.want)
			}
			es := EventScope{Interface: tt.single, Interfaces: tt.list}
			if got := es.MatchesInterface(tt.iface); got != tt.want {
				t.Errorf("EventScope.MatchesInterface(%q) = %v, want %v", tt.iface, got, tt.want)
			}
			os := OpScope{Interface: tt.single, Interfaces: tt.list}
			if got := os.MatchesInterface(tt.iface); got != tt.want {
				t.Errorf("OpScope.MatchesInterface(%q) = %v, want %v", tt.iface, got, tt.want)
			}
		})
	}
}
