// Package gnmiserver implements the gNMI service over the collector's in-memory
// store: Capabilities, Get, Subscribe (ONCE, POLL, and STREAM with SAMPLE,
// ON_CHANGE and TARGET_DEFINED subscriptions) and Set for the hardware actions.
// The path tree is schema revision 2 (yang/credo-telemetry.yang):
// interfaces/interface/target/module, with
// telemetry under dport/side and event-log and firmware per module.
package gnmiserver

import (
	"context"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/credosemi/zf-gnmi/internal/fwcache"
	"github.com/credosemi/zf-gnmi/internal/model"
	"github.com/credosemi/zf-gnmi/internal/store"
)

const gnmiVersion = "0.10.0"

// modelVersion is the credo-telemetry schema revision Capabilities advertises.
// 0.2.0 is schema revision 2 (module-keyed event logs and firmware).
const modelVersion = "0.2.0"

// sampleTime is the timestamp a telemetry notification carries: the sample's
// collection time, not the send time, because clients de-duplicate samples on
// it. It falls back to fallback (serve time) when the sample has none.
func sampleTime(s model.Sample, fallback time.Time) time.Time {
	if s.UpdatedAt.IsZero() {
		return fallback
	}
	return s.UpdatedAt
}

// Actioner performs the hardware side-effects exposed through gNMI Set:
// clearing telemetry counters, wiping or time-syncing event logs, and starting
// asynchronous per-link operations whose progress is tracked as link state. The
// collector implements it. A nil Actioner leaves Set unimplemented.
type Actioner interface {
	Clear(ctx context.Context, scope model.ClearScope) (int, error)
	ClearEventLogs(ctx context.Context, scope model.EventScope) (int, error)
	SyncEventLogTime(ctx context.Context, scope model.EventScope) (int, error)
	SetRatingMask(ctx context.Context, scope model.ClearScope, enabled bool) (int, error)
	ReadCMIS(ctx context.Context, a model.CMISAccess) ([]byte, error)
	WriteCMIS(ctx context.Context, a model.CMISAccess) error
	ESDDiagnostic(ctx context.Context, iface string) (model.ESDResult, error)
	StartOp(ctx context.Context, op model.OpKind, scope model.OpScope) (int64, int, error)
	RunRoutine(ctx context.Context, op model.OpKind, scope model.OpScope) (int64, int, error)
	StartFirmware(ctx context.Context, op model.OpKind, scope model.OpScope, req model.FirmwareRequest) (int64, int, error)
	LinkStates(scope model.OpScope) []model.LinkState
	SetModes(ifaces []string, mode model.OperationMode) (id int64, interfaces int)
	SetAutoShutdown(ifaces []string, v model.AutoShutdown) (id int64, interfaces int)
	CancelJob(id int64) bool
	Jobs() []model.Job
	Schedules() []model.ScheduleInfo
	SetSchedule(name string, enabled bool) bool
	StateDump() model.StateDump
}

// Server implements gpb.GNMIServer backed by the telemetry store.
type Server struct {
	gpb.UnimplementedGNMIServer
	store   *store.Store
	act     Actioner
	ports   Ports // nil: no port_id keys are served or accepted
	log     *slog.Logger
	version string // served at credo:/system/version; see SetVersion
	// fwImages is the firmware image cache behind credo:/firmware-images
	// (SetFirmwareImages); nil serves an empty view.
	fwImages *fwcache.Cache

	// stopping is closed by Shutdown so open Subscribe streams end instead of
	// holding grpc.Server.GracefulStop open until their clients leave.
	stopping chan struct{}
	stopOnce sync.Once
}

// New returns a gNMI server reading from s. act may be nil, in which case Set
// remains unimplemented. When act also implements Ports, every interface key
// carries a port_id beside its name and requests may select by either.
func New(s *store.Store, act Actioner) *Server {
	srv := &Server{
		store:    s,
		act:      act,
		log:      slog.Default().With("component", "gnmi"),
		version:  "dev",
		stopping: make(chan struct{}),
	}
	if p, ok := act.(Ports); ok {
		srv.ports = p
	}
	return srv
}

// SetVersion sets the release version served at credo:/system/version (the
// daemon's build-time version). Call it before serving.
func (s *Server) SetVersion(v string) {
	if v != "" {
		s.version = v
	}
}

// Shutdown ends every open Subscribe stream with codes.Unavailable, and any
// started afterwards. Call it before grpc.Server.GracefulStop: a stream
// otherwise only ends when its client cancels, so GracefulStop would wait on
// every connected client. Clients see Unavailable and reconnect. Safe to call
// more than once.
func (s *Server) Shutdown() {
	s.stopOnce.Do(func() { close(s.stopping) })
}

// errShuttingDown is what a Subscribe stream ends with after Shutdown.
var errShuttingDown = status.Error(codes.Unavailable, "zf-gnmi shutting down")

// Capabilities advertises the custom Credo model and supported encodings.
func (s *Server) Capabilities(_ context.Context, _ *gpb.CapabilityRequest) (*gpb.CapabilityResponse, error) {
	return &gpb.CapabilityResponse{
		GNMIVersion: gnmiVersion,
		SupportedModels: []*gpb.ModelData{
			{Name: "credo-telemetry", Organization: "Credo Semiconductor", Version: modelVersion},
		},
		SupportedEncodings: []gpb.Encoding{gpb.Encoding_PROTO, gpb.Encoding_JSON},
	}, nil
}

// Get returns the current snapshot as a single GetResponse, limited to what
// the request's paths select (see selectionFor; no path returns everything).
// A request whose path targets link-state returns per-link operation state
// (optionally scoped by interface/dport/target/side keys) instead of telemetry.
// A path below a kind returns only the leaves it names. A prefix target is
// echoed in every notification's prefix (target.go).
func (s *Server) Get(ctx context.Context, req *gpb.GetRequest) (*gpb.GetResponse, error) {
	resp, err := s.get(ctx, req)
	if t := req.GetPrefix().GetTarget(); t != "" && resp != nil {
		for i, n := range resp.Notification {
			resp.Notification[i] = withTarget(n, t)
		}
	}
	return resp, err
}

func (s *Server) get(ctx context.Context, req *gpb.GetRequest) (*gpb.GetResponse, error) {
	prefix, paths, err := s.resolvePaths(req.GetPrefix(), req.GetPath())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if prefix != req.GetPrefix() || !slices.Equal(paths, req.GetPath()) {
		req = proto.Clone(req).(*gpb.GetRequest)
		req.Prefix, req.Path = prefix, paths
	}
	// Module access reads the module (moduleaccess.go); the rest read state.
	if a, ok, err := cmisFromRequest(req); ok {
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		return s.getCMIS(ctx, a)
	}
	if iface, ok := esdFromRequest(req); ok {
		return s.getESD(ctx, iface)
	}
	if scope, ok := linkStateScopeFromRequest(req); ok {
		return s.getLinkStates(scope)
	}
	if id, ok := jobsRequested(req); ok {
		return s.getJobs(id)
	}
	if schedulesRequested(req) {
		return s.getSchedules()
	}
	if stateStoreRequested(req) {
		return s.getStateStore()
	}
	if systemRequested(req) {
		return s.getSystem()
	}
	if firmwareImagesRequested(req) {
		return s.getFirmwareImages()
	}
	sel, err := selectionFor(req.GetPrefix(), req.GetPath())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	var notifs []*gpb.Notification
	_ = s.sendSample(sel, nil, func(n *gpb.Notification) error {
		notifs = append(notifs, n)
		return nil
	})
	return &gpb.GetResponse{Notification: notifs}, nil
}

// getLinkStates builds a GetResponse describing per-link operation state: one
// notification per link carrying its state, operation, progress and detail.
func (s *Server) getLinkStates(scope model.OpScope) (*gpb.GetResponse, error) {
	if s.act == nil {
		return nil, status.Error(codes.Unimplemented, "link state is not supported")
	}
	notifs := linkStateNotifications(s.act.LinkStates(scope))
	for _, n := range notifs {
		s.notifWithPortIDs(n)
	}
	return &gpb.GetResponse{Notification: notifs}, nil
}

// getJobs builds a GetResponse describing the job view: one notification per
// job carrying its type, kind, scope, state, per-result counts and stdout log.
// When id is non-zero only that job is returned.
func (s *Server) getJobs(id int64) (*gpb.GetResponse, error) {
	if s.act == nil {
		return nil, status.Error(codes.Unimplemented, "jobs are not supported")
	}
	jobs := s.act.Jobs()
	if id != 0 {
		filtered := jobs[:0]
		for _, j := range jobs {
			if j.ID == id {
				filtered = append(filtered, j)
			}
		}
		jobs = filtered
	}
	notifs := jobsNotifications(jobs, id != 0)
	for _, n := range notifs {
		for _, u := range n.GetUpdate() {
			s.withPortIDs(u.GetPath()) // per-interface results: interfaces/interface[name]/<leaf>
		}
	}
	return &gpb.GetResponse{Notification: notifs}, nil
}

// getSchedules builds a GetResponse describing the schedule view: one
// notification per schedule carrying its name, interval and enabled flag.
func (s *Server) getSchedules() (*gpb.GetResponse, error) {
	if s.act == nil {
		return nil, status.Error(codes.Unimplemented, "schedules are not supported")
	}
	return &gpb.GetResponse{Notification: schedulesNotifications(s.act.Schedules())}, nil
}

// Set implements the supported write operations, each selected by the trailing
// path elements:
// `telemetry/clear-counters` resets telemetry counters, `rating-score-mask`
// sets the counter mask, `event-log/clear` wipes event logs,
// `event-log/sync-time` syncs the module clock, plus CMIS writes, on-demand
// routine runs, operation-mode, schedules and job cancel. Earlier
// interface/target/module/dport/side keys narrow the scope; omitted keys widen
// it. Per-module actions (event log, CMIS) reject a dport key. All other Set
// requests are rejected. A prefix target is echoed in the response prefix
// (target.go).
func (s *Server) Set(ctx context.Context, req *gpb.SetRequest) (*gpb.SetResponse, error) {
	resp, err := s.set(ctx, req)
	if t := req.GetPrefix().GetTarget(); t != "" && resp != nil {
		resp.Prefix = &gpb.Path{Target: t}
	}
	return resp, err
}

func (s *Server) set(ctx context.Context, req *gpb.SetRequest) (*gpb.SetResponse, error) {
	if s.act == nil {
		s.log.Warn("rejected Set request (actions not available)")
		return nil, status.Error(codes.Unimplemented, "Set is not supported")
	}

	ops := append(append([]*gpb.Update{}, req.GetUpdate()...), req.GetReplace()...)
	prefix, err := s.resolvePortIDs(req.GetPrefix())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	for _, op := range ops {
		path, err := s.resolvePortIDs(op.GetPath())
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		if id, ok := jobCancelFromPath(prefix, path); ok {
			return s.doCancelJob(id)
		}
		if name, ok := scheduleSetFromPath(prefix, path); ok {
			return s.doSetSchedule(name, op.GetVal())
		}
		if ifaces, ok := modeScopeFromPath(prefix, path); ok {
			return s.doSetMode(ifaces, op.GetVal())
		}
		if ifaces, ok, err := autoShutdownScopeFromPath(prefix, path); ok {
			if err != nil {
				return nil, status.Error(codes.InvalidArgument, err.Error())
			}
			return s.doSetAutoShutdown(ifaces, op.GetVal())
		}
		if kind, sc, fr, ok, err := firmwareActionFromPath(prefix, path); ok {
			if err != nil {
				return nil, status.Error(codes.InvalidArgument, err.Error())
			}
			return s.doFirmware(ctx, kind, sc, fr, op.GetVal())
		}
		if kind, sc, ok := routineRunFromPath(prefix, path); ok {
			return s.doRunRoutine(ctx, kind, sc)
		}
		if sc, ok, err := clearScopeFromPath(prefix, path); ok {
			if err != nil {
				return nil, status.Error(codes.InvalidArgument, err.Error())
			}
			return s.doClearCounters(ctx, sc)
		}
		if ms, ok, err := ratingMaskFromPath(prefix, path); ok {
			if err != nil {
				return nil, status.Error(codes.InvalidArgument, err.Error())
			}
			return s.doSetRatingMask(ctx, ms, op.GetVal())
		}
		if a, ok, err := cmisFromPath(prefix, path); ok {
			if err != nil {
				return nil, status.Error(codes.InvalidArgument, err.Error())
			}
			return s.doWriteCMIS(ctx, a, op.GetVal())
		}
		if es, action, ok, err := eventActionFromPath(prefix, path); ok {
			if err != nil {
				return nil, status.Error(codes.InvalidArgument, err.Error())
			}
			switch action {
			case eventActionClear:
				return s.doStartClearEventLogs(ctx, es)
			case eventActionSyncTime:
				return s.doSyncEventLogTime(ctx, es)
			}
		}
	}
	s.log.Warn("rejected Set request (unsupported path)")
	return nil, status.Error(codes.InvalidArgument, "unsupported Set path (clear-counters, event-log/clear, event-log/sync-time, rating-score-mask, cmis, telemetry/run, event-log/run, time-sync/run, auto-shutdown/run, firmware/run, firmware/update, firmware/run-image, firmware/commit, operation-mode, auto-shutdown/desired, schedules/schedule/enabled or jobs/job/cancel)")
}

// doSetAutoShutdown records the desired auto-shutdown setting (string
// enabled|disabled) for one or more interfaces as a job and returns its id and
// interface count. The module is written by the auto-shutdown routine, which
// the job triggers on each interface in a collecting mode.
func (s *Server) doSetAutoShutdown(ifaces []string, val *gpb.TypedValue) (*gpb.SetResponse, error) {
	if len(ifaces) == 0 {
		return nil, status.Error(codes.InvalidArgument, "auto-shutdown requires an interface key")
	}
	v, ok := model.ParseAutoShutdown(val.GetStringVal())
	if !ok {
		return nil, status.Errorf(codes.InvalidArgument, "unknown auto-shutdown %q (want enabled or disabled)", val.GetStringVal())
	}
	id, n := s.act.SetAutoShutdown(ifaces, v)
	s.log.Info("auto-shutdown set", "interfaces", ifaces, "desired", v, "job", id)
	return setOKJob(id, n), nil
}

// doSetMode records a new operation_mode for one or more interfaces as a job
// and returns its id and interface count so the client can follow it. The mode
// value is the string payload of the update; an unknown value is rejected.
func (s *Server) doSetMode(ifaces []string, val *gpb.TypedValue) (*gpb.SetResponse, error) {
	if len(ifaces) == 0 {
		return nil, status.Error(codes.InvalidArgument, "operation-mode requires an interface key")
	}
	mode, ok := model.ParseMode(val.GetStringVal())
	if !ok {
		return nil, status.Errorf(codes.InvalidArgument, "unknown operation-mode %q", val.GetStringVal())
	}
	id, n := s.act.SetModes(ifaces, mode)
	s.log.Info("operation-mode set", "interfaces", ifaces, "mode", mode, "job", id)
	return setOKJob(id, n), nil
}

// doSetSchedule enables or disables a named collection schedule. The bool
// payload of the update is the new enabled state; an unknown schedule name is
// rejected.
func (s *Server) doSetSchedule(name string, val *gpb.TypedValue) (*gpb.SetResponse, error) {
	if name == "" {
		return nil, status.Error(codes.InvalidArgument, "schedule enable requires a name key")
	}
	enabled := val.GetBoolVal()
	if !s.act.SetSchedule(name, enabled) {
		return nil, status.Errorf(codes.NotFound, "unknown schedule %q", name)
	}
	s.log.Info("schedule set", "name", name, "enabled", enabled)
	return setOK(), nil
}

// doCancelJob asks the collector to cancel a running job. An unknown or
// already-finished job id is rejected so the operator learns the cancel had no
// effect.
func (s *Server) doCancelJob(id int64) (*gpb.SetResponse, error) {
	if id <= 0 {
		return nil, status.Error(codes.InvalidArgument, "job cancel requires a job id")
	}
	if !s.act.CancelJob(id) {
		return nil, status.Errorf(codes.NotFound, "job #%d is not running", id)
	}
	s.log.Info("job cancel requested", "job", id)
	return setOK(), nil
}

func (s *Server) doClearCounters(ctx context.Context, scope model.ClearScope) (*gpb.SetResponse, error) {
	n, err := s.act.Clear(ctx, scope)
	if err != nil {
		s.log.Error("clear-counters failed", "err", err)
		return nil, status.Errorf(codes.Internal, "clear-counters: %v", err)
	}
	s.log.Info("clear-counters", "links", n, "interface", scope.Interface, "side", scope.Side, "target", scope.Target)
	return setOK(), nil
}

// doRunRoutine runs one of the worker's periodic routines now, on demand, over the
// scoped interfaces as a job, and returns the job id and links planned.
func (s *Server) doRunRoutine(ctx context.Context, op model.OpKind, scope model.OpScope) (*gpb.SetResponse, error) {
	id, n, err := s.act.RunRoutine(ctx, op, scope)
	if err != nil {
		s.log.Error("on-demand run failed to start", "kind", op, "err", err)
		return nil, status.Errorf(codes.Internal, "%s: %v", op, err)
	}
	s.log.Info("on-demand run started", "kind", op, "job", id, "links", n, "interface", scope.Interface)
	return setOKJob(id, n), nil
}

// doStartClearEventLogs starts an asynchronous clear-eventlogs operation and
// returns the job id and number of links enrolled so the client can poll the
// job for per-link progress.
func (s *Server) doStartClearEventLogs(ctx context.Context, scope model.EventScope) (*gpb.SetResponse, error) {
	id, n, err := s.act.StartOp(ctx, model.OpClearEventLogs, model.OpScope{
		Interface:  scope.Interface,
		Interfaces: scope.Interfaces,
		Module:     scope.Module,
		Target:     scope.Target,
	})
	if err != nil {
		s.log.Error("event-log clear start failed", "err", err)
		return nil, status.Errorf(codes.Internal, "event-log clear: %v", err)
	}
	s.log.Info("event-log clear started", "job", id, "links", n, "interface", scope.Interface, "target", scope.Target)
	return setOKJob(id, n), nil
}

// doSetRatingMask enables or disables the rating-score mask on the scoped links
// (the bool payload) and answers with the number of links set.
func (s *Server) doSetRatingMask(ctx context.Context, scope model.ClearScope, val *gpb.TypedValue) (*gpb.SetResponse, error) {
	enabled := val.GetBoolVal()
	n, err := s.act.SetRatingMask(ctx, scope, enabled)
	if err != nil {
		s.log.Error("rating-score mask failed", "err", err)
		return nil, status.Errorf(codes.Internal, "rating-score mask: %v", err)
	}
	s.log.Info("rating-score mask", "links", n, "enabled", enabled, "interface", scope.Interface, "target", scope.Target)
	return setOKCount(n), nil
}

func (s *Server) doSyncEventLogTime(ctx context.Context, scope model.EventScope) (*gpb.SetResponse, error) {
	n, err := s.act.SyncEventLogTime(ctx, scope)
	if err != nil {
		s.log.Error("event-log sync-time failed", "err", err)
		return nil, status.Errorf(codes.Internal, "event-log sync-time: %v", err)
	}
	s.log.Info("event-log sync-time", "links", n, "interface", scope.Interface, "target", scope.Target)
	return setOKCount(n), nil
}

// setOK is the uniform success response for the supported Set actions.
func setOK() *gpb.SetResponse {
	return &gpb.SetResponse{
		Timestamp: time.Now().UnixNano(),
		Response:  []*gpb.UpdateResult{{Op: gpb.UpdateResult_UPDATE}},
	}
}

// setOKCount is setOK with the number of affected links encoded on the result
// path as links[count=N], letting the client report how many links completed.
func setOKCount(n int) *gpb.SetResponse {
	return &gpb.SetResponse{
		Timestamp: time.Now().UnixNano(),
		Response: []*gpb.UpdateResult{{
			Op:   gpb.UpdateResult_UPDATE,
			Path: &gpb.Path{Elem: []*gpb.PathElem{{Name: "links", Key: map[string]string{"count": strconv.Itoa(n)}}}},
		}},
	}
}

// setOKJob is setOK with the started job's id and link count encoded on the
// result path as job[id=..][links=..], letting the client poll that job.
func setOKJob(id int64, links int) *gpb.SetResponse {
	return &gpb.SetResponse{
		Timestamp: time.Now().UnixNano(),
		Response: []*gpb.UpdateResult{{
			Op: gpb.UpdateResult_UPDATE,
			Path: &gpb.Path{Elem: []*gpb.PathElem{{Name: "job", Key: map[string]string{
				"id":    strconv.FormatInt(id, 10),
				"links": strconv.Itoa(links),
			}}}},
		}},
	}
}

// sampleFilter tracks what a stream has already sent so unchanged data can be
// omitted from later samples (gNMI suppress_redundant). Telemetry is tracked per
// leaf. Event-log entries and firmware readings are tracked by the highest
// store sequence sent, so each is sent whole, once per change, and the filter's
// size does not grow with the number of entries.
type sampleFilter struct {
	last        map[string]*gpb.TypedValue
	eventSeq    uint64
	firmwareSeq uint64
}

func newSampleFilter() *sampleFilter {
	return &sampleFilter{last: map[string]*gpb.TypedValue{}}
}

// reset forgets what was sent, so the next sample sends everything (a
// heartbeat).
func (f *sampleFilter) reset() {
	f.last = map[string]*gpb.TypedValue{}
	f.eventSeq, f.firmwareSeq = 0, 0
}

// keep returns n with leaves unchanged since the last send removed, or nil when
// nothing changed. The Notification timestamp is not compared, so a fresh collection
// time alone never defeats suppression.
func (f *sampleFilter) keep(n *gpb.Notification) *gpb.Notification {
	pk := pathKeyString(n.GetPrefix())
	kept := make([]*gpb.Update, 0, len(n.GetUpdate()))
	for _, u := range n.GetUpdate() {
		k := pk + pathKeyString(u.GetPath())
		if prev, ok := f.last[k]; ok && proto.Equal(prev, u.GetVal()) {
			continue
		}
		f.last[k] = u.GetVal()
		kept = append(kept, u)
	}
	if len(kept) == 0 {
		return nil
	}
	return &gpb.Notification{Timestamp: n.Timestamp, Prefix: n.Prefix, Update: kept}
}

// pathKeyString renders a path as a stable string (keys sorted) for use as a
// per-leaf identity in the suppress_redundant cache.
func pathKeyString(p *gpb.Path) string {
	var sb strings.Builder
	for _, e := range p.GetElem() {
		sb.WriteByte('/')
		sb.WriteString(e.GetName())
		if keys := e.GetKey(); len(keys) > 0 {
			names := make([]string, 0, len(keys))
			for k := range keys {
				names = append(names, k)
			}
			sort.Strings(names)
			for _, k := range names {
				sb.WriteByte('[')
				sb.WriteString(k)
				sb.WriteByte('=')
				sb.WriteString(keys[k])
				sb.WriteByte(']')
			}
		}
	}
	return sb.String()
}
