package collector

// Firmware-update helpers beyond the raw CDB commands in cdb_fw.go: the module
// reads the firmware pipeline needs (module state, product ID, CMIS revision),
// and the password rule.

import (
	"context"

	"github.com/credosemi/zf-gnmi/internal/model"
)

const (
	// cmisRevReg is the CMIS revision (lower page byte 1).
	cmisRevReg = 1
	// fwPasswordBelowRev: a module whose CMIS revision is below this needs the
	// host password before firmware commands (the Credo libraries' rule).
	fwPasswordBelowRev = 0x50
	// productIDPage / productIDReg: Credo's product ID, major then minor.
	productIDPage = 0xF9
	productIDReg  = 128
)

// fwCMISRevision reads the module's CMIS revision (lower page byte 1).
func (s *cdbSession) fwCMISRevision(ctx context.Context) (int, error) {
	b, err := s.t.read(ctx, s.module, 0, cmisRevReg, 1)
	if err != nil {
		return 0, err
	}
	return int(b[0]), nil
}

// fwModuleState reads the local module's power state (lower page byte 3).
func (s *cdbSession) fwModuleState(ctx context.Context) (model.ModuleState, error) {
	b, err := s.t.read(ctx, s.module, 0, 3, 1)
	if err != nil {
		return model.ModuleUnknown, err
	}
	return decodeModuleState(b[0]), nil
}

// fwProductID reads Credo's product ID (page 0xF9 regs 128/129) of the target:
// the local module directly, a far end through the cable (CDB 0x8020).
func (s *cdbSession) fwProductID(ctx context.Context, tgt fwTarget) ([2]int, error) {
	var b []byte
	var err error
	if tgt.remote {
		b, err = s.remoteByteAccess(ctx, tgt.dport, 0, productIDPage, productIDReg, 2, nil)
	} else {
		b, err = s.t.read(ctx, s.module, productIDPage, productIDReg, 2)
	}
	if err != nil {
		return [2]int{}, err
	}
	if len(b) < 2 {
		return [2]int{}, &cdbError{"short product ID read"}
	}
	return [2]int{int(b[0]), int(b[1])}, nil
}

// fwRemoteSerial reads the far end's CMIS serial number (page 0 regs 166-181)
// through the cable, for the guard against updating a module of this switch
// as a far end.
func (s *cdbSession) fwRemoteSerial(ctx context.Context, dport int) (string, error) {
	b, err := s.remoteByteAccess(ctx, dport, 0, 0, 166, 16, nil)
	if err != nil {
		return "", err
	}
	return cleanASCII(b), nil
}

// fwPasswordNeeded reports whether a module of CMIS revision rev needs the host
// password before firmware commands (and again before Commit, as Credo's
// CDB.py does).
func fwPasswordNeeded(rev int) bool { return rev < fwPasswordBelowRev }
