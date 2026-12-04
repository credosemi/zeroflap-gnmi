package model

import (
	"encoding/hex"
	"fmt"
)

// Firmware-update jobs. One job runs the whole per-module pipeline for its
// request; run and commit are disruptive and need the interface in debug, a
// download alone is not.
const (
	// OpFirmwareUpdate downloads an image into the inactive bank and, as the
	// request asks, runs and commits it.
	OpFirmwareUpdate OpKind = "firmware-update"
	// OpFirmwareRunImage runs the inactive bank's image (CDB Run Image).
	OpFirmwareRunImage OpKind = "firmware-run-image"
	// OpFirmwareCommit commits the running image as the boot image.
	OpFirmwareCommit OpKind = "firmware-commit"
)

// FirmwareRequest is what a firmware job is asked to do on each module in its
// scope.
type FirmwareRequest struct {
	// Image is the SHA-256 (hex) of a cached image (OpFirmwareUpdate only).
	Image string `json:"image,omitempty"`
	// Run and Commit extend an update past the download.
	Run    bool `json:"run,omitempty"`
	Commit bool `json:"commit,omitempty"`
	// Force downloads even when the module already runs and has committed the
	// image's version.
	Force bool `json:"force,omitempty"`
	// Remote targets the far end(s) instead of the local module (opt-in).
	// Module, when set, picks one far-end module; nil means every far end.
	Remote bool `json:"remote,omitempty"`
	Module *int `json:"module,omitempty"`
}

// Check validates the request for op.
func (r *FirmwareRequest) Check(op OpKind) error {
	switch op {
	case OpFirmwareUpdate:
		if b, err := hex.DecodeString(r.Image); err != nil || len(b) != 32 {
			return fmt.Errorf("firmware update needs the image's SHA-256 (64 hex digits), got %q", r.Image)
		}
		if r.Commit && !r.Run {
			return fmt.Errorf("commit needs run: an image is committed after it runs")
		}
	case OpFirmwareRunImage, OpFirmwareCommit:
		if r.Image != "" || r.Run || r.Commit || r.Force {
			return fmt.Errorf("%s takes no image or options", op)
		}
	default:
		return fmt.Errorf("%s is not a firmware operation", op)
	}
	if r.Module != nil && (!r.Remote || *r.Module < 0) {
		return fmt.Errorf("a module is only chosen among far ends (remote)")
	}
	return nil
}

// Disruptive reports whether a job doing op with this request can take a link
// down: running a new image resets the module; committing is grouped with it.
// A download alone writes the inactive bank and is not.
func (r FirmwareRequest) Disruptive(op OpKind) bool {
	return op != OpFirmwareUpdate || r.Run || r.Commit
}

// Target is the request's link end: "Remote" for far ends, else "Local".
func (r FirmwareRequest) Target() string {
	if r.Remote {
		return "Remote"
	}
	return "Local"
}

// Uncommitted reports whether the module runs an image other than the one it
// boots next: it falls back on its next reset unless committed.
func (f FirmwareInfo) Uncommitted() bool {
	return f.Operational != "" && f.Administrative != "" && f.Operational != f.Administrative
}
