package model

import "time"

// StateDump is the contents of the on-disk state store
// (zf-gnmi-data/state.db): the event-log cursors and operator-set interface
// modes that survive a restart. Path is empty when the daemon runs without a
// store.
type StateDump struct {
	Path         string              `json:"path"`
	Cursors      []CursorEntry       `json:"cursors"`
	Modes        []ModeEntry         `json:"modes"`
	AutoShutdown []AutoShutdownEntry `json:"auto_shutdown"`
	Onboarded    []OnboardedEntry    `json:"onboarded"`
}

// OnboardedEntry is one module serial in the managed-mode onboarding ledger.
type OnboardedEntry struct {
	Serial     string    `json:"serial"`
	Interface  string    `json:"interface"`
	PartNumber string    `json:"part_number"`
	At         time.Time `json:"at"`
	LastSeen   time.Time `json:"last_seen"`
	Canceled   bool      `json:"canceled,omitempty"`
	Adopted    bool      `json:"adopted,omitempty"`
	Failed     bool      `json:"failed,omitempty"`
	Reason     string    `json:"reason,omitempty"`
}

// AutoShutdownEntry is one persisted operator-set desired auto-shutdown
// setting.
type AutoShutdownEntry struct {
	Interface string       `json:"interface"`
	Desired   AutoShutdown `json:"desired"`
}

// CursorEntry is one persisted event-log cursor: the last event-log id read for
// a module's log, and the module serials it was read from. RemoteSerial is set
// only for a remote-target cursor whose far-end serial was known.
type CursorEntry struct {
	Interface    string `json:"interface"`
	Target       string `json:"target"`
	Module       int    `json:"module"`
	UID          int    `json:"uid"`
	Serial       string `json:"serial"`
	RemoteSerial string `json:"remote_serial,omitempty"`
}

// ModeEntry is one persisted operator-set interface mode.
type ModeEntry struct {
	Interface string        `json:"interface"`
	Mode      OperationMode `json:"mode"`
}
