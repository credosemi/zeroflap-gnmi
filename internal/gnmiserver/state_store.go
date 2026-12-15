package gnmiserver

import (
	"strconv"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/credosemi/zf-gnmi/internal/model"
)

// stateStoreRequested reports whether a Get targets the on-disk state store view
// (credo:/state-store), a diagnostics path behind the hidden `zfctl state
// dump`. Only the first element is matched, so telemetry paths are unaffected.
func stateStoreRequested(req *gpb.GetRequest) bool {
	for _, p := range req.GetPath() {
		var elems []*gpb.PathElem
		if pre := req.GetPrefix(); pre != nil {
			elems = append(elems, pre.Elem...)
		}
		elems = append(elems, p.Elem...)
		if len(elems) > 0 && elems[0].Name == "state-store" {
			return true
		}
	}
	return false
}

// getStateStore builds a GetResponse describing the state store: one
// notification for the file, one per persisted event-log cursor and one per
// persisted interface mode.
func (s *Server) getStateStore() (*gpb.GetResponse, error) {
	if s.act == nil {
		return nil, status.Error(codes.Unimplemented, "the state store is not supported")
	}
	return &gpb.GetResponse{Notification: stateStoreNotifications(s.act.StateDump())}, nil
}

// stateStoreNotifications renders d as:
//
//	state-store/path
//	state-store/cursor[interface=…][target=…][module=…]/{uid,serial,remote-serial}
//	state-store/mode[interface=…]/mode
//	state-store/auto-shutdown[interface=…]/desired
//	state-store/onboarded[serial=…]/{interface,part-number,at,last-seen,canceled,adopted,failed,reason}
func stateStoreNotifications(d model.StateDump) []*gpb.Notification {
	ts := time.Now().UnixNano()
	root := []*gpb.PathElem{{Name: "state-store"}}
	b := &updateBuilder{}
	b.add(leaf("path"), strVal(d.Path))
	notifs := []*gpb.Notification{{Timestamp: ts, Prefix: &gpb.Path{Origin: origin, Elem: root}, Update: b.updates}}
	for _, c := range d.Cursors {
		elem := append(append([]*gpb.PathElem{}, root...), &gpb.PathElem{Name: "cursor", Key: map[string]string{
			"interface": c.Interface, "target": c.Target, "module": strconv.Itoa(c.Module)}})
		b := &updateBuilder{}
		b.add(leaf("uid"), intVal(int64(c.UID)))
		b.add(leaf("serial"), strVal(c.Serial))
		if c.RemoteSerial != "" {
			b.add(leaf("remote-serial"), strVal(c.RemoteSerial))
		}
		notifs = append(notifs, &gpb.Notification{Timestamp: ts, Prefix: &gpb.Path{Origin: origin, Elem: elem}, Update: b.updates})
	}
	for _, m := range d.Modes {
		elem := append(append([]*gpb.PathElem{}, root...), &gpb.PathElem{Name: "mode", Key: map[string]string{
			"interface": m.Interface}})
		b := &updateBuilder{}
		b.add(leaf("mode"), strVal(string(m.Mode)))
		notifs = append(notifs, &gpb.Notification{Timestamp: ts, Prefix: &gpb.Path{Origin: origin, Elem: elem}, Update: b.updates})
	}
	for _, a := range d.AutoShutdown {
		elem := append(append([]*gpb.PathElem{}, root...), &gpb.PathElem{Name: "auto-shutdown", Key: map[string]string{
			"interface": a.Interface}})
		b := &updateBuilder{}
		b.add(leaf("desired"), strVal(string(a.Desired)))
		notifs = append(notifs, &gpb.Notification{Timestamp: ts, Prefix: &gpb.Path{Origin: origin, Elem: elem}, Update: b.updates})
	}
	for _, o := range d.Onboarded {
		elem := append(append([]*gpb.PathElem{}, root...), &gpb.PathElem{Name: "onboarded", Key: map[string]string{
			"serial": o.Serial}})
		b := &updateBuilder{}
		b.add(leaf("interface"), strVal(o.Interface))
		b.add(leaf("part-number"), strVal(o.PartNumber))
		b.add(leaf("at"), strVal(o.At.UTC().Format(time.RFC3339Nano)))
		b.add(leaf("last-seen"), strVal(o.LastSeen.UTC().Format(time.RFC3339Nano)))
		b.add(leaf("canceled"), boolVal(o.Canceled))
		b.add(leaf("adopted"), boolVal(o.Adopted))
		b.add(leaf("failed"), boolVal(o.Failed))
		if o.Reason != "" {
			b.add(leaf("reason"), strVal(o.Reason))
		}
		notifs = append(notifs, &gpb.Notification{Timestamp: ts, Prefix: &gpb.Path{Origin: origin, Elem: elem}, Update: b.updates})
	}
	return notifs
}
