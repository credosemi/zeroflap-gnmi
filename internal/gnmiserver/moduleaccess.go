package gnmiserver

// Module access paths, for an operator terminal reaching module registers
// through the server: CMIS register reads (Get) and writes (Set), and the self
// ESD diagnostic (Get). Unlike the other Get views these touch the module, so
// the Get waits for the interface's worker.
//
//	interfaces/interface[name]/target[target]/module[module]/cmis[page][address][length]   Get: data
//	interfaces/interface[name]/target[target]/module[module]/cmis[page][unit=page]         Get: the whole page
//	interfaces/interface[name]/target[target]/module[module]/cmis[page][address]           Set: bytes_val (or a hex string_val)
//	interfaces/interface[name]/esd-diagnostic                                              Get

import (
	"context"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/credosemi/zf-gnmi/internal/model"
)

// cmisFromPath reports whether path addresses CMIS registers (a `cmis`
// element, normally interfaces/interface/target/module/cmis[...]) and parses
// the access. A malformed key is an error. Under target remote it reaches the
// far-end module named by module[module=N] (0 if not given); under local the
// module key is ignored. CMIS is per module, so a dport element is an error.
func cmisFromPath(prefix, path *gpb.Path) (model.CMISAccess, bool, error) {
	var a model.CMISAccess
	found, hasDport := false, false
	for _, e := range joinElems(prefix, path) {
		switch e.Name {
		case "interface":
			a.Interface = e.Key["name"]
		case "dport":
			hasDport = true
		case "module":
			n, err := intKey(e, "module")
			if err != nil {
				return a, true, err
			}
			if n != nil {
				a.Module = *n
			}
		case "target":
			a.Remote = strings.EqualFold(e.Key["target"], "remote")
		case "cmis":
			found = true
			for key, dst := range map[string]*int{"bank": &a.Bank, "page": &a.Page, "address": &a.Address, "length": &a.Length} {
				v := e.Key[key]
				if v == "" {
					continue
				}
				n, err := strconv.ParseInt(v, 0, 32) // page is often given in hex (0x9f)
				if err != nil {
					return a, true, fmt.Errorf("cmis %s %q: %v", key, v, err)
				}
				*dst = int(n)
			}
			a.WholePage = strings.EqualFold(e.Key["unit"], "page")
		}
	}
	if found && strings.Contains(a.Interface, ",") {
		return a, true, fmt.Errorf("cmis access takes one interface")
	}
	if found && hasDport {
		return a, true, fmt.Errorf("cmis access is per module: select a far end with module[module=N], not dport")
	}
	if found && !a.Remote {
		a.Module = 0
	}
	return a, found, nil
}

// esdFromRequest reports whether a Get asks for the ESD diagnostic, and of
// which interface.
func esdFromRequest(req *gpb.GetRequest) (string, bool) {
	for _, p := range req.GetPath() {
		iface, found := "", false
		for _, e := range joinElems(req.GetPrefix(), p) {
			switch e.Name {
			case "interface":
				iface = e.Key["name"]
			case "esd-diagnostic":
				found = true
			}
		}
		if found {
			return iface, true
		}
	}
	return "", false
}

// cmisFromRequest is cmisFromPath over a Get's paths.
func cmisFromRequest(req *gpb.GetRequest) (model.CMISAccess, bool, error) {
	for _, p := range req.GetPath() {
		if a, ok, err := cmisFromPath(req.GetPrefix(), p); ok {
			return a, true, err
		}
	}
	return model.CMISAccess{}, false, nil
}

func joinElems(prefix, path *gpb.Path) []*gpb.PathElem {
	var elems []*gpb.PathElem
	if prefix != nil {
		elems = append(elems, prefix.Elem...)
	}
	if path != nil {
		elems = append(elems, path.Elem...)
	}
	return elems
}

// moduleAccessError is the gRPC status for a module access that failed on the
// switch (bad requests are rejected as InvalidArgument before it runs).
//
// TODO: an access the interface's mode refused (down, or a write outside
// debug) also comes back as Internal; its message says why ("set mode debug
// first"). FailedPrecondition would describe it better, but clients may match
// on the status code, so changing it is a breaking change.
func moduleAccessError(what string, err error) error {
	return status.Errorf(codes.Internal, "%s: %v", what, err)
}

func (s *Server) getCMIS(ctx context.Context, a model.CMISAccess) (*gpb.GetResponse, error) {
	if s.act == nil {
		return nil, status.Error(codes.Unimplemented, "cmis access is not supported")
	}
	if err := a.Check(false); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	data, err := s.act.ReadCMIS(ctx, a)
	if err != nil {
		return nil, moduleAccessError("cmis read", err)
	}
	b := &updateBuilder{}
	b.add(leaf("address"), intVal(int64(a.Address)))
	b.add(leaf("data"), strVal(strings.ToUpper(hex.EncodeToString(data))))
	return &gpb.GetResponse{Notification: []*gpb.Notification{s.notifWithPortIDs(&gpb.Notification{
		Timestamp: time.Now().UnixNano(),
		Prefix:    &gpb.Path{Origin: origin, Elem: cmisElems(a)},
		Update:    b.updates,
	})}}, nil
}

func (s *Server) doWriteCMIS(ctx context.Context, a model.CMISAccess, val *gpb.TypedValue) (*gpb.SetResponse, error) {
	a.Data = val.GetBytesVal()
	if a.Data == nil && val.GetStringVal() != "" {
		data, err := hex.DecodeString(strings.ReplaceAll(val.GetStringVal(), " ", ""))
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "cmis write data: %v", err)
		}
		a.Data = data
	}
	if err := a.Check(true); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := s.act.WriteCMIS(ctx, a); err != nil {
		return nil, moduleAccessError("cmis write", err)
	}
	s.log.Info("cmis write", "interface", a.Interface, "remote", a.Remote, "module", a.Module, "page", a.Page,
		"address", a.Address, "length", a.Length)
	return setOKCount(1), nil
}

func (s *Server) getESD(ctx context.Context, iface string) (*gpb.GetResponse, error) {
	if s.act == nil {
		return nil, status.Error(codes.Unimplemented, "esd diagnostic is not supported")
	}
	if iface == "" || strings.Contains(iface, ",") {
		return nil, status.Error(codes.InvalidArgument, "esd-diagnostic takes one interface")
	}
	res, err := s.act.ESDDiagnostic(ctx, iface)
	if err != nil {
		return nil, moduleAccessError("esd diagnostic", err)
	}
	b := &updateBuilder{}
	b.add(leaf("telemetry-version"), strVal(model.TelemetryVersionName(res.TelemetryVersion)))
	b.add(leaf("status"), intVal(int64(res.Status)))
	for _, l := range []struct {
		name string
		v    []byte
	}{{"host", res.Host}, {"media", res.Media}, {"host-rx", res.HostRx}, {"media-rx", res.MediaRx}} {
		if l.v != nil {
			b.add(leaf(l.name), strVal(strings.ToUpper(hex.EncodeToString(l.v))))
		}
	}
	return &gpb.GetResponse{Notification: []*gpb.Notification{s.notifWithPortIDs(&gpb.Notification{
		Timestamp: time.Now().UnixNano(),
		Prefix: &gpb.Path{Origin: origin, Elem: []*gpb.PathElem{
			{Name: "interfaces"},
			{Name: "interface", Key: map[string]string{"name": iface}},
			{Name: "esd-diagnostic"},
		}},
		Update: b.updates,
	})}}, nil
}

// cmisElems is the path a CMIS read answers on.
func cmisElems(a model.CMISAccess) []*gpb.PathElem {
	target := "local"
	if a.Remote {
		target = "remote"
	}
	return append(moduleElems(a.Interface, target, a.Module),
		&gpb.PathElem{Name: "cmis", Key: map[string]string{
			"bank": strconv.Itoa(a.Bank), "page": strconv.Itoa(a.Page),
			"address": strconv.Itoa(a.Address), "length": strconv.Itoa(a.Length),
		}},
	)
}
