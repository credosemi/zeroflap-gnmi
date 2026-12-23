// Package model holds the telemetry data types shared by the collector,
// store and gNMI server.
package model

import (
	"encoding/json"
	"fmt"
	"time"
)

// TelemetryVersionName names a module's Credo telemetry version from its raw
// telemetry-version register (page 1 byte 191): "0.9" below 2 (0 on modules
// that predate the register), "1.0" for 2, and "unknown (N)" for a value
// zf-gnmi has no dialect for. This is the value served on gNMI.
func TelemetryVersionName(raw int) string {
	switch {
	case raw < 2:
		return "0.9"
	case raw == 2:
		return "1.0"
	default:
		return fmt.Sprintf("unknown (%d)", raw)
	}
}

// Telemetry mirrors the telemetry object decoded from the Credo CDB RLP.
// Optional fields use pointers so absent keys (offline links, host side, etc.)
// can be distinguished from zero values and skipped when exporting.
type Telemetry struct {
	Target string `json:"target"`
	Side   string `json:"side"`
	// The collector stores the datapath port in the "port" key.
	Dport      int  `json:"port"`
	LinkStatus bool `json:"link_status"`

	// TelemetryVersion is the CDB dialect the sample was read and decoded with:
	// 1 (telemetry 0.9) or 2 (telemetry 1.0); TelemetryVersionName gives the
	// served name. The fields a module reports, and their meaning, differ
	// between versions, so consumers filter on it.
	TelemetryVersion int `json:"telemetry_version"`

	RatingScore          *int64          `json:"rating_score"`
	LowestRatingCategory json.RawMessage `json:"lowest_rating_category"`
	SerialNumber         *string         `json:"serial_number"`
	LinkDownCounter      *int64          `json:"link_down_counter"`
	LinkUpTime           *int64          `json:"link_up_time"`

	ModuleFlag           *int64 `json:"module_flag"`
	OpticalPowerFlag     *int64 `json:"optical_power_flag"`
	OpticalLaserBiasFlag *int64 `json:"optical_laser_bias_flag"`
	// FlagBits is the three registers above split into the conditions they
	// stand for, in the order the collector decodes them. Only registers the
	// module reported are in here, so the host side carries the module bits
	// alone; every bit of a reported register is listed, set or not, so a
	// consumer sees a flag clear as well as trip.
	FlagBits []FlagBit `json:"flag_bits,omitempty"`

	MPI *float64 `json:"mpi"`
	SNR *float64 `json:"snr"`
	LTP *float64 `json:"ltp"`
	// EyeHeight is one opening per modulation level (3 eyes for PAM4), not per lane.
	EyeHeight []int64 `json:"eye_height"`

	Temperature *float64 `json:"temperature"`
	Voltage     *float64 `json:"voltage"`
	// LaserTemperature is the media-side laser temperature in C, reported by
	// telemetry 1.0 modules only.
	LaserTemperature *float64 `json:"laser_temperature"`

	OpticalTxPowerMin *float64 `json:"optical_tx_power_min"`
	OpticalTxPowerMax *float64 `json:"optical_tx_power_max"`
	OpticalRxPowerMin *float64 `json:"optical_rx_power_min"`
	OpticalRxPowerMax *float64 `json:"optical_rx_power_max"`

	PreFecBer     *float64 `json:"pre_fec_ber"`
	PostFecErrors *int64   `json:"post_fec_errors"`
	FecHistogram  []int64  `json:"fec_histogram"`

	ShuffleDataPathID        *int64  `json:"shuffle_data_path_id"`
	ShuffleIbDetectionStatus *string `json:"shuffle_ib_detection_status"`
}

// FlagBit is one condition out of a module alarm/warning register. Name is the
// condition in snake_case (module_flag_temp_high_alarm); the gNMI server
// serves it as the same name in kebab-case.
type FlagBit struct {
	Name string `json:"name"`
	Set  bool   `json:"set"`
}

// Sample is one telemetry reading tagged with its link identity.
type Sample struct {
	Interface string        // native interface name (e.g. swp1 on Cumulus, Ethernet1 on EOS)
	Dport     int           // requested datapath port (cable-wide index)
	Side      string        // "Host" or "Media"
	Target    string        // "Local" or "Remote"
	Module    int           // module at that target end the dport belongs to (0 for local)
	Mode      OperationMode // interface operation_mode at read time
	UpdatedAt time.Time     // when the collector last read this link
	// Status is non-empty only for a placeholder row (target local, module 0,
	// dport 0, no side) for an interface its worker produced no telemetry for:
	// "absent", "non-credo" or the non-ready module power state for a checked
	// module, or the operation_mode ("provisioning", "down") for one skipped by
	// its mode without being read. Such a row carries no telemetry metrics.
	Status    string
	Telemetry Telemetry
}

// FecBinMax returns the highest non-zero FEC histogram bin, or 16 when
// uncorrectable (post-FEC) errors are present. The bool is false if unknown.
func (t *Telemetry) FecBinMax() (int, bool) {
	if t.PostFecErrors != nil && *t.PostFecErrors > 0 {
		return 16, true
	}
	if len(t.FecHistogram) == 0 {
		return 0, false
	}
	max := 0
	for i, v := range t.FecHistogram {
		if v > 0 {
			max = i
		}
	}
	return max, true
}

// LowestCategory decodes lowest_rating_category (string or []string) to a
// comma-joined string. Returns "" when absent or "NULL".
func (t *Telemetry) LowestCategory() string {
	if len(t.LowestRatingCategory) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(t.LowestRatingCategory, &s); err == nil {
		if s == "NULL" {
			return ""
		}
		return s
	}
	var list []string
	if err := json.Unmarshal(t.LowestRatingCategory, &list); err == nil {
		out := ""
		for i, c := range list {
			if i > 0 {
				out += ","
			}
			out += c
		}
		return out
	}
	return ""
}
