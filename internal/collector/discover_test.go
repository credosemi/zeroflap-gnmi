package collector

import (
	"reflect"
	"testing"
)

func TestParseModuleRange(t *testing.T) {
	cases := []struct {
		in   string
		want []int
	}{
		{"0-3", []int{0, 1, 2, 3}},
		{"5", []int{5}},
		{" 2 - 4 ", []int{2, 3, 4}},
	}
	for _, c := range cases {
		got, err := parseModuleRange(c.in)
		if err != nil {
			t.Errorf("parseModuleRange(%q) error: %v", c.in, err)
			continue
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("parseModuleRange(%q) = %v, want %v", c.in, got, c.want)
		}
	}
	if _, err := parseModuleRange("x-y"); err == nil {
		t.Error("parseModuleRange(\"x-y\") expected error")
	}
}

func TestCleanASCII(t *testing.T) {
	cases := []struct {
		in   []byte
		want string
	}{
		{[]byte("CREDO\x00\x00\x00"), "CREDO"},
		{[]byte("  CFZ8D8S2M12BA1HW "), "CFZ8D8S2M12BA1HW"},
		{[]byte{0xFF, 'A', 0x00}, "\uFFFDA"},
	}
	for _, c := range cases {
		if got := cleanASCII(c.in); got != c.want {
			t.Errorf("cleanASCII(% x) = %q, want %q", c.in, got, c.want)
		}
	}
}
