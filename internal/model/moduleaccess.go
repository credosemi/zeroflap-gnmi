package model

import "fmt"

// CMISAccess is one CMIS register access: on the interface's own module, or
// (Remote) on one far-end module, through the Credo remote CMIS CDB commands.
type CMISAccess struct {
	Interface string
	Remote    bool
	Module    int // far-end module when Remote; 0 otherwise
	Bank      int
	Page      int
	Address   int
	Length    int
	// WholePage reads the page entire: all 256 bytes of page 0, or the upper
	// 128 of any other.
	WholePage bool
	// Data is what a write writes; its length is the access's.
	Data []byte
}

// MaxRemoteCMISBytes is the most one remote byte access (CDB 0x8020) carries.
const MaxRemoteCMISBytes = 114

// Check validates the access as the Credo CMIS access scripts do, filling in
// a whole-page read's address and length, and a write's length.
func (a *CMISAccess) Check(write bool) error {
	if a.Interface == "" {
		return fmt.Errorf("cmis access needs one interface")
	}
	if a.Bank != 0 {
		// The register transports select a page, not a bank.
		return fmt.Errorf("bank %d: only bank 0 is reachable", a.Bank)
	}
	if a.Page < 0 || a.Page > 0xFF {
		return fmt.Errorf("page 0x%x out of range", a.Page)
	}
	if a.WholePage {
		if write {
			return fmt.Errorf("whole-page writes are not supported")
		}
		if a.Page == 0 {
			a.Address, a.Length = 0, 256
		} else {
			a.Address, a.Length = 128, 128
		}
		return nil
	}
	if a.Page > 0 && a.Address < 128 {
		return fmt.Errorf("address must be >= 128 for an upper page")
	}
	if write {
		a.Length = len(a.Data)
	}
	limit := 256
	if a.Remote {
		limit = MaxRemoteCMISBytes
	}
	if a.Length < 1 || a.Length > limit {
		return fmt.Errorf("length %d out of range 1-%d", a.Length, limit)
	}
	if a.Address < 0 || a.Address+a.Length > 256 {
		return fmt.Errorf("address + length exceeds the page")
	}
	return nil
}

// ESDResult is a module's self ESD detection (Credo CDB 0x8030 on telemetry
// 1.x, 0x8040 on 2.x).
type ESDResult struct {
	TelemetryVersion int
	Status           byte
	// Host and Media are the per-lane result codes.
	Host, Media []byte
	// HostRx and MediaRx are each lane's DSP slice and lane (2.x only, from
	// page 0xEA): slice in the top 3 bits, lane in the low 5, 0xFF unused.
	HostRx, MediaRx []byte
}
