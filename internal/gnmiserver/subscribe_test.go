package gnmiserver

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/credosemi/zf-gnmi/internal/model"
	"github.com/credosemi/zf-gnmi/internal/store"
)

// openStream starts a Subscribe with sub and returns a channel of its responses
// (closed when the stream ends) and the stream's terminal error.
func openStream(t *testing.T, client gpb.GNMIClient, sub *gpb.SubscriptionList) (<-chan *gpb.SubscribeResponse, func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	stream, err := client.Subscribe(ctx)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	if err := stream.Send(&gpb.SubscribeRequest{Request: &gpb.SubscribeRequest_Subscribe{Subscribe: sub}}); err != nil {
		t.Fatalf("send: %v", err)
	}
	out := make(chan *gpb.SubscribeResponse, 64)
	errc := make(chan error, 1)
	go func() {
		defer close(out)
		for {
			resp, err := stream.Recv()
			if err != nil {
				errc <- err
				return
			}
			out <- resp
		}
	}()
	return out, func() error { return <-errc }
}

// untilSync collects updates up to the first sync_response.
func untilSync(t *testing.T, ch <-chan *gpb.SubscribeResponse) []*gpb.Notification {
	t.Helper()
	var notifs []*gpb.Notification
	timeout := time.After(5 * time.Second)
	for {
		select {
		case resp, ok := <-ch:
			if !ok {
				t.Fatal("stream ended before sync_response")
			}
			if resp.GetSyncResponse() {
				return notifs
			}
			notifs = append(notifs, resp.GetUpdate())
		case <-timeout:
			t.Fatal("no sync_response within 5s")
		}
	}
}

// nextUpdate waits up to d for one update, or returns nil.
func nextUpdate(ch <-chan *gpb.SubscribeResponse, d time.Duration) *gpb.Notification {
	select {
	case resp, ok := <-ch:
		if !ok {
			return nil
		}
		return resp.GetUpdate()
	case <-time.After(d):
		return nil
	}
}

func uidOf(n *gpb.Notification) string {
	for _, e := range n.GetPrefix().GetElem() {
		if e.GetName() == "entry" {
			return e.GetKey()["uid"]
		}
	}
	return ""
}

func onChange(path *gpb.Path) *gpb.SubscriptionList {
	return &gpb.SubscriptionList{Mode: gpb.SubscriptionList_STREAM, Subscription: []*gpb.Subscription{
		{Path: path, Mode: gpb.SubscriptionMode_ON_CHANGE},
	}}
}

// TestOnChangeDeliversNewEntriesToEveryStream: two concurrent ON_CHANGE streams
// each get the buffered entries, a sync, then each new entry once, as soon as
// it is stored (no sample interval involved).
func TestOnChangeDeliversNewEntriesToEveryStream(t *testing.T) {
	st := selectorStore()
	client := dialSelector(t, New(st, nil))
	a, _ := openStream(t, client, onChange(eventLogPath))
	b, _ := openStream(t, client, onChange(eventLogPath))
	for name, ch := range map[string]<-chan *gpb.SubscribeResponse{"a": a, "b": b} {
		if got := summarize(untilSync(t, ch)); !slices.Equal(got, []string{"event-log:swp1", "event-log:swp2"}) {
			t.Errorf("stream %s initial snapshot = %v", name, got)
		}
	}

	st.AppendEvents([]model.EventLogEntry{{Interface: "swp1", Target: "Local", UID: 9}})
	for name, ch := range map[string]<-chan *gpb.SubscribeResponse{"a": a, "b": b} {
		n := nextUpdate(ch, 2*time.Second)
		if n == nil || uidOf(n) != "9" {
			t.Fatalf("stream %s: got %v, want the new entry uid 9", name, n)
		}
		if extra := nextUpdate(ch, 200*time.Millisecond); extra != nil {
			t.Errorf("stream %s: unexpected extra update %v", name, extra)
		}
	}
}

// TestOnChangeUpdatesOnly skips the initial snapshot but still sends sync and
// later entries.
func TestOnChangeUpdatesOnly(t *testing.T) {
	st := selectorStore()
	client := dialSelector(t, New(st, nil))
	sub := onChange(eventLogPath)
	sub.UpdatesOnly = true
	ch, _ := openStream(t, client, sub)
	if got := untilSync(t, ch); len(got) != 0 {
		t.Fatalf("updates_only sent %d updates before sync, want 0", len(got))
	}
	st.AppendEvents([]model.EventLogEntry{{Interface: "swp2", Target: "Remote", Module: 1, UID: 3}})
	if n := nextUpdate(ch, 2*time.Second); n == nil || uidOf(n) != "3" {
		t.Fatalf("got %v, want the new entry uid 3", n)
	}
}

// TestOnChangeHeartbeat re-sends the ON_CHANGE snapshot without any change.
func TestOnChangeHeartbeat(t *testing.T) {
	client := dialSelector(t, New(selectorStore(), nil))
	sub := &gpb.SubscriptionList{Mode: gpb.SubscriptionList_STREAM, Subscription: []*gpb.Subscription{
		{Path: firmwarePath, Mode: gpb.SubscriptionMode_ON_CHANGE, HeartbeatInterval: uint64(100 * time.Millisecond)},
	}}
	ch, _ := openStream(t, client, sub)
	untilSync(t, ch)
	n := nextUpdate(ch, 2*time.Second)
	if n == nil || summarize([]*gpb.Notification{n})[0][:len("firmware:")] != "firmware:" {
		t.Fatalf("no heartbeat re-send of the firmware snapshot: %v", n)
	}
}

// TestHeartbeatOnlyResendsItsSubscription: a heartbeat on the firmware
// subscription re-sends firmware only, not the event-log buffer of another
// ON_CHANGE subscription on the same stream (Telegraf's layout).
func TestHeartbeatOnlyResendsItsSubscription(t *testing.T) {
	client := dialSelector(t, New(selectorStore(), nil))
	sub := &gpb.SubscriptionList{Mode: gpb.SubscriptionList_STREAM, Subscription: []*gpb.Subscription{
		{Path: firmwarePath, Mode: gpb.SubscriptionMode_ON_CHANGE, HeartbeatInterval: uint64(100 * time.Millisecond)},
		{Path: eventLogPath, Mode: gpb.SubscriptionMode_ON_CHANGE},
	}}
	ch, _ := openStream(t, client, sub)
	if got := summarize(untilSync(t, ch)); !slices.Equal(got, []string{"event-log:swp1", "event-log:swp2", "firmware:swp1", "firmware:swp2"}) {
		t.Fatalf("initial snapshot = %v", got)
	}
	var resent []*gpb.Notification
	deadline := time.After(550 * time.Millisecond) // about five heartbeats
	for collecting := true; collecting; {
		select {
		case resp, ok := <-ch:
			if !ok {
				t.Fatal("stream ended")
			}
			resent = append(resent, resp.GetUpdate())
		case <-deadline:
			collecting = false
		}
	}
	if len(resent) == 0 {
		t.Fatal("no heartbeat re-send")
	}
	for _, kind := range summarize(resent) {
		if !strings.HasPrefix(kind, "firmware:") {
			t.Errorf("heartbeat re-sent %s; only the firmware subscription asked for one", kind)
		}
	}
}

// TestOnChangeRejectedForTelemetry: ON_CHANGE on a path reaching telemetry
// (explicitly, or with no kind) is InvalidArgument.
func TestOnChangeRejectedForTelemetry(t *testing.T) {
	client := dialSelector(t, New(selectorStore(), nil))
	for name, p := range map[string]*gpb.Path{
		"telemetry path": telemetryPath,
		"no kind":        pathOf(el("interfaces")),
	} {
		_, wait := openStream(t, client, onChange(p))
		if err := wait(); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: err = %v, want InvalidArgument", name, err)
		}
	}
}

// TestTargetDefinedSplitsByKind: the default mode (TARGET_DEFINED) samples
// telemetry and sends event-log entries on change.
func TestTargetDefinedSplitsByKind(t *testing.T) {
	st := selectorStore()
	client := dialSelector(t, New(st, nil))
	ch, _ := openStream(t, client, &gpb.SubscriptionList{Mode: gpb.SubscriptionList_STREAM, Subscription: []*gpb.Subscription{
		{Path: pathOf(el("interfaces")), SampleInterval: uint64(time.Hour)},
	}})
	if got := summarize(untilSync(t, ch)); !slices.Equal(got, everything) {
		t.Fatalf("initial snapshot = %v, want everything", got)
	}
	st.AppendEvents([]model.EventLogEntry{{Interface: "swp1", Target: "Local", UID: 11}})
	if n := nextUpdate(ch, 2*time.Second); n == nil || uidOf(n) != "11" {
		t.Fatalf("got %v, want event uid 11 sent on change (the sample interval is an hour)", n)
	}
}

// TestLeafSelection: a path below the kind returns only the leaves it names.
func TestLeafSelection(t *testing.T) {
	st := store.New()
	st.Set([]model.Sample{{Interface: "swp1", Target: "Local", Side: "Media", UpdatedAt: time.Now(),
		Telemetry: model.Telemetry{LinkStatus: true, RatingScore: pi64(7)}}})
	st.AppendEvents([]model.EventLogEntry{
		{Interface: "swp1", Target: "Local", UID: 1, EventID: 0x100, Event: "a"},
		{Interface: "swp1", Target: "Local", UID: 2, EventID: 0x200, Event: "b"},
	})
	srv := New(st, nil)
	leavesOf := func(paths ...*gpb.Path) map[string]int {
		t.Helper()
		resp, err := srv.Get(context.Background(), &gpb.GetRequest{Path: paths})
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		out := map[string]int{}
		for _, n := range resp.GetNotification() {
			for _, u := range n.GetUpdate() {
				out[uidOf(n)+"/"+u.GetPath().GetElem()[0].GetName()]++
			}
		}
		return out
	}
	tel := append(slices.Clone(telemetryPath.Elem), el("rating-score"))
	if got := leavesOf(pathOf(tel...)); len(got) != 1 || got["/rating-score"] != 1 {
		t.Errorf("telemetry/rating-score selected %v, want only rating-score", got)
	}
	ev := append(slices.Clone(eventLogPath.Elem), el("entry", "uid", "2"), el("event-id"))
	if got := leavesOf(pathOf(ev...)); len(got) != 1 || got["2/event-id"] != 1 {
		t.Errorf("event-log/entry[uid=2]/event-id selected %v, want only entry 2's event-id", got)
	}
	// Two paths on the same record: the union of their leaves.
	ev2 := append(slices.Clone(eventLogPath.Elem), el("entry"), el("event"))
	if got := leavesOf(pathOf(ev...), pathOf(ev2...)); got["2/event-id"] != 1 || got["1/event"] != 1 || got["2/event"] != 1 || len(got) != 3 {
		t.Errorf("union selected %v", got)
	}
}
