package collector

import "testing"

// fwRLP builds a Get FW Info RLP with the given status/info bytes and A/B/Boot
// revision triples (major, minor, build) at the fixed offsets the module uses.
func fwRLP(status, info byte, a, b, boot [3]int) []byte {
	rlp := make([]byte, 78)
	rlp[0] = status
	rlp[1] = info
	put := func(off int, v [3]int) {
		rlp[off] = byte(v[0])
		rlp[off+1] = byte(v[1])
		rlp[off+2] = byte(v[2] >> 8)
		rlp[off+3] = byte(v[2])
	}
	put(2, a)
	put(38, b)
	put(74, boot)
	return rlp
}

func TestDecodeFirmware(t *testing.T) {
	// Image A operational (0x1), Image B administrative (0x20); all three present.
	rlp := fwRLP(0x21, 0x07, [3]int{2, 3, 97}, [3]int{2, 4, 118}, [3]int{1, 0, 5})
	fw, err := decodeFirmware(rlp)
	if err != nil {
		t.Fatalf("decodeFirmware: %v", err)
	}
	if fw.ImageA != "2.3.97" || fw.ImageB != "2.4.118" || fw.ImageBoot != "1.0.5" {
		t.Fatalf("revisions = %q/%q/%q", fw.ImageA, fw.ImageB, fw.ImageBoot)
	}
	if fw.Operational != "a" {
		t.Fatalf("operational = %q, want a", fw.Operational)
	}
	if fw.Administrative != "b" {
		t.Fatalf("administrative = %q, want b", fw.Administrative)
	}
	if fw.StatusFlags != 0x21 {
		t.Fatalf("status flags = 0x%x", fw.StatusFlags)
	}
}

func TestDecodeFirmwareAbsentImage(t *testing.T) {
	// Only image A present (info bit 0), no status flags: single image falls back
	// to reporting itself for both roles.
	rlp := fwRLP(0x00, 0x01, [3]int{1, 2, 3}, [3]int{9, 9, 9}, [3]int{9, 9, 9})
	fw, err := decodeFirmware(rlp)
	if err != nil {
		t.Fatalf("decodeFirmware: %v", err)
	}
	if fw.ImageA != "1.2.3" {
		t.Fatalf("image A = %q", fw.ImageA)
	}
	if fw.ImageB != "" || fw.ImageBoot != "" {
		t.Fatalf("absent images should be blank: B=%q boot=%q", fw.ImageB, fw.ImageBoot)
	}
	if fw.Operational != "a" || fw.Administrative != "a" {
		t.Fatalf("single-image roles = %q/%q, want a/a", fw.Operational, fw.Administrative)
	}
}

func TestDecodeFirmwareShortRLP(t *testing.T) {
	if _, err := decodeFirmware([]byte{0x01}); err == nil {
		t.Fatal("expected error on short RLP")
	}
}
