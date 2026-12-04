package gnmiserver

// Firmware-update actions:
//
//	Set …/interface[name]/target[t]/module[m]/firmware/update     JSON {"image":"<sha256>","run":bool,"commit":bool,"force":bool}
//	Set …/interface[name]/target[t]/module[m]/firmware/run-image  (any value)
//	Set …/interface[name]/target[t]/module[m]/firmware/commit     (any value)
//
// target[remote] asks for the far ends (opt-in) and module[M] narrows to
// one far-end module; the default is the local module. Each starts a job and
// answers job[id][links]. Abort is a job cancel (jobs/job[id]/cancel).
// firmware/run is not one of these: it is the existing on-demand firmware
// re-read routine.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/credosemi/zf-gnmi/internal/fwcache"
	"github.com/credosemi/zf-gnmi/internal/model"
)

// firmwareActions maps the element after "firmware" to its job kind.
var firmwareActions = map[string]model.OpKind{
	"update":    model.OpFirmwareUpdate,
	"run-image": model.OpFirmwareRunImage,
	"commit":    model.OpFirmwareCommit,
}

// firmwareActionFromPath recognises a firmware action path (its last two
// elements firmware/<action>) and returns the job kind, the interface scope,
// and the request's target selection. err reports a malformed key.
func firmwareActionFromPath(prefix, path *gpb.Path) (model.OpKind, model.OpScope, model.FirmwareRequest, bool, error) {
	elems := joinPath(prefix, path)
	n := len(elems)
	if n < 2 || elems[n-2].Name != "firmware" {
		return "", model.OpScope{}, model.FirmwareRequest{}, false, nil
	}
	op, ok := firmwareActions[elems[n-1].Name]
	if !ok {
		return "", model.OpScope{}, model.FirmwareRequest{}, false, nil
	}
	k := readSetKeys(elems[:n-2])
	scope := model.OpScope{Interface: k.iface, Interfaces: k.ifaces}
	var req model.FirmwareRequest
	switch {
	case k.badNumeric != nil:
		return op, scope, req, true, k.badNumeric
	case k.hasDport || k.hasSide:
		return op, scope, req, true, fmt.Errorf("firmware is per module: a dport or side key is not allowed")
	}
	switch k.target {
	case "", "*", "local":
		if k.module != nil && *k.module != 0 {
			return op, scope, req, true, fmt.Errorf("the local end has one module (module 0)")
		}
	case "remote":
		req.Remote = true
		req.Module = k.module
	default:
		return op, scope, req, true, fmt.Errorf("unknown target %q (want local or remote)", k.target)
	}
	return op, scope, req, true, nil
}

// firmwareUpdateValue is the JSON value of a firmware/update Set.
type firmwareUpdateValue struct {
	Image  string `json:"image"`
	Run    bool   `json:"run"`
	Commit bool   `json:"commit"`
	Force  bool   `json:"force"`
}

// decodeFirmwareUpdate reads the update's options from a JSON (json_val,
// json_ietf_val) or string value.
func decodeFirmwareUpdate(val *gpb.TypedValue) (firmwareUpdateValue, error) {
	var raw []byte
	switch {
	case val.GetJsonIetfVal() != nil:
		raw = val.GetJsonIetfVal()
	case val.GetJsonVal() != nil:
		raw = val.GetJsonVal()
	case val.GetStringVal() != "":
		raw = []byte(val.GetStringVal())
	default:
		return firmwareUpdateValue{}, fmt.Errorf(`firmware/update needs a JSON value {"image":"<sha256>",...}`)
	}
	var v firmwareUpdateValue
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return v, fmt.Errorf("firmware/update value: %v", err)
	}
	return v, nil
}

// doFirmware starts a firmware job.
func (s *Server) doFirmware(ctx context.Context, op model.OpKind, scope model.OpScope, req model.FirmwareRequest, val *gpb.TypedValue) (*gpb.SetResponse, error) {
	if op == model.OpFirmwareUpdate {
		v, err := decodeFirmwareUpdate(val)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		req.Image, req.Run, req.Commit, req.Force = strings.ToLower(v.Image), v.Run, v.Commit, v.Force
	}
	if err := req.Check(op); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	id, n, err := s.act.StartFirmware(ctx, op, scope, req)
	if err != nil {
		s.log.Error("firmware job failed to start", "kind", op, "err", err)
		if errors.Is(err, fwcache.ErrNotFound) {
			return nil, status.Errorf(codes.NotFound, "%s: %v (upload it with gNOI File.Put to firmware/)", op, err)
		}
		return nil, status.Errorf(codes.Internal, "%s: %v", op, err)
	}
	s.log.Info("firmware job started", "kind", op, "job", id, "modules", n, "interface", scope.Interface,
		"remote", req.Remote, "run", req.Run, "commit", req.Commit)
	return setOKJob(id, n), nil
}

// SetFirmwareImages gives the server the firmware image cache for the
// firmware-images Get view. Without it the view is empty.
func (s *Server) SetFirmwareImages(c *fwcache.Cache) { s.fwImages = c }

// firmwareImagesRequested reports whether a Get targets credo:/firmware-images.
// Only the first element is matched, so telemetry paths are unaffected.
func firmwareImagesRequested(req *gpb.GetRequest) bool {
	for _, p := range req.GetPath() {
		var elems []*gpb.PathElem
		if pre := req.GetPrefix(); pre != nil {
			elems = append(elems, pre.Elem...)
		}
		elems = append(elems, p.Elem...)
		if len(elems) > 0 && elems[0].Name == "firmware-images" {
			return true
		}
	}
	return false
}

// getFirmwareImages lists the cached firmware images, most recently used
// first, one notification each:
//
//	firmware-images/image[sha256]/{size,format,used,pinned}
//	firmware-images/image[sha256]/entry[index]/{product-id,version,size}
//
// gNOI File.Stat lists the same files but cannot say what is in them.
func (s *Server) getFirmwareImages() (*gpb.GetResponse, error) {
	resp := &gpb.GetResponse{}
	if s.fwImages == nil {
		return resp, nil
	}
	now := time.Now().UnixNano()
	for _, e := range s.fwImages.List() {
		img := &gpb.PathElem{Name: "image", Key: map[string]string{"sha256": e.SHA256}}
		b := &updateBuilder{}
		b.add(leaf("size"), intVal(e.Size))
		b.add(leaf("format"), strVal(string(e.Format)))
		b.add(leaf("used"), intVal(e.Used.UnixNano()))
		b.add(leaf("pinned"), boolVal(e.Pinned))
		for i, im := range e.Images {
			entry := &gpb.PathElem{Name: "entry", Key: map[string]string{"index": strconv.Itoa(i)}}
			b.add(&gpb.Path{Elem: []*gpb.PathElem{entry, {Name: "product-id"}}}, strVal(im.ProductID.String()))
			b.add(&gpb.Path{Elem: []*gpb.PathElem{entry, {Name: "version"}}}, strVal(im.Version.String()))
			b.add(&gpb.Path{Elem: []*gpb.PathElem{entry, {Name: "size"}}}, intVal(int64(im.Size)))
		}
		resp.Notification = append(resp.Notification, &gpb.Notification{
			Timestamp: now,
			Prefix:    &gpb.Path{Origin: origin, Elem: []*gpb.PathElem{{Name: "firmware-images"}, img}},
			Update:    b.updates,
		})
	}
	return resp, nil
}
