package collector

import (
	"context"
	"encoding/binary"
	"math"
	"testing"
)

// buildTestRLPv2 builds a telemetry 2.x reply (offsets = register - 136).
func buildTestRLPv2() []byte {
	be := binary.BigEndian
	rlp := make([]byte, 120)
	rlp[0] = 0x01 // link up
	rlp[3] = 95   // rating score
	copy(rlp[4:20], []byte("CREDOTEST0000002"))
	be.PutUint16(rlp[20:22], 7)    // link-down counter
	be.PutUint32(rlp[22:26], 3600) // link-up time
	rlp[27] = 1                    // optical power flag
	rlp[28] = 2                    // optical laser bias flag
	rlp[29] = 0xEE                 // reg 165: reserved in 2.x, must be ignored

	be.PutUint16(rlp[30:32], 25*256)                // SNR 25.0
	be.PutUint16(rlp[32:34], 12*256)                // LTP 12.0
	be.PutUint16(rlp[34:36], 200)                   // eye 1
	be.PutUint16(rlp[36:38], 205)                   // eye 2
	be.PutUint16(rlp[38:40], 210)                   // eye 3
	be.PutUint16(rlp[40:42], 45*256)                // temp 45.0
	be.PutUint16(rlp[42:44], 33000)                 // 3.3 V
	be.PutUint16(rlp[44:46], 10000)                 // rx min = 1 mW = 0 dBm
	be.PutUint16(rlp[46:48], 0)                     // rx max: no reading -> -40 dBm
	be.PutUint16(rlp[48:50], 10000)                 // reg 184 tx min = 0 dBm
	be.PutUint16(rlp[50:52], 0)                     // reg 186 tx max: no reading -> -40 dBm
	be.PutUint16(rlp[52:54], 650)                   // reg 188 MPI raw -> 0.65
	be.PutUint16(rlp[54:56], uint16(0x10000-2*256)) // reg 190 laser temp -2.0 C

	be.PutUint16(rlp[62:64], 100|16<<11) // reg 198 pre-FEC BER = 1e-6
	be.PutUint32(rlp[64:68], 42)         // reg 200 post-FEC errors

	be.PutUint64(rlp[68:76], 1_000_000) // reg 204 fec bin0
	off := 76
	for i := 1; i < 8; i++ {
		be.PutUint32(rlp[off:off+4], uint32(i))
		off += 4
	}
	for i := 8; i < 16; i++ {
		be.PutUint16(rlp[off:off+2], uint16(i))
		off += 2
	}
	return rlp
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestDecodeTelemetryV2Layout(t *testing.T) {
	tel := decodeTelemetryV2(buildTestRLPv2(), false, true, 1)
	if !tel.LinkStatus || *tel.RatingScore != 95 || *tel.SerialNumber != "CREDOTEST0000002" {
		t.Fatalf("header = %+v", tel)
	}
	if *tel.LinkDownCounter != 7 || *tel.SNR != 25 || *tel.Temperature != 45 || !near(*tel.Voltage, 3.3) {
		t.Errorf("shared fields: down=%d snr=%v temp=%v volt=%v", *tel.LinkDownCounter, *tel.SNR, *tel.Temperature, *tel.Voltage)
	}
	if !near(*tel.MPI, 0.65) {
		t.Errorf("MPI = %v, want 0.65 (u16 at reg 188 / 1000; reg 165 ignored)", *tel.MPI)
	}
	if tel.LaserTemperature == nil || *tel.LaserTemperature != -2 {
		t.Errorf("LaserTemperature = %v, want -2 (signed 1/256 C)", tel.LaserTemperature)
	}
	if *tel.OpticalTxPowerMin != 0 || *tel.OpticalTxPowerMax != -40 {
		t.Errorf("tx min/max = %v/%v, want 0 / -40 (floor)", *tel.OpticalTxPowerMin, *tel.OpticalTxPowerMax)
	}
	if *tel.OpticalRxPowerMin != 0 || *tel.OpticalRxPowerMax != -40 {
		t.Errorf("rx min/max = %v/%v, want 0 / -40", *tel.OpticalRxPowerMin, *tel.OpticalRxPowerMax)
	}
	if !near(*tel.PreFecBer, 1e-6) || *tel.PostFecErrors != 42 {
		t.Errorf("pre/post FEC = %v / %d, want 1e-6 / 42", *tel.PreFecBer, *tel.PostFecErrors)
	}
	if tel.FecHistogram[0] != 1_000_000 || tel.FecHistogram[7] != 7 || tel.FecHistogram[15] != 15 {
		t.Errorf("fec bins = %v", tel.FecHistogram)
	}
	if tel.ShuffleDataPathID != nil || tel.ShuffleIbDetectionStatus != nil {
		t.Error("2.x has no shuffle data-path fields; they must stay nil")
	}
}

func TestDecodeTelemetryV2HostSideOmitsMediaFields(t *testing.T) {
	tel := decodeTelemetryV2(buildTestRLPv2(), false, false, 0)
	if tel.MPI != nil || tel.LaserTemperature != nil || tel.OpticalTxPowerMin != nil || tel.OpticalPowerFlag != nil {
		t.Errorf("host side carried media-only fields: %+v", tel)
	}
}

func TestDecodeTelemetryV1Unchanged(t *testing.T) {
	tel := decodeTelemetry(buildTestRLP(), false, true, 3)
	if tel.LaserTemperature != nil {
		t.Error("1.x has no laser temperature")
	}
	if tel.ShuffleDataPathID == nil || *tel.ShuffleDataPathID != 3 {
		t.Errorf("1.x shuffle data-path id = %v, want 3", tel.ShuffleDataPathID)
	}
	if !near(*tel.MPI, 128.0/255*0.75+0.5) {
		t.Errorf("1.x MPI = %v, want the byte-165 formula", *tel.MPI)
	}
}

func TestTelemetrySessionUsesDialect(t *testing.T) {
	ctx := context.Background()

	v2 := newFakeTransport()
	v2.v2 = true
	sess := newModuleSession(v2, 0, cableInfo{tlmVersion: 2})
	tel, err := sess.telemetryOnce(ctx, true, true, 2)
	if err != nil {
		t.Fatalf("v2 telemetry: %v", err)
	}
	if got := int(v2.lastCmd[0])<<8 | int(v2.lastCmd[1]); got != cmdTelemetryV2 {
		t.Errorf("v2 telemetry CMDID = %#04x, want %#04x", got, cmdTelemetryV2)
	}
	if v2.lastCmd[8] != 1 || v2.lastCmd[9] != 1 || v2.lastCmd[10] != 2 {
		t.Errorf("v2 payload = % x, want remote=1 media=1 dport=2", v2.lastCmd[8:11])
	}
	if tel.LaserTemperature == nil {
		t.Error("v2 session did not use the 2.x decoder")
	}
	if tel.TelemetryVersion != 2 {
		t.Errorf("v2 sample TelemetryVersion = %d, want 2", tel.TelemetryVersion)
	}

	v1 := newFakeTransport()
	tel, err = newModuleSession(v1, 0, cableInfo{tlmVersion: 1}).telemetryOnce(ctx, false, true, 0)
	if err != nil {
		t.Fatalf("v1 telemetry: %v", err)
	}
	if tel.TelemetryVersion != 1 {
		t.Errorf("v1 sample TelemetryVersion = %d, want 1", tel.TelemetryVersion)
	}
	if got := int(v1.lastCmd[0])<<8 | int(v1.lastCmd[1]); got != cmdTelemetryV1 {
		t.Errorf("v1 telemetry CMDID = %#04x, want %#04x", got, cmdTelemetryV1)
	}
}

// TestResetCounterUsesDialect guards the false-success clear: on a 2.x module
// the reset must be 0x8002, never 0x8001 (a 2.x telemetry read).
func TestResetCounterUsesDialect(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		version int
		v2      bool
		want    int
	}{
		{1, false, cmdResetCounterV1},
		{2, true, cmdResetCounterV2},
	} {
		f := newFakeTransport()
		f.v2 = tc.v2
		if err := newModuleSession(f, 0, cableInfo{tlmVersion: tc.version}).resetCounterOnce(ctx, false, true, 0); err != nil {
			t.Fatalf("version %d reset: %v", tc.version, err)
		}
		if got := int(f.lastCmd[0])<<8 | int(f.lastCmd[1]); got != tc.want {
			t.Errorf("version %d reset CMDID = %#04x, want %#04x", tc.version, got, tc.want)
		}
	}
}

func TestV2TelemetryRejectsShortReply(t *testing.T) {
	f := newFakeTransport()
	f.v2 = true
	f.shortLen = 112 // a 1.x-sized reply is too short for the 2.x layout
	_, err := newModuleSession(f, 0, cableInfo{tlmVersion: 2}).telemetryOnce(context.Background(), false, true, 0)
	if _, ok := err.(*cdbError); !ok {
		t.Errorf("err = %v, want a cdbError for a 112-byte 2.x reply", err)
	}
}

// TestV1CommandOnV2ModuleFails confirms the fake models real 2.x firmware: a
// 1.x-only command gets a non-success status rather than a silent success.
func TestV1CommandOnV2ModuleFails(t *testing.T) {
	f := newFakeTransport()
	f.v2 = true
	_, err := newCDBSession(f, 0).telemetryOnce(context.Background(), false, true, 0) // 1.x session
	if _, ok := err.(*cdbError); !ok {
		t.Errorf("err = %v, want a CDB status error for 0x8000 on a 2.x module", err)
	}
}
