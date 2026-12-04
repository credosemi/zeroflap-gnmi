package gnmiserver

import (
	"context"
	"slices"
	"strings"
	"testing"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/credosemi/zf-gnmi/internal/model"
)

// portsActioner is the fake Actioner plus a port_id map: swp<N> is port_id N-1
// for swp1..swp4.
type portsActioner struct{ *fakeClearer }

func (portsActioner) PortID(iface string) (int, bool) {
	for id := 0; id < 4; id++ {
		if iface == "swp"+string(rune('1'+id)) {
			return id, true
		}
	}
	return 0, false
}

func (p portsActioner) Interface(id int) (string, bool) {
	if id < 0 || id >= 4 {
		return "", false
	}
	return "swp" + string(rune('1'+id)), true
}

func portsServer() (*Server, *fakeClearer) {
	fc := &fakeClearer{}
	return New(selectorStore(), portsActioner{fc}), fc
}

func clearAt(iface ...string) *gpb.SetRequest {
	return &gpb.SetRequest{Update: []*gpb.Update{{Path: pathOf(
		el("interfaces"), el("interface", iface...), el("telemetry"), el("clear-counters"))}}}
}

func TestSetSelectsByPortID(t *testing.T) {
	for name, tc := range map[string]struct {
		keys []string
		want model.ClearScope
	}{
		"port_id only":         {[]string{"port_id", "1"}, model.ClearScope{Interface: "swp2"}},
		"port_id list":         {[]string{"port_id", "0,2"}, model.ClearScope{Interfaces: []string{"swp1", "swp3"}}},
		"both keys agree":      {[]string{"name", "swp2", "port_id", "1"}, model.ClearScope{Interface: "swp2"}},
		"lists agree in order": {[]string{"name", "swp3,swp1", "port_id", "0,2"}, model.ClearScope{Interfaces: []string{"swp1", "swp3"}}},
		"wildcard port_id":     {[]string{"name", "swp4", "port_id", "*"}, model.ClearScope{Interface: "swp4"}},
	} {
		s, fc := portsServer()
		if _, err := s.Set(context.Background(), clearAt(tc.keys...)); err != nil {
			t.Fatalf("%s: Set: %v", name, err)
		}
		if fc.got.Interface != tc.want.Interface || !slices.Equal(fc.got.Interfaces, tc.want.Interfaces) {
			t.Errorf("%s: scope %+v, want %+v", name, fc.got, tc.want)
		}
	}
}

func TestSetRejectsBadPortID(t *testing.T) {
	for name, tc := range map[string]struct {
		keys    []string
		wantMsg string
	}{
		"keys disagree":      {[]string{"name", "swp1", "port_id", "2"}, "swp1 is port_id 0; port_id 2 is swp3"},
		"unknown port_id":    {[]string{"port_id", "9"}, "no interface has port_id 9"},
		"not a number":       {[]string{"port_id", "x"}, "not a number"},
		"name outside range": {[]string{"name", "swp9", "port_id", "0"}, "swp9 has no port_id"},
	} {
		s, fc := portsServer()
		_, err := s.Set(context.Background(), clearAt(tc.keys...))
		if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), tc.wantMsg) {
			t.Errorf("%s: got %v, want InvalidArgument containing %q", name, err, tc.wantMsg)
		}
		if fc.called {
			t.Errorf("%s: clear ran despite the rejected key", name)
		}
	}
}

func TestPortIDWithoutPorts(t *testing.T) {
	s := New(selectorStore(), &fakeClearer{})
	if _, err := s.Set(context.Background(), clearAt("port_id", "0")); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("port_id on a server without Ports: got %v, want InvalidArgument", err)
	}
}

func TestGetSelectsAndReportsPortID(t *testing.T) {
	s, _ := portsServer()
	resp, err := s.Get(context.Background(), &gpb.GetRequest{Path: []*gpb.Path{pathOf(
		el("interfaces"), el("interface", "port_id", "1"), el("target"), el("module"), el("dport"), el("side"), el("telemetry"))}})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got := summarize(resp.GetNotification()); !slices.Equal(got, []string{"telemetry:swp2"}) {
		t.Fatalf("Get port_id=1: got %v, want [telemetry:swp2]", got)
	}
	// Every interface key in the whole tree carries its port_id.
	resp, err = s.Get(context.Background(), &gpb.GetRequest{})
	if err != nil {
		t.Fatalf("Get all: %v", err)
	}
	for _, n := range resp.GetNotification() {
		for _, e := range n.GetPrefix().GetElem() {
			if e.Name != "interface" {
				continue
			}
			id, _ := portsActioner{}.PortID(e.Key["name"])
			if e.Key["port_id"] != string(rune('0'+id)) {
				t.Errorf("%s: port_id %q, want %d", e.Key["name"], e.Key["port_id"], id)
			}
		}
	}
}

func TestLinkStateReportsPortID(t *testing.T) {
	s, fc := portsServer()
	fc.states = []model.LinkState{{Interface: "swp3", Dport: -1}, {Interface: "swp9", Dport: -1}}
	resp, err := s.Get(context.Background(), &gpb.GetRequest{Path: []*gpb.Path{pathOf(el("link-state"))}})
	if err != nil {
		t.Fatalf("Get link-state: %v", err)
	}
	got := map[string]string{}
	for _, n := range resp.GetNotification() {
		for _, e := range n.GetPrefix().GetElem() {
			if e.Name == "interface" {
				got[e.Key["name"]] = e.Key["port_id"]
			}
		}
	}
	if got["swp3"] != "2" || got["swp9"] != "" {
		t.Fatalf("link-state port_ids: got %v, want swp3=2 and none for swp9 (outside the range)", got)
	}
}

func TestResolvePortIDsLeavesRequestUntouched(t *testing.T) {
	s, _ := portsServer()
	p := pathOf(el("interfaces"), el("interface", "port_id", "0"))
	out, err := s.resolvePortIDs(p)
	if err != nil {
		t.Fatalf("resolvePortIDs: %v", err)
	}
	if out.Elem[1].Key["name"] != "swp1" || out.Elem[1].Key["port_id"] != "" {
		t.Errorf("resolved keys %v, want name=swp1 and no port_id", out.Elem[1].Key)
	}
	if p.Elem[1].Key["port_id"] != "0" || p.Elem[1].Key["name"] != "" {
		t.Errorf("request path modified: %v", p.Elem[1].Key)
	}
}
