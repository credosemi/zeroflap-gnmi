// Package collector reads ZeroFlap module telemetry natively in Go: it speaks the
// Credo vendor CDB over a platform register transport, decodes the reply, and
// writes samples into the store.
//
// Transports live in transport_*.go, one per backend:
//
//	transport_cmisreg.go  EOS: a CmisSmbus (cmisReg) worker per op under diagnostic mode; the
//	                      only EOS transport until a native one lands on EOS 4.37.x (collector.go)
//	transport_sysfs.go    Cumulus: sx_core EEPROM sysfs tree (default on Cumulus)
//	transport_mlxreg.go   Cumulus: mstflint mlxreg (MCIA) per op
//	transport_sonic.go    SONiC: optoe EEPROM files (transport_optoe.go), else a platform-API worker per op
package collector

import "context"

// registerTransport reads/writes transceiver memory by (module, page, offset).
// It is an abstraction so a native register backend or a platform CLI can be
// swapped without touching the CDB logic. Each call is self-contained: a
// backend that needs exclusive device state for an access (cmisReg's
// diagnostic mode) acquires and releases it inside the call, so callers never
// hold platform state across a round trip. A backend that can run a whole CDB
// conversation as one task additionally implements cdbTransport (cdb.go).
type registerTransport interface {
	read(ctx context.Context, module, page, offset, length int) ([]byte, error)
	write(ctx context.Context, module, page, offset int, data []byte) error
}

// transportError marks a register read/write failure (retryable at the CDB layer).
type transportError struct{ msg string }

func (e *transportError) Error() string { return e.msg }
