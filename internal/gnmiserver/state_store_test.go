package gnmiserver

import (
	"context"
	"testing"

	gpb "github.com/openconfig/gnmi/proto/gnmi"

	"github.com/credosemi/zf-gnmi/internal/model"
	"github.com/credosemi/zf-gnmi/internal/store"
)

func TestGetStateStore(t *testing.T) {
	fc := &fakeClearer{stateDump: model.StateDump{
		Path: "/opt/zf-gnmi/zf-gnmi-data/state.db",
		Cursors: []model.CursorEntry{
			{Interface: "swp53", Target: "Local", Module: 0, UID: 271, Serial: "CLA2630000390"},
			{Interface: "swp53", Target: "Remote", Module: 1, UID: 1996, Serial: "CLA2630000390", RemoteSerial: "CLA2630000411"},
		},
		Modes: []model.ModeEntry{{Interface: "swp53", Mode: model.ModeStaging}},
	}}
	s := New(store.New(), fc)
	resp, err := s.Get(context.Background(), &gpb.GetRequest{
		Path: []*gpb.Path{{Origin: "credo", Elem: []*gpb.PathElem{{Name: "state-store"}}}},
	})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	// path + 2 cursors + 1 mode
	if got := len(resp.GetNotification()); got != 4 {
		t.Fatalf("notifications = %d, want 4", got)
	}
	leaves := map[string]*gpb.TypedValue{}
	for _, n := range resp.GetNotification() {
		var key string
		for _, e := range n.GetPrefix().GetElem() {
			switch e.Name {
			case "cursor":
				key = "cursor/" + e.Key["interface"] + "/" + e.Key["target"] + e.Key["module"] + "/"
			case "mode":
				key = "mode/" + e.Key["interface"] + "/"
			}
		}
		for _, u := range n.GetUpdate() {
			leaves[key+lastElem(u.GetPath())] = u.GetVal()
		}
	}
	if got := leaves["path"].GetStringVal(); got != fc.stateDump.Path {
		t.Errorf("path = %q", got)
	}
	if got := leaves["cursor/swp53/Remote1/uid"].GetIntVal(); got != 1996 {
		t.Errorf("remote uid = %d", got)
	}
	if got := leaves["cursor/swp53/Remote1/remote-serial"].GetStringVal(); got != "CLA2630000411" {
		t.Errorf("remote serial = %q", got)
	}
	if _, ok := leaves["cursor/swp53/Local0/remote-serial"]; ok {
		t.Error("local cursor carries a remote-serial leaf")
	}
	if got := leaves["mode/swp53/mode"].GetStringVal(); got != "staging" {
		t.Errorf("mode = %q", got)
	}
}

// A path that merely contains a "state-store" element further down is not the
// state-store view.
func TestStateStoreRequestedAnchored(t *testing.T) {
	req := &gpb.GetRequest{Path: []*gpb.Path{{Elem: []*gpb.PathElem{{Name: "interfaces"}, {Name: "state-store"}}}}}
	if stateStoreRequested(req) {
		t.Error("matched a non-root state-store element")
	}
}

func TestGetStateStoreWithoutActioner(t *testing.T) {
	s := New(store.New(), nil)
	_, err := s.Get(context.Background(), &gpb.GetRequest{
		Path: []*gpb.Path{{Elem: []*gpb.PathElem{{Name: "state-store"}}}},
	})
	if err == nil {
		t.Fatal("Get without an actioner succeeded")
	}
}

func lastElem(p *gpb.Path) string {
	el := p.GetElem()
	if len(el) == 0 {
		return ""
	}
	return el[len(el)-1].Name
}
