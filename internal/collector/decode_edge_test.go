package collector

import (
	"encoding/binary"
	"testing"
)

// The decoder applies bit-level transforms with several special cases (floors,
// zero sentinels, signed temperature, packed BER, rating thresholds). These
// tests pin the boundaries the happy-path decode test does not reach.

func TestDecodeOpticalPowerFloorAndTxOmitted(t *testing.T) {
	be := binary.BigEndian
	rlp := buildTestRLP()
	be.PutUint16(rlp[44:46], 0)   // rx min raw 0 -> -40 dBm floor
	be.PutUint16(rlp[46:48], 0)   // rx max raw 0 -> -40 dBm floor
	be.PutUint16(rlp[108:110], 0) // tx min raw 0 -> omitted
	be.PutUint16(rlp[110:112], 0) // tx max raw 0 -> omitted
	tel := decodeTelemetry(rlp, false, true, 0)

	if tel.OpticalRxPowerMin == nil || *tel.OpticalRxPowerMin != -40 {
		t.Errorf("OpticalRxPowerMin = %v, want -40 floor", tel.OpticalRxPowerMin)
	}
	if tel.OpticalRxPowerMax == nil || *tel.OpticalRxPowerMax != -40 {
		t.Errorf("OpticalRxPowerMax = %v, want -40 floor", tel.OpticalRxPowerMax)
	}
	if tel.OpticalTxPowerMin != nil || tel.OpticalTxPowerMax != nil {
		t.Error("optical Tx power should be nil when the raw reading is 0")
	}
}

func TestDecodeZeroSNRLTPMPI(t *testing.T) {
	be := binary.BigEndian
	rlp := buildTestRLP()
	be.PutUint16(rlp[30:32], 0) // SNR 0
	be.PutUint16(rlp[32:34], 0) // LTP 0
	rlp[29] = 0                 // MPI raw 0
	tel := decodeTelemetry(rlp, false, true, 0)

	if tel.SNR == nil || *tel.SNR != 0 {
		t.Errorf("SNR = %v, want 0", tel.SNR)
	}
	if tel.LTP == nil || *tel.LTP != 0 {
		t.Errorf("LTP = %v, want 0", tel.LTP)
	}
	if tel.MPI == nil || *tel.MPI != 0 {
		t.Errorf("MPI = %v, want 0 (raw 0 is special-cased, not run through the formula)", tel.MPI)
	}
}

func TestDecodeNegativeTemperature(t *testing.T) {
	rlp := buildTestRLP()
	raw := int16(-10 * 256) // -10.0 C, stored as a signed 16-bit value
	binary.BigEndian.PutUint16(rlp[40:42], uint16(raw))
	tel := decodeTelemetry(rlp, false, true, 0)
	if tel.Temperature == nil {
		t.Fatal("Temperature = nil")
	}
	approx(t, "Temperature", *tel.Temperature, -10.0, 0.01)
}

func TestDecodePreFecBerEncoding(t *testing.T) {
	cases := []struct {
		man, exp uint16
		want     float64
	}{
		{125, 16, 1.25e-6}, // 125 * 10^(16-24)
		{0, 20, 0},         // zero mantissa -> 0 regardless of exponent
		{2047, 24, 2047},   // max mantissa, exp 24 -> 10^0
	}
	for _, c := range cases {
		rlp := buildTestRLP()
		binary.BigEndian.PutUint16(rlp[48:50], c.man|c.exp<<11)
		tel := decodeTelemetry(rlp, false, true, 0)
		if tel.PreFecBer == nil {
			t.Fatalf("PreFecBer nil for man=%d exp=%d", c.man, c.exp)
		}
		approx(t, "PreFecBer", *tel.PreFecBer, c.want, c.want*1e-6+1e-12)
	}
}

func TestDecodePreFecBerMasksExtraBits(t *testing.T) {
	// All-ones must clamp to the 11-bit mantissa and 5-bit exponent fields.
	rlp := buildTestRLP()
	binary.BigEndian.PutUint16(rlp[48:50], 0xFFFF) // man=0x7FF (2047), exp=0x1F (31)
	tel := decodeTelemetry(rlp, false, true, 0)
	approx(t, "PreFecBer", *tel.PreFecBer, 2047e7, 1e3) // 2047 * 10^(31-24)
}

func TestDecodeRatingBoundary(t *testing.T) {
	be := binary.BigEndian
	// rs <= 60 populates the category from the mask; rs > 60 reports NULL.
	low := buildTestRLP()
	low[3] = 60
	be.PutUint16(low[1:3], 1<<4) // SNR bit
	if got := decodeTelemetry(low, false, true, 0).LowestCategory(); got != "SNR" {
		t.Errorf("rs=60 LowestCategory = %q, want SNR", got)
	}
	high := buildTestRLP()
	high[3] = 61
	be.PutUint16(high[1:3], 1<<4)
	if got := decodeTelemetry(high, false, true, 0).LowestCategory(); got != "" {
		t.Errorf("rs=61 LowestCategory = %q, want empty (NULL)", got)
	}
}

func TestDecodeAllRatingCategories(t *testing.T) {
	rlp := buildTestRLP()
	rlp[3] = 10
	binary.BigEndian.PutUint16(rlp[1:3], 0x7F) // all 7 category bits set
	got := decodeTelemetry(rlp, false, true, 0).LowestCategory()
	want := "LINK_DOWN_COUNTER,FEC_BIN_COUNTER,PRE_FEC_BER,MPI,SNR,EYE_HEIGHT,FLAGS"
	if got != want {
		t.Errorf("LowestCategory = %q, want %q", got, want)
	}
}
