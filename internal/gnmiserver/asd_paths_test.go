package gnmiserver

import (
	"testing"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
)

func asdPath(elems ...*gpb.PathElem) *gpb.Path { return &gpb.Path{Origin: origin, Elem: elems} }

func TestAutoShutdownScopeFromPath(t *testing.T) {
	ifc := &gpb.PathElem{Name: "interface", Key: map[string]string{"name": "swp1,swp2"}}
	asd := &gpb.PathElem{Name: "auto-shutdown"}
	desired := &gpb.PathElem{Name: "desired"}

	ifaces, ok, err := autoShutdownScopeFromPath(nil, asdPath(&gpb.PathElem{Name: "interfaces"}, ifc, asd, desired))
	if !ok || err != nil || len(ifaces) != 2 || ifaces[0] != "swp1" || ifaces[1] != "swp2" {
		t.Fatalf("interface path = %v, %v, %v; want [swp1 swp2], ok", ifaces, ok, err)
	}

	// The prefix may carry part of the path.
	if ifaces, ok, err := autoShutdownScopeFromPath(asdPath(ifc, asd), asdPath(desired)); !ok || err != nil || len(ifaces) != 2 {
		t.Errorf("prefix + desired = %v, %v, %v; want the interfaces", ifaces, ok, err)
	}

	// The on-demand routine and the bare container are not this Set.
	if _, ok, _ := autoShutdownScopeFromPath(nil, asdPath(ifc, asd, &gpb.PathElem{Name: "run"})); ok {
		t.Error("auto-shutdown/run matched the desired-value Set")
	}
	if _, ok, _ := autoShutdownScopeFromPath(nil, asdPath(ifc, asd)); ok {
		t.Error("bare auto-shutdown matched; the value is the desired leaf")
	}

	// Deeper keys are refused, not widened to the interface.
	for _, e := range []string{"target", "module", "dport", "side"} {
		deep := asdPath(ifc, &gpb.PathElem{Name: e, Key: map[string]string{"x": "1"}}, asd, desired)
		if _, ok, err := autoShutdownScopeFromPath(nil, deep); !ok || err == nil {
			t.Errorf("%s key: ok=%v err=%v, want an error", e, ok, err)
		}
	}
}
