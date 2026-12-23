package collector

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// TestESDV1CommandAndReply: a 0.9 module gets CMD 0x8030 with an empty LPL, and
// the reply decodes into the status and each lane's code; 0.9 has no lane map.
func TestESDV1CommandAndReply(t *testing.T) {
	f := newFakeTransport()
	f.mod.ESDFail = true
	res, err := newModuleSession(f, 0, cableInfo{tlmVersion: 1}).esdDiagnostic(context.Background())
	if err != nil {
		t.Fatalf("esdDiagnostic: %v", err)
	}
	if id := int(f.lastCmd[0])<<8 | int(f.lastCmd[1]); id != cmdESDV1 {
		t.Errorf("CMDID = %#04x, want %#04x", id, cmdESDV1)
	}
	if f.lastCmd[4] != 0 {
		t.Errorf("LPL length = %d, want 0", f.lastCmd[4])
	}
	if res.TelemetryVersion != 1 || res.Status != 0x00 {
		t.Errorf("version/status = %d/%#02x, want 1/0x00", res.TelemetryVersion, res.Status)
	}
	wantHost := []byte{0x10, 0x10, 0x04, 0x10, 0x10, 0x10, 0x10, 0x10}
	wantMedia := []byte{1, 1, 1, 1, 1, 0x10, 1, 1}
	if !bytes.Equal(res.Host, wantHost) || !bytes.Equal(res.Media, wantMedia) {
		t.Errorf("host/media = % x / % x, want % x / % x", res.Host, res.Media, wantHost, wantMedia)
	}
	if res.HostRx != nil || res.MediaRx != nil {
		t.Errorf("0.9 read a lane map: % x / % x", res.HostRx, res.MediaRx)
	}
	if f.mod.ESDCount != 1 {
		t.Errorf("ESD commands = %d, want 1", f.mod.ESDCount)
	}
}

// TestESDV2CommandAndLaneMap: a 1.0 module gets CMD 0x8040 (0x8030 is its far
// end's Get FW Info), after its lane map is read from page 0xEA.
func TestESDV2CommandAndLaneMap(t *testing.T) {
	f := newFakeTransport()
	f.v2 = true
	f.mod.SetESDLaneMap()
	res, err := newModuleSession(f, 0, cableInfo{tlmVersion: 2}).esdDiagnostic(context.Background())
	if err != nil {
		t.Fatalf("esdDiagnostic: %v", err)
	}
	if len(f.cmds) != 1 || f.cmds[0] != cmdESDV2 {
		t.Errorf("CDB commands = %#04x, want only %#04x", f.cmds, cmdESDV2)
	}
	// A working link: status 0x00, every host lane input signal (0x10), every
	// media lane success, as hardware reports.
	if res.TelemetryVersion != 2 || res.Status != 0x00 {
		t.Errorf("version/status = %d/%#02x, want 2/0x00", res.TelemetryVersion, res.Status)
	}
	if !bytes.Equal(res.Host, bytes.Repeat([]byte{0x10}, 8)) || !bytes.Equal(res.Media, bytes.Repeat([]byte{1}, 8)) {
		t.Errorf("host/media = % x / % x, want every host lane 10, every media lane 01", res.Host, res.Media)
	}
	wantHostRx := []byte{0, 1, 2, 3, 4, 5, 6, 7}
	wantMediaRx := []byte{0x20, 0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0x27}
	if !bytes.Equal(res.HostRx, wantHostRx) || !bytes.Equal(res.MediaRx, wantMediaRx) {
		t.Errorf("host-rx/media-rx = % x / % x, want % x / % x", res.HostRx, res.MediaRx, wantHostRx, wantMediaRx)
	}
	if line := esdLine(res); !strings.Contains(line, "status 0x00") || !strings.Contains(line, "host-rx") {
		t.Errorf("job log line = %q", line)
	}
}

// TestESDCommandFails: a module that rejects the command fails the check
// instead of reporting a decoded result.
func TestESDCommandFails(t *testing.T) {
	f := newFakeTransport()
	st := byte(0x41) // CMDID unknown
	f.statusOverride = &st
	if _, err := newModuleSession(f, 0, cableInfo{tlmVersion: 1}).esdDiagnostic(context.Background()); err == nil {
		t.Fatal("esdDiagnostic succeeded on a rejected command")
	}
}
