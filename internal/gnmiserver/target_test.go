package gnmiserver

import (
	"context"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"

	"github.com/credosemi/zf-gnmi/internal/store"
)

// checkTargets fails unless every notification carries want as its prefix
// target, keeps the credo origin and still has its path elements.
func checkTargets(t *testing.T, what string, notifs []*gpb.Notification, want string) {
	t.Helper()
	if len(notifs) == 0 {
		t.Fatalf("%s: no notifications", what)
	}
	for i, n := range notifs {
		p := n.GetPrefix()
		if got := p.GetTarget(); got != want {
			t.Errorf("%s: notification %d prefix target = %q, want %q", what, i, got, want)
		}
		if p.GetOrigin() != origin || len(p.GetElem()) == 0 {
			t.Errorf("%s: notification %d prefix lost origin or elems: %v", what, i, p)
		}
	}
}

func TestWithTargetCopiesPrefix(t *testing.T) {
	orig := &gpb.Notification{Timestamp: 7, Prefix: pathOf(el("interfaces")), Update: []*gpb.Update{{}}}
	got := withTarget(orig, "sw1")
	if got.GetPrefix().GetTarget() != "sw1" || got.GetTimestamp() != 7 || len(got.GetUpdate()) != 1 {
		t.Fatalf("withTarget = %v", got)
	}
	if orig.GetPrefix().GetTarget() != "" {
		t.Fatal("withTarget modified the original prefix")
	}
	if withTarget(orig, "") != orig {
		t.Fatal("an empty target should return the notification unchanged")
	}
}

func TestGetEchoesTarget(t *testing.T) {
	s := New(selectorStore(), &fakeClearer{})
	for _, tc := range []struct {
		name  string
		paths []*gpb.Path
	}{
		{"telemetry", nil},
		{"system view", []*gpb.Path{pathOf(el("system"), el("version"))}},
	} {
		for _, target := range []string{"sw1", ""} {
			resp, err := s.Get(context.Background(), &gpb.GetRequest{
				Prefix: &gpb.Path{Origin: origin, Target: target}, Path: tc.paths,
			})
			if err != nil {
				t.Fatalf("%s: Get: %v", tc.name, err)
			}
			checkTargets(t, tc.name+" target="+target, resp.GetNotification(), target)
		}
	}
}

func TestSetEchoesTarget(t *testing.T) {
	s := New(store.New(), &fakeClearer{})
	req := modeReq("swp3", "down")
	req.Prefix = &gpb.Path{Target: "sw1"}
	resp, err := s.Set(context.Background(), req)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	if got := resp.GetPrefix().GetTarget(); got != "sw1" {
		t.Fatalf("SetResponse prefix target = %q, want sw1", got)
	}
	resp, err = s.Set(context.Background(), modeReq("swp3", "down"))
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	if resp.GetPrefix() != nil {
		t.Fatalf("SetResponse prefix = %v, want none for a request without a target", resp.GetPrefix())
	}
}

func TestSubscribeEchoesTarget(t *testing.T) {
	client := dialSelector(t, New(selectorStore(), nil))
	for _, target := range []string{"sw1", ""} {
		for _, mode := range []gpb.SubscriptionList_Mode{gpb.SubscriptionList_ONCE, gpb.SubscriptionList_STREAM} {
			notifs, err := subscribeUntilSync(t, client, &gpb.SubscriptionList{
				Mode: mode, Prefix: &gpb.Path{Origin: origin, Target: target},
			})
			if err != nil {
				t.Fatalf("%v: %v", mode, err)
			}
			checkTargets(t, mode.String()+" target="+target, notifs, target)
		}
	}
}

func TestSubscribePollEchoesTarget(t *testing.T) {
	client := dialSelector(t, New(selectorStore(), nil))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := client.Subscribe(ctx)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	sub := &gpb.SubscriptionList{Mode: gpb.SubscriptionList_POLL, Prefix: &gpb.Path{Origin: origin, Target: "sw1"}}
	if err := stream.Send(&gpb.SubscribeRequest{Request: &gpb.SubscribeRequest_Subscribe{Subscribe: sub}}); err != nil {
		t.Fatalf("send: %v", err)
	}
	untilSyncOn := func(what string) {
		var notifs []*gpb.Notification
		for {
			resp, err := stream.Recv()
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			if resp.GetSyncResponse() {
				checkTargets(t, what, notifs, "sw1")
				return
			}
			notifs = append(notifs, resp.GetUpdate())
		}
	}
	untilSyncOn("initial snapshot")
	if err := stream.Send(&gpb.SubscribeRequest{Request: &gpb.SubscribeRequest_Poll{Poll: &gpb.Poll{}}}); err != nil {
		t.Fatalf("poll: %v", err)
	}
	untilSyncOn("poll")
}
