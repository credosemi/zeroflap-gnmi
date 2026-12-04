package collector

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/credosemi/zf-gnmi/internal/model"
)

// Each module alarm/warning register is a byte of conditions, named here from
// bit 0 up, following the CMIS module-flag layout (bit 0 = temp high alarm).
// Clients decoding the raw register values use the same numbering, so both
// sides call a bit the same thing. An empty name is a bit the register doesn't
// use.
var (
	moduleFlagBits = [8]string{
		"module_flag_temp_high_alarm",
		"module_flag_temp_low_alarm",
		"module_flag_temp_high_warning",
		"module_flag_temp_low_warning",
		"module_flag_vcc_high_alarm",
		"module_flag_vcc_low_alarm",
		"module_flag_vcc_high_warning",
		"module_flag_vcc_low_warning",
	}
	opticalPowerFlagBits = [8]string{
		"optical_power_flag_tx_high_alarm",
		"optical_power_flag_tx_low_alarm",
		"optical_power_flag_tx_high_warning",
		"optical_power_flag_tx_low_warning",
		"optical_power_flag_rx_high_alarm",
		"optical_power_flag_rx_low_alarm",
		"optical_power_flag_rx_high_warning",
		"optical_power_flag_rx_low_warning",
	}
	opticalLaserBiasFlagBits = [8]string{
		"optical_laser_bias_flag_tx_high_alarm",
		"optical_laser_bias_flag_tx_low_alarm",
		"optical_laser_bias_flag_tx_high_warning",
		"optical_laser_bias_flag_tx_low_warning",
	}
)

// appendFlagBits appends one FlagBit per named bit of reg, names[i] being bit i.
func appendFlagBits(out []model.FlagBit, reg byte, names [8]string) []model.FlagBit {
	for i, name := range names {
		if name == "" {
			continue
		}
		out = append(out, model.FlagBit{Name: name, Set: reg>>uint(i)&0x1 != 0})
	}
	return out
}

var categoryBits = []string{
	"LINK_DOWN_COUNTER",
	"FEC_BIN_COUNTER",
	"PRE_FEC_BER",
	"MPI",
	"SNR",
	"EYE_HEIGHT",
	"FLAGS",
}

// decodeTelemetry decodes a validated Credo telemetry 1.x RLP into
// model.Telemetry. Byte offsets and transforms follow the 1.x CDB reply layout;
// offsets are register minus 136.
func decodeTelemetry(rlp []byte, remote, media bool, dport int) *model.Telemetry {
	be := binary.BigEndian
	t := decodeTelemetryHead(rlp, remote, media, dport)
	if !t.LinkStatus {
		return t
	}

	mpi := rlp[29] // reg 165
	preFecBer := be.Uint16(rlp[48:50])
	postFecErrors := be.Uint32(rlp[50:54])
	fec := decodeFecBins(rlp[54:106])
	dataPathID := int64(rlp[106])
	detectionStatus := rlp[107]
	txPowerMin := be.Uint16(rlp[108:110])
	txPowerMax := be.Uint16(rlp[110:112])

	if media {
		if mpi == 0 {
			t.MPI = ptrF64(0)
		} else {
			t.MPI = ptrF64(float64(mpi)/255*0.75 + 0.5)
		}
		if txPowerMin > 0 {
			t.OpticalTxPowerMin = ptrF64(mwToDbm(float64(txPowerMin) / 10000))
		}
		if txPowerMax > 0 {
			t.OpticalTxPowerMax = ptrF64(mwToDbm(float64(txPowerMax) / 10000))
		}
	}

	t.PreFecBer = ptrF64(decodePreFecBer(preFecBer))
	t.PostFecErrors = ptrI64(int64(postFecErrors))
	t.FecHistogram = fec

	t.ShuffleDataPathID = &dataPathID
	ds := fmt.Sprintf("%#x", detectionStatus)
	t.ShuffleIbDetectionStatus = &ds
	return t
}

// decodeTelemetryV2 decodes a validated Credo telemetry 2.x RLP. Regs 136-183
// match 1.x; reg 165 is reserved, Tx power moves to 184/186, MPI becomes a u16
// at 188 scaled /1000, a laser temperature (s16, 1/256 C) is added at 190,
// Pre/Post-FEC move to 198/200 and the FEC bins to 204-255. The shuffle
// data-path fields are gone.
func decodeTelemetryV2(rlp []byte, remote, media bool, dport int) *model.Telemetry {
	be := binary.BigEndian
	t := decodeTelemetryHead(rlp, remote, media, dport)
	if !t.LinkStatus {
		return t
	}

	txPowerMin := be.Uint16(rlp[48:50])    // reg 184
	txPowerMax := be.Uint16(rlp[50:52])    // reg 186
	mpi := be.Uint16(rlp[52:54])           // reg 188
	laserTemp := be.Uint16(rlp[54:56])     // reg 190
	preFecBer := be.Uint16(rlp[62:64])     // reg 198
	postFecErrors := be.Uint32(rlp[64:68]) // reg 200

	if media {
		if mpi == 0 {
			t.MPI = ptrF64(0)
		} else {
			t.MPI = ptrF64(float64(mpi) / 1000)
		}
		// 2.x floors a zero (or no) Tx reading at -40 dBm, as Rx always was.
		t.OpticalTxPowerMin = ptrF64(dbmOrFloor(txPowerMin))
		t.OpticalTxPowerMax = ptrF64(dbmOrFloor(txPowerMax))
		t.LaserTemperature = ptrF64(float64(int16(laserTemp)) / 256)
	}

	t.PreFecBer = ptrF64(decodePreFecBer(preFecBer))
	t.PostFecErrors = ptrI64(int64(postFecErrors))
	t.FecHistogram = decodeFecBins(rlp[68:120])
	return t
}

// decodeTelemetryHead decodes the part of the telemetry RLP shared by 1.x and
// 2.x (regs 136-183): link status, rating, serial, link counters, flags, SNR,
// LTP, eye heights, module temperature, voltage and Rx power. A link that is down
// carries nothing else.
func decodeTelemetryHead(rlp []byte, remote, media bool, dport int) *model.Telemetry {
	be := binary.BigEndian
	t := &model.Telemetry{
		Target:     boolPick(remote, "Remote", "Local"),
		Side:       boolPick(media, "Media", "Host"),
		Dport:      dport,
		LinkStatus: rlp[0]&0x1 != 0,
	}
	if !t.LinkStatus {
		return t
	}

	lrcMask := be.Uint16(rlp[1:3])
	rs := int64(rlp[3])
	t.RatingScore = &rs
	if rs <= 60 {
		var cats []string
		for i := 0; i < 7; i++ {
			if lrcMask>>uint(i)&0x1 != 0 {
				cats = append(cats, categoryBits[i])
			}
		}
		if cats == nil {
			cats = []string{}
		}
		t.LowestRatingCategory, _ = json.Marshal(cats)
	} else {
		t.LowestRatingCategory, _ = json.Marshal("NULL")
	}

	sn := decodeSerial(rlp[4:20])
	t.SerialNumber = &sn
	t.LinkDownCounter = ptrI64(int64(be.Uint16(rlp[20:22])))
	t.LinkUpTime = ptrI64(int64(be.Uint32(rlp[22:26])))
	t.ModuleFlag = ptrI64(int64(rlp[26]))
	t.FlagBits = appendFlagBits(nil, rlp[26], moduleFlagBits)
	if media {
		t.OpticalPowerFlag = ptrI64(int64(rlp[27]))
		t.OpticalLaserBiasFlag = ptrI64(int64(rlp[28]))
		t.FlagBits = appendFlagBits(t.FlagBits, rlp[27], opticalPowerFlagBits)
		t.FlagBits = appendFlagBits(t.FlagBits, rlp[28], opticalLaserBiasFlagBits)
	}

	snr := be.Uint16(rlp[30:32])
	ltp := be.Uint16(rlp[32:34])
	t.SNR = ptrF64(zeroOr(snr == 0, float64(snr)/256))
	t.LTP = ptrF64(zeroOr(ltp == 0, float64(ltp)/256))
	// One eye opening per modulation level (PAM4 -> 3 eyes), not per lane.
	t.EyeHeight = []int64{int64(be.Uint16(rlp[34:36])), int64(be.Uint16(rlp[36:38])), int64(be.Uint16(rlp[38:40]))}

	t.Temperature = ptrF64(float64(int16(be.Uint16(rlp[40:42]))) / 256)
	t.Voltage = ptrF64(float64(be.Uint16(rlp[42:44])) / 10000)

	if media {
		t.OpticalRxPowerMin = ptrF64(dbmOrFloor(be.Uint16(rlp[44:46])))
		t.OpticalRxPowerMax = ptrF64(dbmOrFloor(be.Uint16(rlp[46:48])))
	}
	return t
}

// decodePreFecBer decodes the Pre-FEC BER mantissa/exponent: 11-bit mantissa,
// 5-bit exponent, value = mantissa * 10^(exp-24).
func decodePreFecBer(raw uint16) float64 {
	man := float64(raw & 0x7FF)
	exp := int(raw>>11) & 0x1F
	return man * math.Pow(10, float64(exp-24))
}

// decodeFecBins decodes the 52-byte FEC histogram: bin 0 as u64, bins 1-7 as
// u32, bins 8-15 as u16 (big-endian).
func decodeFecBins(b []byte) []int64 {
	be := binary.BigEndian
	fec := make([]int64, 16)
	fec[0] = int64(be.Uint64(b[0:8]))
	off := 8
	for i := 1; i < 8; i++ {
		fec[i] = int64(be.Uint32(b[off : off+4]))
		off += 4
	}
	for i := 8; i < 16; i++ {
		fec[i] = int64(be.Uint16(b[off : off+2]))
		off += 2
	}
	return fec
}

// eventDescriptions maps a Credo event-log id to its human-readable name.
var eventDescriptions = map[int]string{
	0x0000: "EventLog Header",
	0x0001: "Auto Switch",
	0x0002: "Manual Switch",
	0x0003: "BER Measurement",
	0x0004: "PRBS Generation",
	0x0005: "Loopback Mode",
	0x0006: "Eye Measurement",
	0x0007: "Epoch Time",
	0x0008: "MCU Temperature",
	0x0009: "MCU Voltage",
	0x000A: "Module Reset",
	0x000B: "Optical Power Alarm",
	0x000C: "Auto Shutdown",
	0x0100: "DSP Link Down",
	0x0101: "DSP Voltage Error",
	0x0102: "DSP Cmd Timeout",
	0x0103: "DSP Fifo Error",
	0x0104: "DSP Load FW Fail",
	0x0105: "DSP Cmd Fail",
	0x0106: "DSP LOS",
	0x0107: "DSP LOL",
	0x0108: "DSP pre FEC BER",
	0x0109: "DSP FEC Bin",
	0x010A: "DSP MPI",
	0x010B: "DSP_POSTFEC_ERR", // telemetry 2.x
	0x010C: "DSP_WATCHDOG",    // telemetry 2.x
	0x0200: "Firmware Update",
	0x8001: "Boot Fail",
}

// decodeEventLog decodes an event-log reply payload into entries. rpl[0] is the
// entry count, followed by fixed-size records whose layout depends on the
// module's event-log revision (all little-endian):
//
//   - revision 1, 18 bytes: uid (u16), epoch s (u32), ms (u16), event id (u16),
//     detail1, detail2 (u32)
//   - revision 2, 32 bytes: uid (u16), epoch ns (u64), event id (u16), detail1..4
//     (u32), padding
//
// Records whose timestamp marks an empty slot are skipped. v2 selects the Credo
// telemetry 2.x detail descriptions. The caller fills in Port/Dport/Target.
func decodeEventLog(rpl []byte, rev int, v2 bool) []model.EventLogEntry {
	if len(rpl) == 0 {
		return nil
	}
	le := binary.LittleEndian
	size := elogEntrySize
	if rev == 2 {
		size = elogEntrySizeV2
	}
	count := int(rpl[0])
	var out []model.EventLogEntry
	for i := 0; i < count; i++ {
		off := i*size + 1
		if off+size > len(rpl) {
			break
		}
		uid := le.Uint16(rpl[off : off+2])
		e := rpl[off+2 : off+size]
		var (
			ts             string
			eventID        int
			d1, d2, d3, d4 uint32 // d3/d4 stay 0 for revision 1
			entryRev       = 1
		)
		if rev == 2 {
			entryRev = 2
			ns := le.Uint64(e[0:8])
			if ns == elogEmptyEpochNs {
				continue
			}
			eventID = int(le.Uint16(e[8:10]))
			d1, d2, d3, d4 = le.Uint32(e[10:14]), le.Uint32(e[14:18]), le.Uint32(e[18:22]), le.Uint32(e[22:26])
			t := time.Unix(0, int64(ns)).UTC()
			ts = t.Format("2006-01-02T15:04:05") + fmt.Sprintf(".%06dZ", t.Nanosecond()/1000)
		} else {
			epoch := le.Uint32(e[0:4])
			if epoch == elogEmptyEpoch {
				continue
			}
			ms := le.Uint16(e[4:6])
			eventID = int(le.Uint16(e[6:8]))
			d1, d2 = le.Uint32(e[8:12]), le.Uint32(e[12:16])
			ts = time.Unix(int64(epoch), 0).UTC().Format("2006-01-02T15:04:05") + fmt.Sprintf(".%03dZ", ms)
		}
		entry := model.EventLogEntry{
			UID:       uint32(uid),
			Timestamp: ts,
			Event:     eventDescriptions[eventID],
			EventID:   eventID,
			Detail1:   d1,
			Detail2:   d2,
			Detail3:   d3,
			Detail4:   d4,
			Revision:  entryRev,
		}
		if v2 {
			entry.Detail1Desc, entry.Detail2Desc, entry.Detail3Desc, entry.Detail4Desc =
				describeEventDetailsV2(eventID, d1, d2, d3, d4, rev)
		} else {
			entry.Detail1Desc, entry.Detail2Desc = describeEventDetails(eventID, d1, d2)
		}
		out = append(out, entry)
	}
	return out
}

// Credo telemetry 2.x event-detail tables.
// Flag tables are checked in order; the first set bit wins.
var (
	tempFlagsV2 = []flagDesc{{0x02, "Alarm_L"}, {0x04, "Warn_H"}, {0x08, "Warn_L"}, {0x01, "Alarm_H"}}
	vccFlagsV2  = []flagDesc{{0x80, "Warn_L"}, {0x40, "Warn_H"}, {0x20, "Alarm_L"}, {0x10, "Alarm_H"}}
)

// describeEventDetailsV2 renders detail strings for an event-log entry from a
// Credo telemetry 2.x module. rev is the event-log revision: revision 2 adds
// readings that live in detail2-4.
func describeEventDetailsV2(eventID int, detail1, detail2, detail3, detail4 uint32, rev int) (d1, d2, d3, d4 string) {
	switch eventID {
	case 0x0004, 0x0005, 0x0106, 0x0107, 0x0200: // unchanged from 1.x
		d1, d2 = describeEventDetails(eventID, detail1, detail2)
		return d1, d2, "", ""
	case 0x0008: // MCU Temperature: signed 1/256 C
		d1 = firstFlag(tempFlagsV2, detail1)
		d2 = fmt.Sprintf("(%.2f° C)", float64(int16(detail2&0xFFFF))/256)
	case 0x0009: // MCU Voltage
		d1 = firstFlag(vccFlagsV2, detail1)
		d2 = fmt.Sprintf("(%.2f V)", float64(detail2)/10000.0)
	case 0x000A: // Module Reset
		d1 = fmt.Sprintf("Slot %d %s", detail1>>24, resetMode(detail1))
		d2 = fmt.Sprintf("%c%c %d.%d", (detail2>>8)&0xFF, detail2&0xFF, (detail2>>24)&0xFF, (detail2>>16)&0xFF)
	case 0x000B: // Optical Power Alarm
		d1, _ = describeEventDetails(eventID, detail1, detail2)
		if rev == 2 {
			var tx, rx []string
			if detail1&0x1 != 0 {
				tx = append(tx, fmt.Sprintf("TxH:%.1fuW", float64(detail2&0xFFFF)*0.1))
			}
			if detail1&0x2 != 0 {
				tx = append(tx, fmt.Sprintf("TxL:%.1fuW", float64((detail2>>16)&0xFFFF)*0.1))
			}
			if detail1&0x10 != 0 {
				rx = append(rx, fmt.Sprintf("RxH:%.1fuW", float64(detail3&0xFFFF)*0.1))
			}
			if detail1&0x20 != 0 {
				rx = append(rx, fmt.Sprintf("RxL:%.1fuW", float64((detail3>>16)&0xFFFF)*0.1))
			}
			d2, d3 = strings.Join(tx, " "), strings.Join(rx, " ")
		}
	case 0x0108: // DSP pre FEC BER
		if rev == 2 {
			d1 = fmt.Sprintf("%.1e", decodePreFecBer(uint16(detail1&0xFFFF)))
			d2 = sidePort(detail2)
		}
	case 0x0109: // DSP FEC Bin
		d1 = "Bin"
		if bins := fecBinBitmap(detail1); bins != "" {
			d1 = "Bin " + bins
		}
		d2 = sidePort(detail2)
		if rev == 2 {
			d3 = fmt.Sprintf("Frames %d", detail3)
		}
	case 0x8001: // Boot Fail
		d1 = fmt.Sprintf("Slot %d %s", detail1>>24, resetMode(detail1))
		d2 = fmt.Sprintf("%c%c %d.%d.%d", (detail2>>8)&0xFF, detail2&0xFF, detail2>>24, (detail2>>16)&0xFF, (detail1>>16)&0xFF)
	}
	return strings.TrimSpace(d1), strings.TrimSpace(d2), strings.TrimSpace(d3), strings.TrimSpace(d4)
}

func firstFlag(flags []flagDesc, v uint32) string {
	for _, f := range flags {
		if v&f.bit != 0 {
			return f.desc
		}
	}
	return ""
}

func resetMode(detail1 uint32) string {
	if mode, ok := resetModes[detail1&0xFFFF]; ok {
		return mode
	}
	return "****"
}

// sidePort renders the DSP side/port byte of 2.x DSP threshold events: bit 4
// set = Media, bits 0-3 = datapath port.
func sidePort(v uint32) string {
	side := "Host"
	if v&0x10 != 0 {
		side = "Media"
	}
	return fmt.Sprintf("%s Port%d", side, v&0x0F)
}

// fecBinBitmap lists the occupied FEC bins: bit N marks bin 8+N.
func fecBinBitmap(v uint32) string {
	var bins []string
	for i := 0; i < 8; i++ {
		if v&(1<<i) != 0 {
			bins = append(bins, fmt.Sprint(8+i))
		}
	}
	return strings.Join(bins, ",")
}

var (
	prbsTypes  = map[uint32]string{0: "PRBS 9", 1: "PRBS 15", 2: "PRBS 23", 3: "PRBS 31"}
	resetModes = map[uint32]string{0x434C: "COLD", 0x5752: "WARM", 0x4F47: "WDOG", 0x524F: "ERRO", 0x5357: "SOFT"}
	// Telemetry 1.x alarm/warning bit tables.
	tempFlags         = []flagDesc{{0x10, "Alarm_L"}, {0x20, "Warn_H"}, {0x40, "Warn_L"}, {0x80, "Alarm_H"}}
	vccFlags          = []flagDesc{{0x10, "Warn_L"}, {0x20, "Warn_H"}, {0x40, "Alarm_L"}, {0x80, "Alarm_H"}}
	opticalAlarmFlags = []flagDesc{{0x1, "H"}, {0x2, "L"}, {0x10, "H"}, {0x20, "L"}}
)

type flagDesc struct {
	bit  uint32
	desc string
}

// describeEventDetails renders human-readable detail strings for a telemetry
// 1.x event-log entry. Returns empty strings for events that carry no decoded
// detail.
func describeEventDetails(eventID int, detail1, detail2 uint32) (d1, d2 string) {
	switch eventID {
	case 0x0004: // PRBS Generation
		enable := "Disable"
		if detail1&0x80000000 != 0 {
			enable = "Enable"
		}
		prbs, ok := prbsTypes[(detail1>>24)&0xF]
		if !ok {
			prbs = "Unknown"
		}
		d1 = enable + " " + prbs
	case 0x0005: // Loopback Mode
		if detail1&0x80000000 != 0 {
			d1 = "Enable"
		} else {
			d1 = "Disable"
		}
	case 0x0008, 0x0009: // MCU Temperature / MCU Voltage
		flags := tempFlags
		if eventID == 0x0009 {
			flags = vccFlags
		}
		for _, f := range flags {
			if detail1&f.bit != 0 {
				d1 = f.desc
				break
			}
		}
		if eventID == 0x0008 {
			tempS8 := detail2 >> 8
			temp := int(tempS8)
			if tempS8&0x80 != 0 {
				temp = -(256 - int(tempS8))
			}
			d2 = fmt.Sprintf("(%d\u00b0 C)", temp)
		} else {
			d2 = fmt.Sprintf("(%.2f V)", float64(detail2)/10000.0)
		}
	case 0x000A, 0x8001: // Module Reset / Boot Fail
		mode, ok := resetModes[detail1&0xFFFF]
		if !ok {
			mode = "****"
		}
		d1 = fmt.Sprintf("Slot %d %s", detail1>>24, mode)
		if eventID == 0x8001 {
			d2 = fmt.Sprintf("%c%c %d.%d.%d", (detail2>>8)&0xFF, detail2&0xFF, detail2>>24, (detail2>>16)&0xFF, (detail1>>16)&0xFF)
		}
	case 0x000B: // Optical Power Alarm
		if tx := detail1 & 0x0F; tx != 0 {
			d1 += "Tx:"
			for _, f := range opticalAlarmFlags {
				if tx&f.bit != 0 {
					d1 += f.desc
				}
			}
			d1 += " "
		}
		if rx := detail1 & 0xF0; rx != 0 {
			d1 += "Rx:"
			for _, f := range opticalAlarmFlags {
				if rx&f.bit != 0 {
					d1 += f.desc
				}
			}
		}
	case 0x0106, 0x0107: // DSP LOS / DSP LOL
		d1, d2 = "Tx(Host)", "Rx(Media)"
	case 0x0108: // DSP pre FEC BER
		d1 = "> 1e-5"
	case 0x0109: // DSP FEC Bin
		d1 = ">= Bin 8"
	case 0x0200: // Firmware Update
		d1 = fmt.Sprintf("Slot %d", detail1&0xFF)
		d2 = fmt.Sprintf("%c%c %d.%d.%d", (detail2>>8)&0xFF, detail2&0xFF, detail2>>24, (detail2>>16)&0xFF, (detail1>>8)&0xFF)
	}
	return strings.TrimSpace(d1), strings.TrimSpace(d2)
}

func decodeSerial(b []byte) string {
	r := make([]rune, len(b))
	for i, c := range b {
		r[i] = rune(c)
	}
	return string(r)
}

func mwToDbm(mw float64) float64 { return 10 * math.Log10(mw) }

// dbmOrFloor converts a raw power reading (0.1 uW units) to dBm, reporting a
// zero reading as a -40 dBm floor rather than -Inf.
func dbmOrFloor(raw uint16) float64 {
	if raw == 0 {
		return -40
	}
	return mwToDbm(float64(raw) / 10000)
}

func zeroOr(isZero bool, v float64) float64 {
	if isZero {
		return 0
	}
	return v
}

func boolPick(b bool, ifTrue, ifFalse string) string {
	if b {
		return ifTrue
	}
	return ifFalse
}

func ptrI64(v int64) *int64     { return &v }
func ptrF64(v float64) *float64 { return &v }
