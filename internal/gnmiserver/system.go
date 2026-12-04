package gnmiserver

import (
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
)

// systemRequested reports whether a Get targets the daemon's own information
// (credo:/system). Only the first element is matched, so telemetry paths are
// unaffected.
func systemRequested(req *gpb.GetRequest) bool {
	for _, p := range req.GetPath() {
		var elems []*gpb.PathElem
		if pre := req.GetPrefix(); pre != nil {
			elems = append(elems, pre.Elem...)
		}
		elems = append(elems, p.Elem...)
		if len(elems) > 0 && elems[0].Name == "system" {
			return true
		}
	}
	return false
}

// getSystem builds a GetResponse describing the daemon itself. An installer
// reads version to decide whether to upgrade and to confirm a new binary came
// up.
func (s *Server) getSystem() (*gpb.GetResponse, error) {
	return &gpb.GetResponse{Notification: systemNotifications(s.version)}, nil
}

// systemNotifications renders:
//
//	system/version
func systemNotifications(version string) []*gpb.Notification {
	b := &updateBuilder{}
	b.add(leaf("version"), strVal(version))
	return []*gpb.Notification{{
		Timestamp: time.Now().UnixNano(),
		Prefix:    &gpb.Path{Origin: origin, Elem: []*gpb.PathElem{{Name: "system"}}},
		Update:    b.updates,
	}}
}
