package model

// ClearScope selects which links a clear-counters operation targets. The zero
// value clears every polled link; each set field narrows the selection.
type ClearScope struct {
	Interface  string   // "" = all interfaces (single-interface selector)
	Interfaces []string // non-empty = restrict to this set of interfaces
	Module     *int     // nil = all modules at the selected target(s)
	Dport      *int     // nil = all datapaths
	Side       string   // "" = all sides (host/media)
	Target     string   // "" = all targets (local/remote)
}

// MatchesInterface reports whether iface falls within the scope's interface
// selection (single field, list, or — when both are empty — every interface).
func (s ClearScope) MatchesInterface(iface string) bool {
	return matchInterface(s.Interface, s.Interfaces, iface)
}

// EventScope selects which modules an event-log action (wipe or timestamp sync)
// targets. Event logs are per module: no dport or side dimension. The zero value
// targets every polled module; each set field narrows the selection.
type EventScope struct {
	Interface  string   // "" = all interfaces (single-interface selector)
	Interfaces []string // non-empty = restrict to this set of interfaces
	Module     *int     // nil = all modules at the selected target(s)
	Target     string   // "" = all targets (local/remote)
}

// MatchesInterface reports whether iface falls within the scope's interface
// selection (single field, list, or — when both are empty — every interface).
func (s EventScope) MatchesInterface(iface string) bool {
	return matchInterface(s.Interface, s.Interfaces, iface)
}

// matchInterface reports whether iface is selected by a single name and/or a
// list of names. An empty selection (no single name and empty list) matches
// every interface; otherwise iface must equal the single name or appear in the
// list.
func matchInterface(single string, list []string, iface string) bool {
	if single == "" && len(list) == 0 {
		return true
	}
	if single != "" && single == iface {
		return true
	}
	for _, n := range list {
		if n == iface {
			return true
		}
	}
	return false
}
