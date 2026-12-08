package model

import "time"

// FirmwareInfo mirrors the firmware image status decoded from the Credo CDB Get
// FW Info RLP (command 0x0100 local / 0x8100 remote). A module carries two
// alternating images, A and B, plus a separate Boot image. The status flags mark
// one of the A/B pair operational (the image running right now) and one
// administrative (the committed image the module boots next); they usually match
// and differ only while an update is staged. Absent images are left blank.
type FirmwareInfo struct {
	// StatusFlags is the raw firmware-status byte (RLP byte 0). Bit 0x01/0x02
	// mark image A operational/administrative; 0x10/0x20 mark image B.
	StatusFlags int `json:"status_flags"`
	// ImageA/ImageB/ImageBoot are "major.minor.build" revisions, or "" when the
	// image-information bitmap reports the image absent.
	ImageA    string `json:"image_a,omitempty"`
	ImageB    string `json:"image_b,omitempty"`
	ImageBoot string `json:"image_boot,omitempty"`
	// Operational is the running image ("a" or "b"), Administrative the committed
	// one. "" when the status flags do not identify a role.
	Operational    string `json:"operational,omitempty"`
	Administrative string `json:"administrative,omitempty"`
}

// FirmwareSample is one firmware reading tagged with the module it was read from
// (interface, target, module — firmware has no dport or side dimension) and the
// local module fingerprint (part number + serial) it was captured for. It is
// read when a module is first seen, when a far end comes back, on demand, and
// after each module of a firmware job, so it changes far less often than
// telemetry.
type FirmwareSample struct {
	Interface  string        // native interface name (e.g. swp1)
	Target     string        // "Local" or "Remote"
	Module     int           // module at that target end: 0 for local; 0..remotes-1 for remote
	Mode       OperationMode // interface operation_mode at read time
	UpdatedAt  time.Time     // when the collector last read this link's firmware
	PartNumber string        // local module CMIS part number this reading was captured for
	Serial     string        // local module CMIS serial this reading was captured for
	Firmware   FirmwareInfo
}
