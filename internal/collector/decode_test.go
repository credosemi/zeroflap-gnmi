package collector

import (
	"encoding/binary"
	"math"
	"strings"
	"testing"

	"github.com/credosemi/zf-gnmi/internal/model"
)

// buildTestRLP creates a deterministic telemetry RLP with known field values so
// the decoder's offsets and transforms can be asserted exactly.
func buildTestRLP() []byte {
	be := binary.BigEndian
	rlp := make([]byte, 112)
	rlp[0] = 0x01 // link up
	be.PutUint16(rlp[1:3], 0)
	rlp[3] = 95 // rating score
	copy(rlp[4:20], []byte("CREDOTEST0000001"))

	be.PutUint16(rlp[20:22], 7)    // link-down counter
	be.PutUint32(rlp[22:26], 3600) // link-up time
	rlp[26] = 0                    // module flag
	rlp[27] = 1                    // optical power flag
	rlp[28] = 2                    // optical laser bias flag
	rlp[29] = 128                  // mpi raw

	be.PutUint16(rlp[30:32], 25*256) // SNR 25.0
	be.PutUint16(rlp[32:34], 12*256) // LTP 12.0
	be.PutUint16(rlp[34:36], 200)    // eye 1
	be.PutUint16(rlp[36:38], 205)    // eye 2
	be.PutUint16(rlp[38:40], 210)    // eye 3
	be.PutUint16(rlp[40:42], 45*256) // temp 45.0
	be.PutUint16(rlp[42:44], 33000)  // 3.3 V
	be.PutUint16(rlp[44:46], 6310)   // rx min ~ -2 dBm
	be.PutUint16(rlp[46:48], 7940)   // rx max ~ -1 dBm

	be.PutUint16(rlp[48:50], 100|16<<11) // pre-FEC BER = 100 * 10^(16-24) = 1e-6
	be.PutUint32(rlp[50:54], 0)          // post-FEC errors

	be.PutUint64(rlp[54:62], 1_000_000) // fec bin0
	off := 62
	for i := 1; i < 8; i++ {
		be.PutUint32(rlp[off:off+4], uint32(i))
		off += 4
	}
	for i := 8; i < 16; i++ {
		be.PutUint16(rlp[off:off+2], uint16(i))
		off += 2
	}

	rlp[106] = 3                     // data path id
	rlp[107] = 0x1f                  // detection status
	be.PutUint16(rlp[108:110], 8130) // tx min ~ -0.9 dBm
	be.PutUint16(rlp[110:112], 9120) // tx max ~ -0.4 dBm
	return rlp
}

func approx(t *testing.T, name string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Errorf("%s = %v, want %v (±%v)", name, got, want, tol)
	}
}

func TestDecodeTelemetryMedia(t *testing.T) {
	tel := decodeTelemetry(buildTestRLP(), false, true, 3)

	if tel.Target != "Local" || tel.Side != "Media" || tel.Dport != 3 {
		t.Errorf("identity = %s/%s/%d, want Local/Media/3", tel.Target, tel.Side, tel.Dport)
	}
	if !tel.LinkStatus {
		t.Fatal("LinkStatus = false, want true")
	}
	if tel.RatingScore == nil || *tel.RatingScore != 95 {
		t.Errorf("RatingScore = %v, want 95", tel.RatingScore)
	}
	if got := tel.LowestCategory(); got != "" {
		t.Errorf("LowestCategory = %q, want empty (NULL)", got)
	}
	if tel.SerialNumber == nil || *tel.SerialNumber != "CREDOTEST0000001" {
		t.Errorf("SerialNumber = %v, want CREDOTEST0000001", tel.SerialNumber)
	}
	if tel.LinkDownCounter == nil || *tel.LinkDownCounter != 7 {
		t.Errorf("LinkDownCounter = %v, want 7", tel.LinkDownCounter)
	}
	if tel.LinkUpTime == nil || *tel.LinkUpTime != 3600 {
		t.Errorf("LinkUpTime = %v, want 3600", tel.LinkUpTime)
	}
	if tel.OpticalPowerFlag == nil || *tel.OpticalPowerFlag != 1 {
		t.Errorf("OpticalPowerFlag = %v, want 1", tel.OpticalPowerFlag)
	}
	if tel.OpticalLaserBiasFlag == nil || *tel.OpticalLaserBiasFlag != 2 {
		t.Errorf("OpticalLaserBiasFlag = %v, want 2", tel.OpticalLaserBiasFlag)
	}
	if tel.MPI == nil {
		t.Fatal("MPI = nil, want set for media")
	}
	approx(t, "MPI", *tel.MPI, 0.876, 0.001)
	if tel.SNR == nil {
		t.Fatal("SNR = nil")
	}
	approx(t, "SNR", *tel.SNR, 25.0, 0.01)
	if tel.LTP == nil {
		t.Fatal("LTP = nil")
	}
	approx(t, "LTP", *tel.LTP, 12.0, 0.01)
	if len(tel.EyeHeight) != 3 || tel.EyeHeight[0] != 200 || tel.EyeHeight[1] != 205 || tel.EyeHeight[2] != 210 {
		t.Errorf("EyeHeight = %v, want [200 205 210]", tel.EyeHeight)
	}
	approx(t, "Temperature", *tel.Temperature, 45.0, 0.01)
	approx(t, "Voltage", *tel.Voltage, 3.3, 0.01)
	approx(t, "OpticalRxPowerMin", *tel.OpticalRxPowerMin, -2.0, 0.05)
	approx(t, "OpticalRxPowerMax", *tel.OpticalRxPowerMax, -1.0, 0.05)
	approx(t, "OpticalTxPowerMin", *tel.OpticalTxPowerMin, -0.9, 0.05)
	approx(t, "OpticalTxPowerMax", *tel.OpticalTxPowerMax, -0.4, 0.05)
	if tel.PreFecBer == nil {
		t.Fatal("PreFecBer = nil")
	}
	approx(t, "PreFecBer", *tel.PreFecBer, 1e-6, 1e-9)
	if tel.PostFecErrors == nil || *tel.PostFecErrors != 0 {
		t.Errorf("PostFecErrors = %v, want 0", tel.PostFecErrors)
	}
	if len(tel.FecHistogram) != 16 || tel.FecHistogram[0] != 1_000_000 {
		t.Errorf("FecHistogram[0] = %v, want 1000000 (len %d)", tel.FecHistogram, len(tel.FecHistogram))
	}
	if tel.ShuffleDataPathID == nil || *tel.ShuffleDataPathID != 3 {
		t.Errorf("ShuffleDataPathID = %v, want 3", tel.ShuffleDataPathID)
	}
	if tel.ShuffleIbDetectionStatus == nil || *tel.ShuffleIbDetectionStatus != "0x1f" {
		t.Errorf("ShuffleIbDetectionStatus = %v, want 0x1f", tel.ShuffleIbDetectionStatus)
	}
}

func TestDecodeTelemetryHostOmitsOptical(t *testing.T) {
	tel := decodeTelemetry(buildTestRLP(), true, false, 1)

	if tel.Target != "Remote" || tel.Side != "Host" {
		t.Errorf("identity = %s/%s, want Remote/Host", tel.Target, tel.Side)
	}
	if tel.OpticalPowerFlag != nil || tel.OpticalLaserBiasFlag != nil || tel.MPI != nil {
		t.Error("optical flags/MPI should be nil on host side")
	}
	if tel.OpticalRxPowerMin != nil || tel.OpticalTxPowerMin != nil {
		t.Error("optical power should be nil on host side")
	}
	if tel.SNR == nil || tel.Temperature == nil || tel.Voltage == nil {
		t.Error("SNR/Temperature/Voltage should be set regardless of side")
	}
}

func TestDecodeTelemetryLinkDown(t *testing.T) {
	rlp := buildTestRLP()
	rlp[0] = 0x00 // link down
	tel := decodeTelemetry(rlp, false, true, 0)

	if tel.LinkStatus {
		t.Error("LinkStatus = true, want false")
	}
	if tel.RatingScore != nil || tel.SNR != nil || tel.SerialNumber != nil {
		t.Error("no metrics should be decoded when the link is down")
	}
}

func TestDecodeLowestRatingCategory(t *testing.T) {
	rlp := buildTestRLP()
	rlp[3] = 40                                     // low rating -> category populated
	binary.BigEndian.PutUint16(rlp[1:3], 1<<2|1<<4) // PRE_FEC_BER + SNR
	tel := decodeTelemetry(rlp, false, true, 0)

	if got := tel.LowestCategory(); got != "PRE_FEC_BER,SNR" {
		t.Errorf("LowestCategory = %q, want PRE_FEC_BER,SNR", got)
	}
}

func flagBitMap(tel *model.Telemetry) map[string]bool {
	out := make(map[string]bool, len(tel.FlagBits))
	for _, f := range tel.FlagBits {
		out[f.Name] = f.Set
	}
	return out
}

func TestDecodeFlagBits(t *testing.T) {
	rlp := buildTestRLP()
	// Bits 0 and 5 of the module register, as CMIS numbers them: temp high
	// alarm, vcc low alarm. Bit 7 (vcc low warning) stays clear,
	// so a decode reading from the top bit down would get both wrong.
	rlp[26] = 0x21
	tel := decodeTelemetry(rlp, false, true, 0)

	// 8 module bits + 8 optical power + the 4 named laser bias bits.
	if len(tel.FlagBits) != 20 {
		t.Fatalf("len(FlagBits) = %d, want 20", len(tel.FlagBits))
	}
	bits := flagBitMap(tel)
	// rlp[27] is 1 (bit 0) and rlp[28] is 2 (bit 1).
	for name, want := range map[string]bool{
		"module_flag_temp_high_alarm":            true,
		"module_flag_vcc_low_alarm":              true,
		"module_flag_temp_low_alarm":             false,
		"module_flag_vcc_low_warning":            false,
		"optical_power_flag_tx_high_alarm":       true,
		"optical_power_flag_rx_low_warning":      false,
		"optical_laser_bias_flag_tx_low_alarm":   true,
		"optical_laser_bias_flag_tx_high_alarm":  false,
		"optical_laser_bias_flag_tx_low_warning": false,
	} {
		if got, ok := bits[name]; !ok {
			t.Errorf("%s missing from FlagBits", name)
		} else if got != want {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
}

func TestDecodeFlagBitsHostHasModuleOnly(t *testing.T) {
	tel := decodeTelemetry(buildTestRLP(), true, false, 1)

	if len(tel.FlagBits) != 8 {
		t.Fatalf("len(FlagBits) = %d, want 8 (module register only)", len(tel.FlagBits))
	}
	for _, f := range tel.FlagBits {
		if !strings.HasPrefix(f.Name, "module_flag_") {
			t.Errorf("host side carries %s, want module_flag_* only", f.Name)
		}
	}
}

func TestDecodeFlagBitsLinkDown(t *testing.T) {
	rlp := buildTestRLP()
	rlp[0] = 0x00
	if tel := decodeTelemetry(rlp, false, true, 0); tel.FlagBits != nil {
		t.Errorf("FlagBits = %v, want none when the link is down", tel.FlagBits)
	}
}
