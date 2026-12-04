package gnmiserver

import (
	"context"
	"net"
	"slices"
	"sort"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/credosemi/zf-gnmi/internal/model"
	"github.com/credosemi/zf-gnmi/internal/store"
)

func el(name string, kv ...string) *gpb.PathElem {
	e := &gpb.PathElem{Name: name}
	if len(kv) > 0 {
		e.Key = map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			e.Key[kv[i]] = kv[i+1]
		}
	}
	return e
}

func pathOf(elems ...*gpb.PathElem) *gpb.Path { return &gpb.Path{Origin: origin, Elem: elems} }

var (
	telemetryPath = pathOf(el("interfaces"), el("interface"), el("target"), el("module"), el("dport"), el("side"), el("telemetry"))
	eventLogPath  = pathOf(el("interfaces"), el("interface"), el("target"), el("module"), el("event-log"))
	firmwarePath  = pathOf(el("interfaces"), el("interface"), el("target"), el("module"), el("firmware"))
)

// selectorStore holds telemetry for two links plus a placeholder, two
// event-log entries and two firmware readings. swp2 is a 1:2 breakout: its
// remote dport 3 belongs to far-end module 1, and its remote event log and
// firmware are module 1's.
func selectorStore() *store.Store {
	st := store.New()
	now := time.Now()
	st.Set([]model.Sample{
		{Interface: "swp1", Dport: 0, Side: "Media", Target: "Local", UpdatedAt: now, Telemetry: model.Telemetry{LinkStatus: true}},
		{Interface: "swp2", Dport: 3, Module: 1, Side: "Host", Target: "Remote", UpdatedAt: now, Telemetry: model.Telemetry{LinkStatus: true}},
		{Interface: "swp3", Target: "Local", Status: "absent"},
	})
	st.AppendEvents([]model.EventLogEntry{
		{Interface: "swp1", Target: "Local", UID: 1},
		{Interface: "swp2", Target: "Remote", Module: 1, UID: 2},
	})
	st.UpsertFirmware([]model.FirmwareSample{
		{Interface: "swp1", Target: "Local"},
		{Interface: "swp2", Target: "Remote", Module: 1},
	})
	return st
}

// summarize renders notifications as sorted "kind:interface" strings.
func summarize(notifs []*gpb.Notification) []string {
	out := make([]string, 0, len(notifs))
	for _, n := range notifs {
		var iface, k string
		for _, e := range n.GetPrefix().GetElem() {
			switch e.Name {
			case "interface":
				iface = e.Key["name"]
			case "telemetry", "event-log", "firmware":
				k = e.Name
			}
		}
		out = append(out, k+":"+iface)
	}
	sort.Strings(out)
	return out
}

var everything = []string{
	"event-log:swp1", "event-log:swp2",
	"firmware:swp1", "firmware:swp2",
	"telemetry:swp1", "telemetry:swp2", "telemetry:swp3",
}

func TestSelectionForRejectsBadPaths(t *testing.T) {
	for name, p := range map[string]*gpb.Path{
		"unknown element":    pathOf(el("interfaces"), el("bogus")),
		"unknown root":       pathOf(el("openconfig-interfaces")),
		"non-numeric dport":  pathOf(el("interfaces"), el("interface"), el("target"), el("module"), el("dport", "id", "x"), el("telemetry")),
		"non-numeric module": pathOf(el("interfaces"), el("interface"), el("target"), el("module", "module", "x"), el("firmware")),
		// Schema revision 1 shapes are rejected, not silently matched.
		"old telemetry shape": pathOf(el("interfaces"), el("interface"), el("dport"), el("side"), el("target"), el("telemetry")),
		"old event-log shape": pathOf(el("interfaces"), el("interface"), el("dport"), el("target"), el("event-log")),
		"dport on event-log":  pathOf(el("interfaces"), el("interface"), el("target"), el("module"), el("dport"), el("event-log")),
		"side on firmware":    pathOf(el("interfaces"), el("interface"), el("target"), el("module"), el("side"), el("firmware")),
		"repeated element":    pathOf(el("interfaces"), el("interface"), el("interface"), el("telemetry")),
	} {
		if _, err := selectionFor(nil, []*gpb.Path{p}); err == nil {
			t.Errorf("%s: want an error, got none", name)
		}
	}
}

func TestSelectionForKinds(t *testing.T) {
	for name, tc := range map[string]struct {
		paths []*gpb.Path
		want  kind
	}{
		"no path":           {nil, kindAll},
		"interfaces":        {[]*gpb.Path{pathOf(el("interfaces"))}, kindAll},
		"interface only":    {[]*gpb.Path{pathOf(el("interfaces"), el("interface", "name", "swp1"))}, kindAll},
		"telemetry":         {[]*gpb.Path{telemetryPath}, kindTelemetry},
		"event-log":         {[]*gpb.Path{eventLogPath}, kindEventLog},
		"firmware":          {[]*gpb.Path{firmwarePath}, kindFirmware},
		"leaf under kind":   {[]*gpb.Path{pathOf(el("interfaces"), el("interface"), el("target"), el("module"), el("dport"), el("side"), el("telemetry"), el("snr"))}, kindTelemetry},
		"entry under kind":  {[]*gpb.Path{pathOf(el("interfaces"), el("interface"), el("target"), el("module"), el("event-log"), el("entry", "uid", "3"))}, kindEventLog},
		"stops at dport":    {[]*gpb.Path{pathOf(el("interfaces"), el("interface"), el("target"), el("module"), el("dport", "id", "0"))}, kindTelemetry},
		"stops at module":   {[]*gpb.Path{pathOf(el("interfaces"), el("interface"), el("target"), el("module", "module", "1"))}, kindAll},
		"two paths (union)": {[]*gpb.Path{telemetryPath, firmwarePath}, kindTelemetry | kindFirmware},
	} {
		sel, err := selectionFor(nil, tc.paths)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var got kind
		for _, s := range sel {
			got |= s.kinds
		}
		if got != tc.want {
			t.Errorf("%s: kinds = %b, want %b", name, got, tc.want)
		}
	}
}

func TestGetHonoursPaths(t *testing.T) {
	srv := New(selectorStore(), nil)
	for name, tc := range map[string]struct {
		prefix *gpb.Path
		paths  []*gpb.Path
		want   []string
	}{
		"no path: everything (zfctl's whole-tree Get)": {nil, nil, everything},
		"interfaces: everything":                          {nil, []*gpb.Path{pathOf(el("interfaces"))}, everything},
		"telemetry only (placeholder included)": {nil, []*gpb.Path{telemetryPath},
			[]string{"telemetry:swp1", "telemetry:swp2", "telemetry:swp3"}},
		"event-log only": {nil, []*gpb.Path{eventLogPath}, []string{"event-log:swp1", "event-log:swp2"}},
		"firmware only":  {nil, []*gpb.Path{firmwarePath}, []string{"firmware:swp1", "firmware:swp2"}},
		"telemetry for one interface": {nil,
			[]*gpb.Path{pathOf(el("interfaces"), el("interface", "name", "swp2"), el("target"), el("module"), el("dport"), el("side"), el("telemetry"))},
			[]string{"telemetry:swp2"}},
		"telemetry by side (placeholder matches any side)": {nil,
			[]*gpb.Path{pathOf(el("interfaces"), el("interface"), el("target"), el("module"), el("dport"), el("side", "side", "media"), el("telemetry"))},
			[]string{"telemetry:swp1", "telemetry:swp3"}},
		"telemetry by dport": {nil,
			[]*gpb.Path{pathOf(el("interfaces"), el("interface"), el("target"), el("module"), el("dport", "id", "3"), el("side"), el("telemetry"))},
			[]string{"telemetry:swp2"}},
		"telemetry by far-end module": {nil,
			[]*gpb.Path{pathOf(el("interfaces"), el("interface"), el("target", "target", "remote"), el("module", "module", "1"), el("dport"), el("side"), el("telemetry"))},
			[]string{"telemetry:swp2"}},
		"placeholder sits at local module 0": {nil,
			[]*gpb.Path{pathOf(el("interfaces"), el("interface", "name", "swp3"), el("target", "target", "local"), el("module", "module", "0"), el("dport", "id", "0"), el("side"), el("telemetry"))},
			[]string{"telemetry:swp3"}},
		"event-log by target (any case)": {nil,
			[]*gpb.Path{pathOf(el("interfaces"), el("interface"), el("target", "target", "Remote"), el("module"), el("event-log"))},
			[]string{"event-log:swp2"}},
		"event-log by module": {nil,
			[]*gpb.Path{pathOf(el("interfaces"), el("interface"), el("target"), el("module", "module", "0"), el("event-log"))},
			[]string{"event-log:swp1"}},
		"firmware for an interface list, wildcard module": {nil,
			[]*gpb.Path{pathOf(el("interfaces"), el("interface", "name", "swp1,swp2"), el("target"), el("module", "module", "*"), el("firmware"))},
			[]string{"firmware:swp1", "firmware:swp2"}},
		"keys in the prefix": {pathOf(el("interfaces"), el("interface", "name", "swp1")),
			[]*gpb.Path{{Elem: []*gpb.PathElem{el("target"), el("module"), el("event-log")}}},
			[]string{"event-log:swp1"}},
		"two paths": {nil, []*gpb.Path{eventLogPath, firmwarePath},
			[]string{"event-log:swp1", "event-log:swp2", "firmware:swp1", "firmware:swp2"}},
	} {
		resp, err := srv.Get(context.Background(), &gpb.GetRequest{Prefix: tc.prefix, Path: tc.paths})
		if err != nil {
			t.Fatalf("%s: Get: %v", name, err)
		}
		if got := summarize(resp.GetNotification()); !slices.Equal(got, tc.want) {
			t.Errorf("%s:\n got  %v\n want %v", name, got, tc.want)
		}
	}
}

func TestGetRejectsUnknownPath(t *testing.T) {
	_, err := New(selectorStore(), nil).Get(context.Background(), &gpb.GetRequest{
		Path: []*gpb.Path{pathOf(el("interfaces"), el("counters"))},
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("Get with unknown element: got %v, want InvalidArgument", err)
	}
}

// dialSelector serves srv over an in-memory gRPC connection.
func dialSelector(t *testing.T, srv *Server) gpb.GNMIClient {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	gpb.RegisterGNMIServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return gpb.NewGNMIClient(conn)
}

// subscribeUntilSync sends sub and collects updates up to the first sync.
func subscribeUntilSync(t *testing.T, client gpb.GNMIClient, sub *gpb.SubscriptionList) ([]*gpb.Notification, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := client.Subscribe(ctx)
	if err != nil {
		return nil, err
	}
	if err := stream.Send(&gpb.SubscribeRequest{Request: &gpb.SubscribeRequest_Subscribe{Subscribe: sub}}); err != nil {
		return nil, err
	}
	var notifs []*gpb.Notification
	for {
		resp, err := stream.Recv()
		if err != nil {
			return notifs, err
		}
		if resp.GetSyncResponse() {
			return notifs, nil
		}
		notifs = append(notifs, resp.GetUpdate())
	}
}

func TestSubscribeHonoursPaths(t *testing.T) {
	client := dialSelector(t, New(selectorStore(), nil))
	for name, tc := range map[string]struct {
		sub  *gpb.SubscriptionList
		want []string
	}{
		"ONCE, firmware path": {
			&gpb.SubscriptionList{Mode: gpb.SubscriptionList_ONCE, Subscription: []*gpb.Subscription{{Path: firmwarePath}}},
			[]string{"firmware:swp1", "firmware:swp2"},
		},
		"STREAM, event-log path": {
			&gpb.SubscriptionList{Mode: gpb.SubscriptionList_STREAM, Subscription: []*gpb.Subscription{
				{Path: eventLogPath, Mode: gpb.SubscriptionMode_SAMPLE, SampleInterval: uint64(time.Hour)},
			}},
			[]string{"event-log:swp1", "event-log:swp2"},
		},
		"STREAM, telemetry path with origin in the prefix": {
			&gpb.SubscriptionList{
				Mode:   gpb.SubscriptionList_STREAM,
				Prefix: &gpb.Path{Origin: origin},
				Subscription: []*gpb.Subscription{{
					Path: &gpb.Path{Elem: telemetryPath.Elem}, Mode: gpb.SubscriptionMode_SAMPLE, SampleInterval: uint64(time.Hour),
				}},
			},
			[]string{"telemetry:swp1", "telemetry:swp2", "telemetry:swp3"},
		},
		"ONCE, no subscriptions: everything (as the e2e suite subscribes)": {
			&gpb.SubscriptionList{Mode: gpb.SubscriptionList_ONCE},
			everything,
		},
	} {
		notifs, err := subscribeUntilSync(t, client, tc.sub)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := summarize(notifs); !slices.Equal(got, tc.want) {
			t.Errorf("%s:\n got  %v\n want %v", name, got, tc.want)
		}
	}
}

func TestSubscribeRejectsUnknownPath(t *testing.T) {
	client := dialSelector(t, New(selectorStore(), nil))
	_, err := subscribeUntilSync(t, client, &gpb.SubscriptionList{
		Mode:         gpb.SubscriptionList_ONCE,
		Subscription: []*gpb.Subscription{{Path: pathOf(el("interfaces"), el("bogus"))}},
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("Subscribe with unknown element: got %v, want InvalidArgument", err)
	}
}
