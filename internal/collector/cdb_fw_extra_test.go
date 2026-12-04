package collector

import "testing"

func TestFwPasswordNeeded(t *testing.T) {
	if !fwPasswordNeeded(0x40) || fwPasswordNeeded(0x50) || fwPasswordNeeded(0x53) {
		t.Fatal("password is needed below CMIS 5.0 only")
	}
}
