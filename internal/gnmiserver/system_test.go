package gnmiserver

import (
	"context"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/credosemi/zf-gnmi/internal/model"
	"github.com/credosemi/zf-gnmi/internal/store"
)

// systemVersion Gets path and returns the system/version leaf.
func systemVersion(t *testing.T, s *Server, path *gpb.Path) string {
	t.Helper()
	resp, err := s.Get(context.Background(), &gpb.GetRequest{Path: []*gpb.Path{path}})
	if err != nil {
		t.Fatalf("Get %v: %v", path, err)
	}
	for _, n := range resp.GetNotification() {
		if elems := n.GetPrefix().GetElem(); len(elems) != 1 || elems[0].Name != "system" {
			t.Fatalf("prefix = %v, want system", n.GetPrefix())
		}
		for _, u := range n.GetUpdate() {
			if lastElem(u.GetPath()) == "version" {
				return u.GetVal().GetStringVal()
			}
		}
	}
	t.Fatalf("no system/version leaf in %v", resp)
	return ""
}

func TestGetSystemVersion(t *testing.T) {
	s := New(store.New(), nil)
	if got := systemVersion(t, s, &gpb.Path{Elem: []*gpb.PathElem{el("system")}}); got != "dev" {
		t.Errorf("version before SetVersion = %q, want dev", got)
	}
	s.SetVersion("0.1.0")
	for _, p := range []*gpb.Path{
		{Elem: []*gpb.PathElem{el("system")}},
		{Elem: []*gpb.PathElem{el("system"), el("version")}},
		{Origin: origin, Elem: []*gpb.PathElem{el("system")}},
	} {
		if got := systemVersion(t, s, p); got != "0.1.0" {
			t.Errorf("Get %v: version = %q, want 0.1.0", p, got)
		}
	}
	// An empty version keeps the one already set.
	s.SetVersion("")
	if got := systemVersion(t, s, &gpb.Path{Elem: []*gpb.PathElem{el("system")}}); got != "0.1.0" {
		t.Errorf("version after SetVersion(\"\") = %q, want 0.1.0", got)
	}
}

func TestGetJobsDisruptive(t *testing.T) {
	fc := &fakeClearer{jobs: []model.Job{
		{ID: 1, Kind: model.OpCMISAccess, Scope: "swp1", State: model.OpRunning, Disruptive: true},
		{ID: 2, Kind: model.OpClearCounters, Scope: "all", State: model.OpRunning},
	}}
	s := New(store.New(), fc)
	resp, err := s.Get(context.Background(), &gpb.GetRequest{
		Path: []*gpb.Path{{Elem: []*gpb.PathElem{el("jobs")}}},
	})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	got := map[string]*bool{}
	for _, n := range resp.GetNotification() {
		var id string
		for _, e := range n.GetPrefix().GetElem() {
			if e.Name == "job" {
				id = e.Key["id"]
			}
		}
		for _, u := range n.GetUpdate() {
			if lastElem(u.GetPath()) == "disruptive" {
				v := u.GetVal().GetBoolVal()
				got[id] = &v
			}
		}
	}
	if got["1"] == nil || !*got["1"] {
		t.Errorf("job 1 disruptive = %v, want true", got["1"])
	}
	if got["2"] == nil || *got["2"] {
		t.Errorf("job 2 disruptive = %v, want an explicit false", got["2"])
	}
}

// openSyncedStream starts a subscription of the given mode on client and reads up to
// its first sync, returning the open stream.
func openSyncedStream(t *testing.T, client gpb.GNMIClient, mode gpb.SubscriptionList_Mode) gpb.GNMI_SubscribeClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	stream, err := client.Subscribe(ctx)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	sub := &gpb.SubscriptionList{
		Mode:         mode,
		Subscription: []*gpb.Subscription{{Path: &gpb.Path{Elem: []*gpb.PathElem{el("interfaces")}}}},
	}
	if err := stream.Send(&gpb.SubscribeRequest{Request: &gpb.SubscribeRequest_Subscribe{Subscribe: sub}}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	for {
		resp, err := stream.Recv()
		if err != nil {
			t.Fatalf("Recv before sync: %v", err)
		}
		if resp.GetSyncResponse() {
			return stream
		}
	}
}

// recvUntilError reads stream until it ends, failing if that takes longer than
// a couple of seconds, and returns the error it ended with.
func recvUntilError(t *testing.T, stream gpb.GNMI_SubscribeClient) error {
	t.Helper()
	errc := make(chan error, 1)
	go func() {
		for {
			if _, err := stream.Recv(); err != nil {
				errc <- err
				return
			}
		}
	}()
	select {
	case err := <-errc:
		return err
	case <-time.After(3 * time.Second):
		t.Fatal("stream still open 3s after Shutdown")
		return nil
	}
}

// TestShutdownEndsStreams: Shutdown ends open STREAM and POLL subscriptions
// with Unavailable, so grpc.Server.GracefulStop does not wait on their clients.
func TestShutdownEndsStreams(t *testing.T) {
	srv := New(store.New(), nil)
	client := dialSelector(t, srv)
	streamSub := openSyncedStream(t, client, gpb.SubscriptionList_STREAM)
	pollSub := openSyncedStream(t, client, gpb.SubscriptionList_POLL)

	srv.Shutdown()
	srv.Shutdown() // safe to call again

	for name, s := range map[string]gpb.GNMI_SubscribeClient{"STREAM": streamSub, "POLL": pollSub} {
		if err := recvUntilError(t, s); status.Code(err) != codes.Unavailable {
			t.Errorf("%s after Shutdown: %v, want Unavailable", name, err)
		}
	}

	// A stream opened after Shutdown ends the same way once it has synced.
	late := openSyncedStream(t, client, gpb.SubscriptionList_STREAM)
	if err := recvUntilError(t, late); status.Code(err) != codes.Unavailable {
		t.Errorf("STREAM opened after Shutdown: %v, want Unavailable", err)
	}
}

// TestGetJobsOrigin: every job carries origin; a job with no origin set
// reads as operator.
func TestGetJobsOrigin(t *testing.T) {
	fc := &fakeClearer{jobs: []model.Job{
		{ID: 1, Kind: model.OpOnboard, Scope: "swp1", State: model.OpRunning, Origin: model.OriginAutomatic},
		{ID: 2, Kind: model.OpClearCounters, Scope: "all", State: model.OpRunning, Origin: model.OriginOperator},
		{ID: 3, Kind: model.OpClearCounters, Scope: "all", State: model.OpRunning},
	}}
	s := New(store.New(), fc)
	resp, err := s.Get(context.Background(), &gpb.GetRequest{
		Path: []*gpb.Path{{Elem: []*gpb.PathElem{el("jobs")}}},
	})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	got := map[string]string{}
	for _, n := range resp.GetNotification() {
		var id string
		for _, e := range n.GetPrefix().GetElem() {
			if e.Name == "job" {
				id = e.Key["id"]
			}
		}
		for _, u := range n.GetUpdate() {
			if lastElem(u.GetPath()) == "origin" {
				got[id] = u.GetVal().GetStringVal()
			}
		}
	}
	want := map[string]string{"1": "automatic", "2": "operator", "3": "operator"}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("job %s origin = %q, want %q", id, got[id], w)
		}
	}
}
