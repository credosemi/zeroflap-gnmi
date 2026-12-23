package gnmiserver

import (
	"sort"
	"strings"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"

	"github.com/credosemi/zf-gnmi/internal/model"
	"github.com/credosemi/zf-gnmi/internal/store"
)

func f64(v float64) *float64 { return &v }
func pi64(v int64) *int64    { return &v }

// leafCounts tallies how many updates carry each top-level leaf name.
func leafCounts(n *gpb.Notification) map[string]int {
	out := map[string]int{}
	for _, u := range n.Update {
		out[u.Path.Elem[0].Name]++
	}
	return out
}

// prefixShape renders a notification prefix as "name[k=v]/..." for comparison.
func prefixShape(n *gpb.Notification) string {
	var parts []string
	for _, e := range n.GetPrefix().GetElem() {
		p := e.GetName()
		keys := make([]string, 0, len(e.GetKey()))
		for k := range e.GetKey() {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			p += "[" + k + "=" + e.GetKey()[k] + "]"
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, "/")
}

// TestNotificationPrefixShapes pins the schema revision 2 prefixes:
// interfaces/interface/target/module, then dport/side/telemetry, event-log/entry
// or firmware, with target and side lowercased.
func TestNotificationPrefixShapes(t *testing.T) {
	ts := time.Unix(0, 0)
	for name, tc := range map[string]struct {
		n    *gpb.Notification
		want string
	}{
		"telemetry": {notificationFor(model.Sample{Interface: "swp3", Dport: 2, Module: 1, Side: "Media", Target: "Remote"}, ts),
			"interfaces/interface[name=swp3]/target[target=remote]/module[module=1]/dport[id=2]/side[side=media]/telemetry"},
		"placeholder": {notificationFor(model.Sample{Interface: "swp4", Target: "Local", Status: "absent"}, ts),
			"interfaces/interface[name=swp4]/target[target=local]/module[module=0]/dport[id=0]/side[side=]/telemetry"},
		"event-log": {eventNotificationFor(model.EventLogEntry{Interface: "swp3", Target: "Remote", Module: 1, UID: 42}, ts),
			"interfaces/interface[name=swp3]/target[target=remote]/module[module=1]/event-log/entry[uid=42]"},
		"firmware": {firmwareNotificationFor(model.FirmwareSample{Interface: "swp3", Target: "Local"}, ts),
			"interfaces/interface[name=swp3]/target[target=local]/module[module=0]/firmware"},
	} {
		if got := prefixShape(tc.n); got != tc.want {
			t.Errorf("%s prefix:\n got  %s\n want %s", name, got, tc.want)
		}
	}
}

// TestLinkStateCountsAreInts: the three inventory counts are int_val, not
// strings (schema revision 2), and telemetry-version is the version's name.
func TestLinkStateCountsAreInts(t *testing.T) {
	n := linkStateNotifications([]model.LinkState{{
		Interface: "swp1",
		Inventory: model.ModuleInventory{Probed: true, Present: true, IsCredo: true, RemoteCount: 2, DportsPerModule: 2,
			TelemetryVersion: 2, EventLogRevision: 2, VersionsKnown: true},
	}})
	if len(n) != 1 {
		t.Fatalf("got %d notifications, want 1", len(n))
	}
	seen := map[string]bool{}
	for _, u := range n[0].GetUpdate() {
		name := u.GetPath().GetElem()[0].GetName()
		switch name {
		case "remote-count", "dports-per-module", "event-log-revision":
			seen[name] = true
			if _, ok := u.GetVal().GetValue().(*gpb.TypedValue_IntVal); !ok || u.GetVal().GetIntVal() != 2 {
				t.Errorf("%s = %v, want int_val 2", name, u.GetVal())
			}
		case "telemetry-version":
			seen[name] = true
			if got := u.GetVal().GetStringVal(); got != "1.0" {
				t.Errorf("%s = %v, want string_val \"1.0\"", name, u.GetVal())
			}
		}
	}
	if len(seen) != 4 {
		t.Errorf("count leaves seen = %v, want all four", seen)
	}
}

// A Credo module whose versions were never read gets no telemetry-version or
// event-log-revision, rather than "0.9" from the unread zero.
func TestLinkStateVersionsOnlyOnceRead(t *testing.T) {
	n := linkStateNotifications([]model.LinkState{{
		Interface: "swp1",
		Inventory: model.ModuleInventory{Probed: true, Present: true, IsCredo: true},
	}})
	for _, u := range n[0].GetUpdate() {
		if name := u.GetPath().GetElem()[0].GetName(); name == "telemetry-version" || name == "event-log-revision" {
			t.Errorf("%s = %v sent before the versions were read", name, u.GetVal())
		}
	}
}

func TestNotificationLinkDownMinimal(t *testing.T) {
	// LinkStatus false with every optional nil must emit only link-status.
	s := model.Sample{Interface: "swp1", Side: "Media", Target: "Local"}
	names := leafCounts(notificationFor(s, time.Now()))
	if len(names) != 1 || names["link-status"] != 1 {
		t.Errorf("link-down leaves = %v, want only link-status", names)
	}
}

// The telemetry spec version is published with every sample that has one, so a
// consumer can filter by it.
func TestNotificationTelemetryVersion(t *testing.T) {
	s := model.Sample{Interface: "swp1", Side: "Media", Target: "Local"}
	s.Telemetry.TelemetryVersion = 2
	n := notificationFor(s, time.Now())
	for _, u := range n.GetUpdate() {
		if el := u.GetPath().GetElem(); el[len(el)-1].Name == "telemetry-version" {
			if got := u.GetVal().GetStringVal(); got != "1.0" {
				t.Errorf("telemetry-version = %q, want \"1.0\"", got)
			}
			return
		}
	}
	t.Error("no telemetry-version leaf")
}

func TestNotificationSkipsNilOptionals(t *testing.T) {
	s := model.Sample{Interface: "swp1", Side: "Host", Target: "Local"}
	s.Telemetry.LinkStatus = true
	s.Telemetry.SNR = f64(25)
	names := leafCounts(notificationFor(s, time.Now()))
	for _, absent := range []string{"optical-rx-power-min", "mpi", "voltage", "rating-score"} {
		if names[absent] != 0 {
			t.Errorf("leaf %q should be absent when its value is nil", absent)
		}
	}
	if names["snr"] != 1 {
		t.Error("snr leaf should be present")
	}
}

func TestNotificationKeyedArrays(t *testing.T) {
	s := model.Sample{Interface: "swp1", Side: "Media", Target: "Local"}
	s.Telemetry.LinkStatus = true
	s.Telemetry.EyeHeight = []int64{1, 2, 3}
	s.Telemetry.FecHistogram = make([]int64, 16)
	names := leafCounts(notificationFor(s, time.Now()))
	if names["eye-height"] != 3 {
		t.Errorf("eye-height leaves = %d, want 3", names["eye-height"])
	}
	if names["fec-histogram"] != 16 {
		t.Errorf("fec-histogram leaves = %d, want 16", names["fec-histogram"])
	}
}

func TestNotificationFecBinMax(t *testing.T) {
	s := model.Sample{Interface: "swp1", Side: "Media", Target: "Local"}
	s.Telemetry.LinkStatus = true
	s.Telemetry.PostFecErrors = pi64(5) // saturates fec-bin-max to 16
	var val int64 = -1
	for _, u := range notificationFor(s, time.Now()).Update {
		if u.Path.Elem[0].Name == "fec-bin-max" {
			val = u.Val.GetIntVal()
		}
	}
	if val != 16 {
		t.Errorf("fec-bin-max = %d, want 16", val)
	}
}

func TestClearScopeFromPath(t *testing.T) {
	elem := func(name string, kv ...string) *gpb.PathElem {
		key := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			key[kv[i]] = kv[i+1]
		}
		if len(key) == 0 {
			key = nil
		}
		return &gpb.PathElem{Name: name, Key: key}
	}

	t.Run("full scope from prefix and path", func(t *testing.T) {
		prefix := &gpb.Path{Elem: []*gpb.PathElem{
			elem("interfaces"),
			elem("interface", "name", "swp3"), elem("target", "target", "Remote"), elem("module", "module", "1"),
		}}
		path := &gpb.Path{Elem: []*gpb.PathElem{
			elem("dport", "id", "2"), elem("side", "side", "Media"), elem("telemetry"), elem("clear-counters"),
		}}
		got, ok, err := clearScopeFromPath(prefix, path)
		if !ok || err != nil {
			t.Fatalf("ok = %v, err = %v; want a clear-counters match", ok, err)
		}
		if got.Interface != "swp3" || got.Module == nil || *got.Module != 1 || got.Dport == nil || *got.Dport != 2 ||
			got.Side != "media" || got.Target != "remote" {
			t.Errorf("scope = %+v, want interface swp3 target remote module 1 dport 2 side media", got)
		}
	})

	t.Run("non-numeric module is an error", func(t *testing.T) {
		path := &gpb.Path{Elem: []*gpb.PathElem{elem("module", "module", "x"), elem("telemetry"), elem("clear-counters")}}
		if _, ok, err := clearScopeFromPath(nil, path); !ok || err == nil {
			t.Errorf("ok = %v, err = %v; want a match with an error", ok, err)
		}
	})

	t.Run("bare telemetry/clear-counters is a wildcard", func(t *testing.T) {
		path := &gpb.Path{Elem: []*gpb.PathElem{elem("telemetry"), elem("clear-counters")}}
		got, ok, _ := clearScopeFromPath(nil, path)
		if !ok {
			t.Fatal("ok = false, want a clear-counters match")
		}
		if got.Interface != "" || got.Module != nil || got.Dport != nil || got.Side != "" || got.Target != "" {
			t.Errorf("scope = %+v, want the zero (all-links) scope", got)
		}
	})

	t.Run("clear-counters without preceding telemetry is rejected", func(t *testing.T) {
		path := &gpb.Path{Elem: []*gpb.PathElem{elem("interface", "name", "swp1"), elem("clear-counters")}}
		if _, ok, _ := clearScopeFromPath(nil, path); ok {
			t.Error("ok = true, want false when clear-counters is not under telemetry")
		}
	})

	t.Run("no clear-counters element", func(t *testing.T) {
		path := &gpb.Path{Elem: []*gpb.PathElem{elem("interface", "name", "swp1"), elem("state")}}
		if _, ok, _ := clearScopeFromPath(nil, path); ok {
			t.Error("ok = true, want false without a clear-counters element")
		}
	})

	t.Run("comma-separated name populates Interfaces", func(t *testing.T) {
		prefix := &gpb.Path{Elem: []*gpb.PathElem{
			elem("interfaces"), elem("interface", "name", "swp1, swp2 ,swp3"),
		}}
		path := &gpb.Path{Elem: []*gpb.PathElem{elem("telemetry"), elem("clear-counters")}}
		got, ok, _ := clearScopeFromPath(prefix, path)
		if !ok {
			t.Fatal("ok = false, want a clear-counters match")
		}
		if got.Interface != "" {
			t.Errorf("Interface = %q, want empty when a list is given", got.Interface)
		}
		want := []string{"swp1", "swp2", "swp3"}
		if len(got.Interfaces) != len(want) {
			t.Fatalf("Interfaces = %v, want %v", got.Interfaces, want)
		}
		for i, n := range want {
			if got.Interfaces[i] != n {
				t.Errorf("Interfaces[%d] = %q, want %q", i, got.Interfaces[i], n)
			}
		}
	})

	t.Run("single name populates Interface not Interfaces", func(t *testing.T) {
		prefix := &gpb.Path{Elem: []*gpb.PathElem{
			elem("interfaces"), elem("interface", "name", "swp5"),
		}}
		path := &gpb.Path{Elem: []*gpb.PathElem{elem("telemetry"), elem("clear-counters")}}
		got, ok, _ := clearScopeFromPath(prefix, path)
		if !ok {
			t.Fatal("ok = false, want a clear-counters match")
		}
		if got.Interface != "swp5" || len(got.Interfaces) != 0 {
			t.Errorf("scope = %+v, want Interface swp5 and no Interfaces list", got)
		}
	})
}

func TestModeScopeFromPath(t *testing.T) {
	elem := func(name string, kv ...string) *gpb.PathElem {
		key := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			key[kv[i]] = kv[i+1]
		}
		if len(key) == 0 {
			key = nil
		}
		return &gpb.PathElem{Name: name, Key: key}
	}

	t.Run("comma-separated name yields list", func(t *testing.T) {
		path := &gpb.Path{Elem: []*gpb.PathElem{
			elem("interfaces"), elem("interface", "name", "swp1,swp2"), elem("operation-mode"),
		}}
		ifaces, ok := modeScopeFromPath(nil, path)
		if !ok {
			t.Fatal("ok = false, want an operation-mode match")
		}
		want := []string{"swp1", "swp2"}
		if len(ifaces) != len(want) {
			t.Fatalf("ifaces = %v, want %v", ifaces, want)
		}
		for i, n := range want {
			if ifaces[i] != n {
				t.Errorf("ifaces[%d] = %q, want %q", i, ifaces[i], n)
			}
		}
	})
}

func TestLinkStateScopeFromRequest(t *testing.T) {
	elem := func(name string, kv ...string) *gpb.PathElem {
		key := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			key[kv[i]] = kv[i+1]
		}
		if len(key) == 0 {
			key = nil
		}
		return &gpb.PathElem{Name: name, Key: key}
	}

	t.Run("single name populates Interface", func(t *testing.T) {
		req := &gpb.GetRequest{Path: []*gpb.Path{{Elem: []*gpb.PathElem{
			elem("link-state"), elem("interface", "name", "swp5"),
		}}}}
		got, ok := linkStateScopeFromRequest(req)
		if !ok {
			t.Fatal("ok = false, want a link-state match")
		}
		if got.Interface != "swp5" || len(got.Interfaces) != 0 {
			t.Errorf("scope = %+v, want Interface swp5 and no list", got)
		}
	})

	t.Run("comma-separated name populates Interfaces", func(t *testing.T) {
		req := &gpb.GetRequest{Path: []*gpb.Path{{Elem: []*gpb.PathElem{
			elem("link-state"), elem("interface", "name", "swp1,swp2"),
		}}}}
		got, ok := linkStateScopeFromRequest(req)
		if !ok {
			t.Fatal("ok = false, want a link-state match")
		}
		if got.Interface != "" {
			t.Errorf("Interface = %q, want empty when a list is given", got.Interface)
		}
		want := []string{"swp1", "swp2"}
		if len(got.Interfaces) != len(want) {
			t.Fatalf("Interfaces = %v, want %v", got.Interfaces, want)
		}
		for i, n := range want {
			if got.Interfaces[i] != n {
				t.Errorf("Interfaces[%d] = %q, want %q", i, got.Interfaces[i], n)
			}
		}
	})
}

func TestSampleInterval(t *testing.T) {
	def := 10 * time.Second
	cases := []struct {
		name string
		subs []uint64
		want time.Duration
	}{
		{"none defaults", nil, def},
		{"all zero defaults", []uint64{0, 0}, def},
		{"smallest positive wins", []uint64{uint64(5 * time.Second), uint64(2 * time.Second)}, 2 * time.Second},
		{"zero ignored among positives", []uint64{0, uint64(3 * time.Second)}, 3 * time.Second},
	}
	for _, c := range cases {
		sl := &gpb.SubscriptionList{}
		for _, iv := range c.subs {
			sl.Subscription = append(sl.Subscription, &gpb.Subscription{SampleInterval: iv})
		}
		if got := sampleInterval(sl); got != c.want {
			t.Errorf("%s: sampleInterval = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestSampleFilterSuppressesUnchanged(t *testing.T) {
	f := newSampleFilter()
	s := model.Sample{Interface: "swp1", Side: "Media", Target: "Local"}
	s.Telemetry.SNR = f64(20.5)
	s.Telemetry.Temperature = f64(55.0)

	// First send: everything is new, nothing suppressed.
	first := f.keep(notificationFor(s, time.Unix(1, 0)))
	if first == nil {
		t.Fatal("first keep returned nil, want full notification")
	}
	full := len(first.Update)
	if full == 0 {
		t.Fatal("first notification had no updates")
	}

	// Identical values a second time (even with a newer timestamp): fully suppressed.
	if got := f.keep(notificationFor(s, time.Unix(2, 0))); got != nil {
		t.Errorf("unchanged sample not suppressed: %d updates", len(got.Update))
	}

	// One leaf changes: only that leaf is emitted.
	s.Telemetry.SNR = f64(21.0)
	third := f.keep(notificationFor(s, time.Unix(3, 0)))
	if third == nil {
		t.Fatal("changed sample suppressed entirely")
	}
	if len(third.Update) != 1 {
		t.Errorf("changed sample emitted %d updates, want 1", len(third.Update))
	}
	if got := third.Update[0].Path.Elem[0].Name; got != "snr" {
		t.Errorf("changed leaf = %q, want snr", got)
	}
}

// fakeSubStream records the notifications a Subscribe handler sends.
type fakeSubStream struct {
	gpb.GNMI_SubscribeServer
	sent []*gpb.Notification
}

func (s *fakeSubStream) Send(r *gpb.SubscribeResponse) error {
	s.sent = append(s.sent, r.GetUpdate())
	return nil
}

// sentCounts tallies the event-log entries and firmware readings in sent.
func sentCounts(sent []*gpb.Notification) (events, firmware int) {
	for _, n := range sent {
		for _, e := range n.GetPrefix().GetElem() {
			switch e.GetName() {
			case "event-log":
				events++
			case "firmware":
				firmware++
			}
		}
	}
	return events, firmware
}

func TestSendSnapshotFilteredEventsAndFirmware(t *testing.T) {
	st := store.New()
	srv := New(st, nil)
	f := newSampleFilter()
	all, err := selectionFor(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	tick := func() (events, firmware int) {
		t.Helper()
		stream := &fakeSubStream{}
		if err := srv.sendSnapshotFiltered(stream, f, all); err != nil {
			t.Fatal(err)
		}
		return sentCounts(stream.sent)
	}
	e := model.EventLogEntry{Interface: "swp1", Target: "Local", UID: 7}
	fw := model.FirmwareSample{Interface: "swp1", Target: "Local", Serial: "SN1", UpdatedAt: time.Unix(1, 0)}
	st.AppendEvents([]model.EventLogEntry{e})
	st.UpsertFirmware([]model.FirmwareSample{fw})

	if ev, fwn := tick(); ev != 1 || fwn != 1 {
		t.Fatalf("first tick sent %d events, %d firmware; want 1, 1", ev, fwn)
	}
	if ev, fwn := tick(); ev != 0 || fwn != 0 {
		t.Errorf("idle tick sent %d events, %d firmware; want 0, 0", ev, fwn)
	}

	// A new entry and an unchanged firmware re-read: only the entry is sent.
	e2 := e
	e2.UID = 8
	st.AppendEvents([]model.EventLogEntry{e2})
	fw.UpdatedAt = time.Unix(2, 0)
	st.UpsertFirmware([]model.FirmwareSample{fw})
	if ev, fwn := tick(); ev != 1 || fwn != 0 {
		t.Errorf("tick after one new entry sent %d events, %d firmware; want 1, 0", ev, fwn)
	}

	// A wiped log re-read from uid 7 again: the reused uid is sent.
	st.DeleteEvents("swp1", "Local", 0)
	st.AppendEvents([]model.EventLogEntry{e})
	if ev, _ := tick(); ev != 1 {
		t.Errorf("tick after wipe sent %d events, want 1", ev)
	}

	// No filter (ONCE / POLL): everything, every time.
	stream := &fakeSubStream{}
	if err := srv.sendSnapshot(stream, all); err != nil {
		t.Fatal(err)
	}
	if ev, fwn := sentCounts(stream.sent); ev != 1 || fwn != 1 {
		t.Errorf("unfiltered snapshot sent %d events, %d firmware; want 1, 1", ev, fwn)
	}
}

func TestSuppressRedundant(t *testing.T) {
	if suppressRedundant(&gpb.SubscriptionList{}) {
		t.Error("empty list should not request suppress_redundant")
	}
	sl := &gpb.SubscriptionList{Subscription: []*gpb.Subscription{
		{SuppressRedundant: false},
		{SuppressRedundant: true},
	}}
	if !suppressRedundant(sl) {
		t.Error("suppress_redundant on any subscription should enable it")
	}
}

// The flag registers are served per condition as well as raw, so a client reads
// a flag by name. Both states go out: a leaf that merely stopped arriving would
// leave a client holding a flag that has since cleared.
func TestNotificationFlagBitLeaves(t *testing.T) {
	s := model.Sample{Interface: "swp1", Side: "Media", Target: "Local"}
	s.Telemetry.LinkStatus = true
	s.Telemetry.FlagBits = []model.FlagBit{
		{Name: "module_flag_temp_high_alarm", Set: true},
		{Name: "module_flag_vcc_low_warning", Set: false},
	}
	n := notificationFor(s, time.Now())

	got := map[string]bool{}
	for _, u := range n.GetUpdate() {
		el := u.GetPath().GetElem()
		if name := el[len(el)-1].Name; strings.HasPrefix(name, "module-flag-") {
			got[name] = u.GetVal().GetBoolVal()
		}
	}
	want := map[string]bool{"module-flag-temp-high-alarm": true, "module-flag-vcc-low-warning": false}
	if len(got) != len(want) {
		t.Fatalf("flag-bit leaves = %v, want %v", got, want)
	}
	for name, wantSet := range want {
		if gotSet, ok := got[name]; !ok {
			t.Errorf("%s missing", name)
		} else if gotSet != wantSet {
			t.Errorf("%s = %v, want %v", name, gotSet, wantSet)
		}
	}
}

// TestLinkStateOnboardingLeaves: an interface with onboarding status gets the
// onboarding leaves (job as a string, like the other counts of link state);
// an unmanaged one (empty state) gets none.
func TestLinkStateOnboardingLeaves(t *testing.T) {
	at := time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)
	n := linkStateNotifications([]model.LinkState{
		{Interface: "swp1", Dport: -1, Onboarding: model.Onboarding{
			State: model.OnboardFailed, At: at, Serial: "SN1", Reason: "gave up", Job: 4}},
		{Interface: "swp2", Dport: -1},
	})
	if len(n) != 2 {
		t.Fatalf("got %d notifications, want 2", len(n))
	}
	got := map[string]string{}
	for _, u := range n[0].GetUpdate() {
		got[u.GetPath().GetElem()[0].GetName()] = u.GetVal().GetStringVal()
	}
	want := map[string]string{
		"onboarding-state":  "failed",
		"onboarding-at":     "2026-12-11T08:00:00Z",
		"onboarding-serial": "SN1",
		"onboarding-reason": "gave up",
		"onboarding-job":    "4",
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s = %q, want %q", k, got[k], w)
		}
	}
	for name := range leafCounts(n[1]) {
		if strings.HasPrefix(name, "onboarding-") {
			t.Errorf("unmanaged interface sent %s", name)
		}
	}
}
