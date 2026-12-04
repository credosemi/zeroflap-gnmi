package gnmiserver

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/protobuf/proto"
)

// Ports maps native interface names (swpN, EthernetN) to port_ids: the 0-based
// module index, a platform-neutral number for the same cage. The collector
// implements it; New picks it up from the Actioner when present.
type Ports interface {
	PortID(iface string) (int, bool)
	Interface(portID int) (string, bool)
}

// withPortIDs adds a port_id key beside the name key of every interface element
// in paths, so each notification carries both. Names outside the module range
// keep only their name.
func (s *Server) withPortIDs(paths ...*gpb.Path) {
	if s.ports == nil {
		return
	}
	for _, p := range paths {
		for _, e := range p.GetElem() {
			if e.Name != "interface" || e.Key["name"] == "" {
				continue
			}
			if id, ok := s.ports.PortID(e.Key["name"]); ok {
				e.Key["port_id"] = strconv.Itoa(id)
			}
		}
	}
}

// notifWithPortIDs is withPortIDs on a notification's prefix.
func (s *Server) notifWithPortIDs(n *gpb.Notification) *gpb.Notification {
	s.withPortIDs(n.GetPrefix())
	return n
}

// resolvePortIDs rewrites the port_id key of every interface element in path to
// the name key the request parsers read, returning a copy (the request itself
// is not modified). port_id takes a comma-separated list like name, and "*"
// matches any. When both keys are given they must name the same interfaces;
// otherwise the request is rejected with the current mapping rather than one
// key silently winning, so a client with a stale port_id finds out at once.
func (s *Server) resolvePortIDs(path *gpb.Path) (*gpb.Path, error) {
	if !hasPortID(path) {
		return path, nil
	}
	if s.ports == nil {
		return nil, fmt.Errorf("port_id keys are not supported by this server")
	}
	path = proto.Clone(path).(*gpb.Path)
	for _, e := range path.GetElem() {
		v, ok := e.Key["port_id"]
		if e.Name != "interface" || !ok {
			continue
		}
		delete(e.Key, "port_id")
		if v == "*" || v == "" {
			continue
		}
		var byID []string
		for _, f := range splitInterfaces(v) {
			id, err := strconv.Atoi(f)
			if err != nil {
				return nil, fmt.Errorf("port_id %q is not a number", f)
			}
			name, ok := s.ports.Interface(id)
			if !ok {
				return nil, fmt.Errorf("no interface has port_id %d", id)
			}
			byID = append(byID, name)
		}
		if named := keyValue(e, "name"); named != "" {
			if err := s.sameInterfaces(splitInterfaces(named), byID); err != nil {
				return nil, err
			}
		}
		e.Key["name"] = strings.Join(byID, ",")
	}
	return path, nil
}

// sameInterfaces checks that an interface key's name and port_id lists name the
// same interfaces, and otherwise explains the mapping of each one that differs.
func (s *Server) sameInterfaces(names, byID []string) error {
	var diffs []string
	for _, n := range names {
		if slices.Contains(byID, n) {
			continue
		}
		if id, ok := s.ports.PortID(n); ok {
			diffs = append(diffs, fmt.Sprintf("%s is port_id %d", n, id))
		} else {
			diffs = append(diffs, fmt.Sprintf("%s has no port_id", n))
		}
	}
	for _, n := range byID {
		if !slices.Contains(names, n) {
			id, _ := s.ports.PortID(n)
			diffs = append(diffs, fmt.Sprintf("port_id %d is %s", id, n))
		}
	}
	if len(diffs) > 0 {
		return fmt.Errorf("interface name and port_id keys disagree: %s", strings.Join(diffs, "; "))
	}
	return nil
}

func hasPortID(path *gpb.Path) bool {
	for _, e := range path.GetElem() {
		if _, ok := e.Key["port_id"]; ok && e.Name == "interface" {
			return true
		}
	}
	return false
}

// resolvePaths applies resolvePortIDs to a request's prefix and paths.
func (s *Server) resolvePaths(prefix *gpb.Path, paths []*gpb.Path) (*gpb.Path, []*gpb.Path, error) {
	prefix, err := s.resolvePortIDs(prefix)
	if err != nil {
		return nil, nil, err
	}
	out := make([]*gpb.Path, len(paths))
	for i, p := range paths {
		if out[i], err = s.resolvePortIDs(p); err != nil {
			return nil, nil, err
		}
	}
	return prefix, out, nil
}
