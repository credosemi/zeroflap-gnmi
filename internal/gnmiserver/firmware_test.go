package gnmiserver

import (
	"context"
	"strings"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/credosemi/zf-gnmi/internal/fwcache"
	"github.com/credosemi/zf-gnmi/internal/fwimage"
	"github.com/credosemi/zf-gnmi/internal/model"
	"github.com/credosemi/zf-gnmi/internal/store"
)

var testSHA = strings.Repeat("ab", 32)

func fwPath(target, module, action string) *gpb.Path {
	elems := []*gpb.PathElem{
		{Name: "interfaces"},
		{Name: "interface", Key: map[string]string{"name": "swp1,swp2"}},
	}
	if target != "" {
		elems = append(elems, &gpb.PathElem{Name: "target", Key: map[string]string{"target": target}})
	}
	if module != "" {
		elems = append(elems, &gpb.PathElem{Name: "module", Key: map[string]string{"module": module}})
	}
	elems = append(elems, &gpb.PathElem{Name: "firmware"}, &gpb.PathElem{Name: action})
	return &gpb.Path{Origin: origin, Elem: elems}
}

func setFw(t *testing.T, fc *fakeClearer, path *gpb.Path, val *gpb.TypedValue) (*gpb.SetResponse, error) {
	t.Helper()
	return New(store.New(), fc).Set(context.Background(), &gpb.SetRequest{Update: []*gpb.Update{{Path: path, Val: val}}})
}

func jsonVal(s string) *gpb.TypedValue { return &gpb.TypedValue{Value: &gpb.TypedValue_JsonVal{JsonVal: []byte(s)}} }

func TestSetFirmwareUpdate(t *testing.T) {
	fc := &fakeClearer{}
	resp, err := setFw(t, fc, fwPath("local", "", "update"),
		jsonVal(`{"image":"`+strings.ToUpper(testSHA)+`","run":true,"commit":true}`))
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	if fc.fwOp != model.OpFirmwareUpdate || fc.fwReq.Image != testSHA || !fc.fwReq.Run || !fc.fwReq.Commit || fc.fwReq.Remote {
		t.Fatalf("got %s %+v", fc.fwOp, fc.fwReq)
	}
	if len(fc.fwScope.Interfaces) != 2 {
		t.Fatalf("scope %+v", fc.fwScope)
	}
	if id, _ := setRespJobID(resp); id != "11" {
		t.Fatalf("response %v", resp)
	}
}

func setRespJobID(r *gpb.SetResponse) (string, bool) {
	for _, u := range r.GetResponse() {
		for _, e := range u.GetPath().GetElem() {
			if e.Name == "job" {
				return e.Key["id"], true
			}
		}
	}
	return "", false
}

func TestSetFirmwareRemoteModuleAndActions(t *testing.T) {
	fc := &fakeClearer{}
	if _, err := setFw(t, fc, fwPath("remote", "1", "run-image"), boolV(true)); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if fc.fwOp != model.OpFirmwareRunImage || !fc.fwReq.Remote || fc.fwReq.Module == nil || *fc.fwReq.Module != 1 {
		t.Fatalf("got %s %+v", fc.fwOp, fc.fwReq)
	}
	if _, err := setFw(t, fc, fwPath("", "", "commit"), boolV(true)); err != nil || fc.fwOp != model.OpFirmwareCommit || fc.fwReq.Remote {
		t.Fatalf("commit: %v %s %+v", err, fc.fwOp, fc.fwReq)
	}
	// firmware/run is still the on-demand firmware re-read.
	if _, err := setFw(t, fc, fwPath("", "", "run"), boolV(true)); err != nil || fc.runRoutineOp != model.OpFirmware {
		t.Fatalf("firmware/run: %v %s", err, fc.runRoutineOp)
	}
}

func boolV(b bool) *gpb.TypedValue { return &gpb.TypedValue{Value: &gpb.TypedValue_BoolVal{BoolVal: b}} }

func TestSetFirmwareRejects(t *testing.T) {
	cases := []struct {
		name string
		path *gpb.Path
		val  *gpb.TypedValue
		want codes.Code
	}{
		{"no value", fwPath("", "", "update"), boolV(true), codes.InvalidArgument},
		{"bad sha", fwPath("", "", "update"), jsonVal(`{"image":"xyz"}`), codes.InvalidArgument},
		{"unknown field", fwPath("", "", "update"), jsonVal(`{"image":"` + testSHA + `","bogus":1}`), codes.InvalidArgument},
		{"commit without run", fwPath("", "", "update"), jsonVal(`{"image":"` + testSHA + `","commit":true}`), codes.InvalidArgument},
		{"local module 1", fwPath("local", "1", "update"), jsonVal(`{"image":"` + testSHA + `"}`), codes.InvalidArgument},
		{"bad target", fwPath("middle", "", "commit"), boolV(true), codes.InvalidArgument},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := setFw(t, &fakeClearer{}, tc.path, tc.val); status.Code(err) != tc.want {
				t.Fatalf("err %v, want %v", err, tc.want)
			}
		})
	}
	// An image not in the cache is NotFound, naming how to upload it.
	_, err := setFw(t, &fakeClearer{fwErr: fwcache.ErrNotFound}, fwPath("", "", "update"), jsonVal(`{"image":"`+testSHA+`"}`))
	if status.Code(err) != codes.NotFound || !strings.Contains(err.Error(), "File.Put") {
		t.Fatalf("missing image: %v", err)
	}
}

func TestFirmwareUncommittedLeaf(t *testing.T) {
	leafs := func(fw model.FirmwareInfo) map[string]*gpb.TypedValue {
		n := firmwareNotificationFor(model.FirmwareSample{Interface: "swp1", Target: "Local", Firmware: fw}, time.Now())
		out := map[string]*gpb.TypedValue{}
		for _, u := range n.Update {
			out[u.Path.Elem[len(u.Path.Elem)-1].Name] = u.Val
		}
		return out
	}
	l := leafs(model.FirmwareInfo{ImageA: "0.5.15", ImageB: "0.5.19", Operational: "b", Administrative: "a"})
	if v, ok := l["uncommitted"]; !ok || !v.GetBoolVal() {
		t.Fatalf("uncommitted leaf %v", l)
	}
	if l = leafs(model.FirmwareInfo{ImageA: "0.5.15", Operational: "a", Administrative: "a"}); l["uncommitted"].GetBoolVal() {
		t.Fatal("committed image reported uncommitted")
	}
	if _, ok := leafs(model.FirmwareInfo{ImageA: "1.0.0"})["uncommitted"]; ok {
		t.Fatal("uncommitted sent without roles")
	}
}

func TestFirmwareImagesView(t *testing.T) {
	s := New(store.New(), &fakeClearer{})
	get := func() *gpb.GetResponse {
		r, err := s.Get(context.Background(), &gpb.GetRequest{Path: []*gpb.Path{{Elem: []*gpb.PathElem{{Name: "firmware-images"}}}}})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if len(get().Notification) != 0 {
		t.Fatal("no cache: the view must be empty")
	}
	cache, _ := fwcache.Open(t.TempDir(), 1<<20, nil)
	img := fwimage.Build(fwimage.ProductID{Major: 30, Minor: 31}, fwimage.Version{Major: 0, Minor: 5, Build: 19}, make([]byte, 500))
	e, _ := cache.PutBytes(img, "")
	s.SetFirmwareImages(cache)
	r := get()
	if len(r.Notification) != 1 || r.Notification[0].Prefix.Elem[1].Key["sha256"] != e.SHA256 {
		t.Fatalf("view %v", r)
	}
	got := map[string]string{}
	for _, u := range r.Notification[0].Update {
		got[u.Path.Elem[len(u.Path.Elem)-1].Name] = u.Val.GetStringVal()
	}
	if got["version"] != "0.5.19" || got["product-id"] != "30/31" {
		t.Fatalf("leaves %v", got)
	}
}
