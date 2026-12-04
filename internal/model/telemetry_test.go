package model

import (
	"encoding/json"
	"testing"
)

func i64(v int64) *int64 { return &v }

// FecBinMax collapses the histogram to a single severity number; its post-FEC
// saturation and "unknown" cases must be distinguishable.
func TestFecBinMax(t *testing.T) {
	cases := []struct {
		name   string
		tel    Telemetry
		want   int
		wantOK bool
	}{
		{"highest nonzero bin", Telemetry{FecHistogram: []int64{5, 0, 9, 0}}, 2, true},
		{"post-fec saturates to 16", Telemetry{FecHistogram: []int64{1}, PostFecErrors: i64(3)}, 16, true},
		{"empty histogram is unknown", Telemetry{}, 0, false},
		{"all-zero bins is known-zero", Telemetry{FecHistogram: []int64{0, 0, 0}}, 0, true},
	}
	for _, c := range cases {
		got, ok := c.tel.FecBinMax()
		if got != c.want || ok != c.wantOK {
			t.Errorf("%s: FecBinMax = (%d,%v), want (%d,%v)", c.name, got, ok, c.want, c.wantOK)
		}
	}
}

// LowestCategory accepts either a JSON string or a JSON array and treats the
// "NULL" sentinel and malformed input as absent.
func TestLowestCategory(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"json string", `"SNR"`, "SNR"},
		{"NULL sentinel", `"NULL"`, ""},
		{"array joins with comma", `["SNR","MPI"]`, "SNR,MPI"},
		{"empty array", `[]`, ""},
		{"absent", ``, ""},
		{"malformed json", `{`, ""},
	}
	for _, c := range cases {
		tel := Telemetry{}
		if c.raw != "" {
			tel.LowestRatingCategory = json.RawMessage(c.raw)
		}
		if got := tel.LowestCategory(); got != c.want {
			t.Errorf("%s: LowestCategory = %q, want %q", c.name, got, c.want)
		}
	}
}
