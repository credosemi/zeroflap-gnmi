package collector

import (
	"reflect"
	"testing"
)

func TestParseDwords(t *testing.T) {
	// Cover the separators the regex allows (: = |) and the bracket/underscore forms.
	text := "dword[0]: 0x11223344\ndword[1] = 0xaabbccdd\ndword_2 | 0x0000ffff\n"
	got := parseDwords(text)
	want := map[int]uint32{0: 0x11223344, 1: 0xaabbccdd, 2: 0x0000ffff}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parseDwords = %v, want %v", got, want)
	}
}

func TestBytesFromDwords(t *testing.T) {
	dwords := map[int]uint32{0: 0x11223344, 1: 0xaabbccdd}
	cases := []struct {
		count int
		want  []byte
	}{
		{4, []byte{0x11, 0x22, 0x33, 0x44}},
		{2, []byte{0x11, 0x22}},
		{6, []byte{0x11, 0x22, 0x33, 0x44, 0xaa, 0xbb}},
	}
	for _, c := range cases {
		if got := bytesFromDwords(dwords, c.count); !reflect.DeepEqual(got, c.want) {
			t.Errorf("bytesFromDwords(count=%d) = % x, want % x", c.count, got, c.want)
		}
	}
}

func TestIndexesFormat(t *testing.T) {
	tr := &mlxregTransport{i2cAddr: mciaI2CAddr, slotIndex: 0}
	got := tr.indexes(5, 0x9F, 130, 9)
	want := "slot_index=0,module=5,i2c_device_address=80,page_number=159,device_address=130,size=9"
	if got != want {
		t.Errorf("indexes = %q, want %q", got, want)
	}
}

func TestChkcode(t *testing.T) {
	if got := chkcode(nil, true); got != 0 {
		t.Errorf("chkcode(noData) = %d, want 0", got)
	}
	// (^(1+2+3)) & 0xFF = 0xF9
	if got := chkcode([]byte{1, 2, 3}, false); got != 0xF9 {
		t.Errorf("chkcode = %#x, want 0xf9", got)
	}
}
