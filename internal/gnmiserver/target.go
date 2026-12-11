package gnmiserver

import (
	gpb "github.com/openconfig/gnmi/proto/gnmi"
)

// The gNMI path target (gNMI specification §2.2.2.1) names the device a request
// is for. A collector reaching many devices through one proxy or tunnel server
// sets it in the request prefix and tells responses apart by it. The server does
// not interpret it, but when a request's prefix sets it, every response must carry
// the same value in its prefix; when the request does not set it, no response
// may.
//
// It is unrelated to the target[target=local|remote] path element of the served
// tree.

// withTarget returns n with target in its prefix. The prefix is copied, not
// modified: notifications and their prefixes may be shared (the
// suppress_redundant cache keys on them). An empty target returns n unchanged.
func withTarget(n *gpb.Notification, target string) *gpb.Notification {
	if target == "" || n == nil {
		return n
	}
	p := &gpb.Path{Target: target}
	if pre := n.GetPrefix(); pre != nil {
		p.Origin, p.Elem = pre.GetOrigin(), pre.GetElem()
	}
	return &gpb.Notification{
		Timestamp: n.GetTimestamp(),
		Prefix:    p,
		Update:    n.GetUpdate(),
		Delete:    n.GetDelete(),
		Atomic:    n.GetAtomic(),
	}
}

// targetStream is a Subscribe stream whose every update carries the
// subscription list's prefix target. sync_response carries no prefix.
type targetStream struct {
	gpb.GNMI_SubscribeServer
	target string
}

func (t targetStream) Send(r *gpb.SubscribeResponse) error {
	if u := r.GetUpdate(); u != nil {
		r = &gpb.SubscribeResponse{Response: &gpb.SubscribeResponse_Update{Update: withTarget(u, t.target)}}
	}
	return t.GNMI_SubscribeServer.Send(r)
}
