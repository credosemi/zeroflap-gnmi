package gnmiserver

import (
	"context"
	"strconv"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/credosemi/zf-gnmi/internal/model"
	"github.com/credosemi/zf-gnmi/internal/store"
)

type fakeClearer struct {
	runRoutineOp    model.OpKind
	runRoutineScope model.OpScope
	called          bool
	got             model.ClearScope
	n               int
	err             error
	elClear         *model.EventScope
	elSync          *model.EventScope
	elClearN        int
	elSyncN         int
	elClearEr       error
	elSyncErr       error
	maskScope       *model.ClearScope
	maskEnabled     bool
	maskN           int
	cmisRead        *model.CMISAccess
	cmisWrite       *model.CMISAccess
	cmisData        []byte
	esdIface        string
	esd             model.ESDResult

	fwOp    model.OpKind
	fwScope model.OpScope
	fwReq   model.FirmwareRequest
	fwErr   error

	startOp    model.OpKind
	startScope *model.OpScope
	startID    int64
	startN     int
	startErr   error
	statesFor  *model.OpScope
	states     []model.LinkState

	setModeIface  string
	setModeMode   model.OperationMode
	setModeIfaces []string
	asdIfaces     []string
	asdValue      model.AutoShutdown
	cancelID      int64
	cancelOK      bool
	jobs          []model.Job

	schedules       []model.ScheduleInfo
	stateDump       model.StateDump
	setSchedName    string
	setSchedEnabled bool
	setSchedOK      bool
}

func (f *fakeClearer) Clear(_ context.Context, scope model.ClearScope) (int, error) {
	f.called = true
	f.got = scope
	return f.n, f.err
}

func (f *fakeClearer) ClearEventLogs(_ context.Context, scope model.EventScope) (int, error) {
	f.elClear = &scope
	return f.elClearN, f.elClearEr
}

func (f *fakeClearer) SetRatingMask(_ context.Context, scope model.ClearScope, enabled bool) (int, error) {
	f.maskScope, f.maskEnabled = &scope, enabled
	return f.maskN, nil
}

func (f *fakeClearer) ReadCMIS(_ context.Context, a model.CMISAccess) ([]byte, error) {
	f.cmisRead = &a
	return f.cmisData, nil
}

func (f *fakeClearer) WriteCMIS(_ context.Context, a model.CMISAccess) error {
	f.cmisWrite = &a
	return nil
}

func (f *fakeClearer) ESDDiagnostic(_ context.Context, iface string) (model.ESDResult, error) {
	f.esdIface = iface
	return f.esd, nil
}

func (f *fakeClearer) SyncEventLogTime(_ context.Context, scope model.EventScope) (int, error) {
	f.elSync = &scope
	return f.elSyncN, f.elSyncErr
}

func (f *fakeClearer) StartOp(_ context.Context, op model.OpKind, scope model.OpScope) (int64, int, error) {
	f.startOp = op
	f.startScope = &scope
	return f.startID, f.startN, f.startErr
}

func (f *fakeClearer) StartFirmware(_ context.Context, op model.OpKind, scope model.OpScope, req model.FirmwareRequest) (int64, int, error) {
	f.fwOp, f.fwScope, f.fwReq = op, scope, req
	return 11, 1, f.fwErr
}

func (f *fakeClearer) RunRoutine(_ context.Context, op model.OpKind, scope model.OpScope) (int64, int, error) {
	f.runRoutineOp, f.runRoutineScope = op, scope
	return 7, 8, nil
}

func (f *fakeClearer) LinkStates(scope model.OpScope) []model.LinkState {
	f.statesFor = &scope
	return f.states
}

func (f *fakeClearer) SetModes(ifaces []string, mode model.OperationMode) (int64, int) {
	f.setModeIfaces = ifaces
	f.setModeMode = mode
	if len(ifaces) == 1 {
		f.setModeIface = ifaces[0]
	}
	return 77, len(ifaces)
}

func (f *fakeClearer) SetAutoShutdown(ifaces []string, v model.AutoShutdown) (int64, int) {
	f.asdIfaces, f.asdValue = ifaces, v
	return 78, len(ifaces)
}

func (f *fakeClearer) CancelJob(id int64) bool {
	f.cancelID = id
	return f.cancelOK
}

func (f *fakeClearer) Jobs() []model.Job {
	return f.jobs
}

func (f *fakeClearer) Schedules() []model.ScheduleInfo {
	return f.schedules
}

func (f *fakeClearer) SetSchedule(name string, enabled bool) bool {
	f.setSchedName = name
	f.setSchedEnabled = enabled
	return f.setSchedOK
}

func (f *fakeClearer) StateDump() model.StateDump {
	return f.stateDump
}

func clearReq(iface, side string) *gpb.SetRequest {
	elem := []*gpb.PathElem{{Name: "telemetry"}, {Name: "interfaces"}}
	if iface != "" {
		elem = append(elem, &gpb.PathElem{Name: "interface", Key: map[string]string{"name": iface}})
	}
	if side != "" {
		elem = append(elem, &gpb.PathElem{Name: "side", Key: map[string]string{"side": side}})
	}
	elem = append(elem, &gpb.PathElem{Name: "telemetry"}, &gpb.PathElem{Name: "clear-counters"})
	return &gpb.SetRequest{Update: []*gpb.Update{{Path: &gpb.Path{Origin: origin, Elem: elem}}}}
}

func TestSetClearCounters(t *testing.T) {
	fc := &fakeClearer{n: 4}
	s := New(store.New(), fc)
	if _, err := s.Set(context.Background(), clearReq("swp2", "media")); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if !fc.called {
		t.Fatal("clearer was not invoked")
	}
	if fc.got.Interface != "swp2" || fc.got.Side != "media" {
		t.Errorf("scope = %+v, want interface swp2 side media", fc.got)
	}
}

// eventReq builds a Set request whose path ends in event-log/<action>, scoped by
// an optional interface and target.
func eventReq(action string, iface, target string) *gpb.SetRequest {
	elem := []*gpb.PathElem{{Name: "interfaces"}}
	if iface != "" {
		elem = append(elem, &gpb.PathElem{Name: "interface", Key: map[string]string{"name": iface}})
	}
	if target != "" {
		elem = append(elem, &gpb.PathElem{Name: "target", Key: map[string]string{"target": target}})
	}
	elem = append(elem, &gpb.PathElem{Name: "event-log"}, &gpb.PathElem{Name: action})
	return &gpb.SetRequest{Update: []*gpb.Update{{Path: &gpb.Path{Origin: origin, Elem: elem}}}}
}

func TestSetClearEventLogs(t *testing.T) {
	fc := &fakeClearer{startID: 7, startN: 3}
	s := New(store.New(), fc)
	resp, err := s.Set(context.Background(), eventReq("clear", "swp2", "remote"))
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	if fc.startScope == nil {
		t.Fatal("StartOp was not invoked")
	}
	if fc.startOp != model.OpClearEventLogs {
		t.Errorf("op = %q, want %q", fc.startOp, model.OpClearEventLogs)
	}
	if fc.startScope.Interface != "swp2" || fc.startScope.Target != "remote" {
		t.Errorf("scope = %+v, want interface swp2 target remote", *fc.startScope)
	}
	if id, n, ok := setRespJobCount(resp); !ok || id != 7 || n != 3 {
		t.Errorf("response job = id %d links %d ok=%v, want id 7 links 3 true", id, n, ok)
	}
}

// setRespJobCount extracts the job[id=..][links=..] values encoded on a
// SetResponse result path.
func setRespJobCount(resp *gpb.SetResponse) (id int64, links int, ok bool) {
	for _, r := range resp.GetResponse() {
		for _, e := range r.GetPath().GetElem() {
			if e.GetName() == "job" {
				id, _ = strconv.ParseInt(e.GetKey()["id"], 10, 64)
				links, _ = strconv.Atoi(e.GetKey()["links"])
				return id, links, true
			}
		}
	}
	return 0, 0, false
}

// Event logs are per module: an event-log action naming a dport is rejected,
// and a module key narrows it.
func TestSetEventLogActionsAreModuleKeyed(t *testing.T) {
	fc := &fakeClearer{elSyncN: 1}
	s := New(store.New(), fc)
	withDport := &gpb.SetRequest{Update: []*gpb.Update{{Path: &gpb.Path{Origin: origin, Elem: []*gpb.PathElem{
		{Name: "interfaces"}, {Name: "interface", Key: map[string]string{"name": "swp1"}},
		{Name: "target", Key: map[string]string{"target": "remote"}},
		{Name: "dport", Key: map[string]string{"id": "1"}},
		{Name: "event-log"}, {Name: "sync-time"},
	}}}}}
	if _, err := s.Set(context.Background(), withDport); status.Code(err) != codes.InvalidArgument {
		t.Errorf("sync-time with a dport: err = %v, want InvalidArgument", err)
	}
	withModule := &gpb.SetRequest{Update: []*gpb.Update{{Path: &gpb.Path{Origin: origin, Elem: []*gpb.PathElem{
		{Name: "interfaces"}, {Name: "interface", Key: map[string]string{"name": "swp1"}},
		{Name: "target", Key: map[string]string{"target": "remote"}},
		{Name: "module", Key: map[string]string{"module": "1"}},
		{Name: "event-log"}, {Name: "sync-time"},
	}}}}}
	if _, err := s.Set(context.Background(), withModule); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if fc.elSync == nil || fc.elSync.Module == nil || *fc.elSync.Module != 1 || fc.elSync.Target != "remote" {
		t.Errorf("scope = %+v, want remote module 1", fc.elSync)
	}
}

func TestSetSyncEventLogTime(t *testing.T) {
	fc := &fakeClearer{elSyncN: 6}
	s := New(store.New(), fc)
	if _, err := s.Set(context.Background(), eventReq("sync-time", "", "")); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if fc.elSync == nil {
		t.Fatal("SyncEventLogTime was not invoked")
	}
	if fc.elSync.Interface != "" || fc.elSync.Target != "" {
		t.Errorf("scope = %+v, want wide (all)", *fc.elSync)
	}
}

func TestSetRatingMask(t *testing.T) {
	fc := &fakeClearer{maskN: 2}
	s := New(store.New(), fc)
	req := &gpb.SetRequest{Update: []*gpb.Update{{
		Path: &gpb.Path{Origin: origin, Elem: []*gpb.PathElem{
			{Name: "interfaces"},
			{Name: "interface", Key: map[string]string{"name": "swp3"}},
			{Name: "target", Key: map[string]string{"target": "Remote"}},
			{Name: "module", Key: map[string]string{"module": "1"}},
			{Name: "dport", Key: map[string]string{"id": "3"}},
			{Name: "rating-score-mask"},
		}},
		Val: &gpb.TypedValue{Value: &gpb.TypedValue_BoolVal{BoolVal: true}},
	}}}
	resp, err := s.Set(context.Background(), req)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	if fc.maskScope == nil || !fc.maskEnabled {
		t.Fatalf("SetRatingMask not invoked enabled: scope=%v enabled=%v", fc.maskScope, fc.maskEnabled)
	}
	if sc := *fc.maskScope; sc.Interface != "swp3" || sc.Module == nil || *sc.Module != 1 || sc.Dport == nil ||
		*sc.Dport != 3 || sc.Target != "remote" {
		t.Errorf("scope = %+v, want swp3 remote module 1 dport 3", sc)
	}
	if got := resp.GetResponse()[0].GetPath().GetElem()[0].GetKey()["count"]; got != "2" {
		t.Errorf("links count = %q, want 2", got)
	}
}

func TestSetFirmwareRun(t *testing.T) {
	fc := &fakeClearer{}
	s := New(store.New(), fc)
	req := &gpb.SetRequest{Update: []*gpb.Update{{
		Path: &gpb.Path{Origin: origin, Elem: []*gpb.PathElem{{Name: "firmware"}, {Name: "run"}}},
		Val:  &gpb.TypedValue{Value: &gpb.TypedValue_BoolVal{BoolVal: true}},
	}}}
	if _, err := s.Set(context.Background(), req); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if fc.runRoutineOp != model.OpFirmware {
		t.Errorf("routine = %q, want %q", fc.runRoutineOp, model.OpFirmware)
	}
}

func cmisPath(target string, keys map[string]string) *gpb.Path {
	return &gpb.Path{Origin: origin, Elem: []*gpb.PathElem{
		{Name: "interfaces"},
		{Name: "interface", Key: map[string]string{"name": "swp5"}},
		{Name: "target", Key: map[string]string{"target": target}},
		{Name: "module", Key: map[string]string{"module": "1"}},
		{Name: "cmis", Key: keys},
	}}
}

func TestGetCMIS(t *testing.T) {
	fc := &fakeClearer{cmisData: []byte{0x18, 0xAB}}
	s := New(store.New(), fc)
	resp, err := s.Get(context.Background(), &gpb.GetRequest{Path: []*gpb.Path{
		cmisPath("remote", map[string]string{"page": "0x9f", "address": "130", "length": "2"}),
	}})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	a := fc.cmisRead
	if a == nil || a.Interface != "swp5" || !a.Remote || a.Module != 1 || a.Page != 0x9f || a.Address != 130 || a.Length != 2 {
		t.Fatalf("access = %+v", a)
	}
	var data string
	for _, u := range resp.GetNotification()[0].GetUpdate() {
		if u.GetPath().GetElem()[0].GetName() == "data" {
			data = u.GetVal().GetStringVal()
		}
	}
	if data != "18AB" {
		t.Errorf("data = %q, want 18AB", data)
	}
}

// CMIS is per module: a dport key is rejected.
func TestGetCMISRejectsDport(t *testing.T) {
	s := New(store.New(), &fakeClearer{})
	_, err := s.Get(context.Background(), &gpb.GetRequest{Path: []*gpb.Path{{Origin: origin, Elem: []*gpb.PathElem{
		{Name: "interfaces"}, {Name: "interface", Key: map[string]string{"name": "swp5"}},
		{Name: "target", Key: map[string]string{"target": "remote"}},
		{Name: "dport", Key: map[string]string{"id": "1"}},
		{Name: "cmis", Key: map[string]string{"page": "0", "address": "0", "length": "1"}},
	}}}})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("err = %v, want InvalidArgument", err)
	}
}

func TestGetCMISRejectsBadAccess(t *testing.T) {
	s := New(store.New(), &fakeClearer{})
	// Upper page with a lower-memory address, as the scripts reject.
	_, err := s.Get(context.Background(), &gpb.GetRequest{Path: []*gpb.Path{
		cmisPath("local", map[string]string{"page": "1", "address": "0", "length": "4"}),
	}})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("err = %v, want InvalidArgument", err)
	}
}

func TestSetCMISWrite(t *testing.T) {
	fc := &fakeClearer{}
	s := New(store.New(), fc)
	req := &gpb.SetRequest{Update: []*gpb.Update{{
		Path: cmisPath("local", map[string]string{"page": "0", "address": "126"}),
		Val:  &gpb.TypedValue{Value: &gpb.TypedValue_StringVal{StringVal: "00 9F"}},
	}}}
	if _, err := s.Set(context.Background(), req); err != nil {
		t.Fatalf("Set: %v", err)
	}
	a := fc.cmisWrite
	if a == nil || a.Remote || a.Address != 126 || a.Length != 2 || a.Data[1] != 0x9f {
		t.Fatalf("write = %+v", a)
	}
}

func TestGetESD(t *testing.T) {
	fc := &fakeClearer{esd: model.ESDResult{TelemetryVersion: 2, Status: 1, Host: make([]byte, 8), Media: make([]byte, 8)}}
	s := New(store.New(), fc)
	resp, err := s.Get(context.Background(), &gpb.GetRequest{Path: []*gpb.Path{{Origin: origin, Elem: []*gpb.PathElem{
		{Name: "interfaces"}, {Name: "interface", Key: map[string]string{"name": "swp5"}}, {Name: "esd-diagnostic"},
	}}}})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if fc.esdIface != "swp5" {
		t.Errorf("interface = %q, want swp5", fc.esdIface)
	}
	if n := len(resp.GetNotification()[0].GetUpdate()); n != 4 {
		t.Errorf("leaves = %d, want 4 (no rx lanes given)", n)
	}
}

func TestSetUnimplementedWithoutClearer(t *testing.T) {
	s := New(store.New(), nil)
	_, err := s.Set(context.Background(), clearReq("", ""))
	if status.Code(err) != codes.Unimplemented {
		t.Fatalf("err = %v, want Unimplemented", err)
	}
}

func TestSetRejectsNonClearPath(t *testing.T) {
	s := New(store.New(), &fakeClearer{})
	req := &gpb.SetRequest{Update: []*gpb.Update{{
		Path: &gpb.Path{Elem: []*gpb.PathElem{{Name: "interface", Key: map[string]string{"name": "swp1"}}, {Name: "state"}}},
	}}}
	_, err := s.Set(context.Background(), req)
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("err = %v, want InvalidArgument", err)
	}
}

func modeReq(iface, mode string) *gpb.SetRequest {
	return &gpb.SetRequest{Update: []*gpb.Update{{
		Path: &gpb.Path{Origin: origin, Elem: []*gpb.PathElem{
			{Name: "interfaces"},
			{Name: "interface", Key: map[string]string{"name": iface}},
			{Name: "operation-mode"},
		}},
		Val: &gpb.TypedValue{Value: &gpb.TypedValue_StringVal{StringVal: mode}},
	}}}
}

func TestSetOperationMode(t *testing.T) {
	fc := &fakeClearer{}
	s := New(store.New(), fc)
	resp, err := s.Set(context.Background(), modeReq("swp3", "down"))
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	if fc.setModeIface != "swp3" || fc.setModeMode != model.ModeDown {
		t.Errorf("SetMode(%q, %q), want swp3 down", fc.setModeIface, fc.setModeMode)
	}
	// The response carries the job so the client can follow it to completion.
	var job map[string]string
	for _, r := range resp.GetResponse() {
		for _, e := range r.GetPath().GetElem() {
			if e.GetName() == "job" {
				job = e.GetKey()
			}
		}
	}
	if job["id"] != "77" || job["links"] != "1" {
		t.Errorf("response job keys = %v, want id=77 links=1", job)
	}
}

func TestSetOperationModeRejectsUnknown(t *testing.T) {
	s := New(store.New(), &fakeClearer{})
	_, err := s.Set(context.Background(), modeReq("swp3", "bogus"))
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("err = %v, want InvalidArgument", err)
	}
}

func TestSetOperationModeInterfaceList(t *testing.T) {
	fc := &fakeClearer{}
	s := New(store.New(), fc)
	if _, err := s.Set(context.Background(), modeReq("swp1,swp2,swp3", "down")); err != nil {
		t.Fatalf("Set: %v", err)
	}
	want := []string{"swp1", "swp2", "swp3"}
	if len(fc.setModeIfaces) != len(want) {
		t.Fatalf("SetModes ifaces = %v, want %v", fc.setModeIfaces, want)
	}
	for i, n := range want {
		if fc.setModeIfaces[i] != n {
			t.Errorf("SetModes ifaces[%d] = %q, want %q", i, fc.setModeIfaces[i], n)
		}
	}
	if fc.setModeMode != model.ModeDown {
		t.Errorf("mode = %q, want down", fc.setModeMode)
	}
}

func cancelReq(id int64) *gpb.SetRequest {
	return &gpb.SetRequest{Update: []*gpb.Update{{
		Path: &gpb.Path{Origin: origin, Elem: []*gpb.PathElem{
			{Name: "jobs"},
			{Name: "job", Key: map[string]string{"id": strconv.FormatInt(id, 10)}},
			{Name: "cancel"},
		}},
		Val: &gpb.TypedValue{Value: &gpb.TypedValue_StringVal{StringVal: "cancel"}},
	}}}
}

func TestSetCancelJob(t *testing.T) {
	fc := &fakeClearer{cancelOK: true}
	s := New(store.New(), fc)
	if _, err := s.Set(context.Background(), cancelReq(7)); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if fc.cancelID != 7 {
		t.Errorf("CancelJob(%d), want 7", fc.cancelID)
	}
}

func TestSetCancelJobNotRunning(t *testing.T) {
	fc := &fakeClearer{cancelOK: false}
	s := New(store.New(), fc)
	_, err := s.Set(context.Background(), cancelReq(9))
	if status.Code(err) != codes.NotFound {
		t.Fatalf("err = %v, want NotFound", err)
	}
}

func scheduleReq(name string, enabled bool) *gpb.SetRequest {
	return &gpb.SetRequest{Update: []*gpb.Update{{
		Path: &gpb.Path{Origin: origin, Elem: []*gpb.PathElem{
			{Name: "schedules"},
			{Name: "schedule", Key: map[string]string{"name": name}},
			{Name: "enabled"},
		}},
		Val: &gpb.TypedValue{Value: &gpb.TypedValue_BoolVal{BoolVal: enabled}},
	}}}
}

func TestSetSchedule(t *testing.T) {
	fc := &fakeClearer{setSchedOK: true}
	s := New(store.New(), fc)
	if _, err := s.Set(context.Background(), scheduleReq("event-log", false)); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if fc.setSchedName != "event-log" || fc.setSchedEnabled != false {
		t.Errorf("SetSchedule(%q, %v), want (event-log, false)", fc.setSchedName, fc.setSchedEnabled)
	}
}

func TestSetScheduleUnknown(t *testing.T) {
	fc := &fakeClearer{setSchedOK: false}
	s := New(store.New(), fc)
	_, err := s.Set(context.Background(), scheduleReq("nope", true))
	if status.Code(err) != codes.NotFound {
		t.Fatalf("err = %v, want NotFound", err)
	}
}

func TestGetSchedules(t *testing.T) {
	fc := &fakeClearer{schedules: []model.ScheduleInfo{
		{Name: "telemetry", Interval: 15 * time.Second, Enabled: true},
		{Name: "event-log", Interval: 10 * time.Minute, Enabled: false},
	}}
	s := New(store.New(), fc)
	resp, err := s.Get(context.Background(), &gpb.GetRequest{
		Path: []*gpb.Path{{Elem: []*gpb.PathElem{{Name: "schedules"}}}},
	})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got := len(resp.GetNotification()); got != 2 {
		t.Fatalf("notifications = %d, want 2", got)
	}
}

func TestGetJobs(t *testing.T) {
	fc := &fakeClearer{jobs: []model.Job{
		{ID: 2, Kind: model.OpClearEventLogs, Scope: "swp1 dport0", State: model.OpCompleted, Counts: model.JobCounts{Succeeded: 4}},
		{ID: 1, Kind: model.OpTelemetry, Scope: "all", State: model.OpRunning, Counts: model.JobCounts{Active: 16}},
	}}
	s := New(store.New(), fc)
	resp, err := s.Get(context.Background(), &gpb.GetRequest{
		Path: []*gpb.Path{{Elem: []*gpb.PathElem{{Name: "jobs"}}}},
	})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got := len(resp.GetNotification()); got != 2 {
		t.Fatalf("notifications = %d, want 2", got)
	}
	// Each job notification is keyed by its id under a job element.
	ids := map[string]bool{}
	for _, n := range resp.GetNotification() {
		for _, e := range n.GetPrefix().GetElem() {
			if e.Name == "job" {
				ids[e.Key["id"]] = true
			}
		}
	}
	if !ids["1"] || !ids["2"] {
		t.Errorf("job ids = %v, want 1 and 2", ids)
	}
}

// TestGetJobsPerInterface confirms per-interface results are sent only for a
// single-job read, never in the job list.
func TestGetJobsPerInterface(t *testing.T) {
	fc := &fakeClearer{jobs: []model.Job{{
		ID: 7, Kind: model.OpClearCounters, Scope: "all", State: model.OpCompleted,
		Counts: model.JobCounts{Succeeded: 8, Blocked: 8},
		PerInterface: map[string]model.InterfaceResult{
			"swp1": {Planned: 8, Blocked: 8, LastReason: "interface mode down blocks user jobs"},
			"swp2": {Planned: 8, Succeeded: 8},
		},
	}}}
	s := New(store.New(), fc)

	ifaceLeaves := func(req *gpb.GetRequest) map[string]map[string]*gpb.TypedValue {
		t.Helper()
		resp, err := s.Get(context.Background(), req)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		out := map[string]map[string]*gpb.TypedValue{}
		for _, n := range resp.GetNotification() {
			for _, u := range n.GetUpdate() {
				elems := u.GetPath().GetElem()
				if len(elems) == 3 && elems[1].Name == "interface" {
					name := elems[1].Key["name"]
					if out[name] == nil {
						out[name] = map[string]*gpb.TypedValue{}
					}
					out[name][elems[2].Name] = u.GetVal()
				}
			}
		}
		return out
	}

	list := ifaceLeaves(&gpb.GetRequest{Path: []*gpb.Path{{Elem: []*gpb.PathElem{{Name: "jobs"}}}}})
	if len(list) != 0 {
		t.Errorf("job list carried per-interface leaves: %v", list)
	}

	one := ifaceLeaves(&gpb.GetRequest{Path: []*gpb.Path{{Elem: []*gpb.PathElem{
		{Name: "jobs"}, {Name: "job", Key: map[string]string{"id": "7"}},
	}}}})
	if got := one["swp1"]["blocked"].GetIntVal(); got != 8 {
		t.Errorf("swp1 blocked = %d, want 8", got)
	}
	if got := one["swp1"]["last-reason"].GetStringVal(); got != "interface mode down blocks user jobs" {
		t.Errorf("swp1 last-reason = %q", got)
	}
	if got := one["swp2"]["succeeded"].GetIntVal(); got != 8 {
		t.Errorf("swp2 succeeded = %d, want 8", got)
	}
	if _, ok := one["swp2"]["last-reason"]; ok {
		t.Error("swp2 has a last-reason leaf but no reason was recorded")
	}
}
