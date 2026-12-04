package fwimage

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"testing"
)

var (
	pidA = ProductID{Major: 30, Minor: 31}
	pidB = ProductID{Major: 34, Minor: 32}
)

func payload(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i * 7)
	}
	return b
}

func TestParsePlain(t *testing.T) {
	raw := Build(pidA, Version{0, 5, 19}, payload(5000))
	f, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if f.Format != FormatPlain || len(f.Images) != 1 {
		t.Fatalf("format %s, %d images", f.Format, len(f.Images))
	}
	im := f.Images[0]
	if im.ProductID != pidA || im.Version != (Version{0, 5, 19}) || im.PayloadLen != 5000 || im.Len() != 5256 {
		t.Fatalf("parsed %+v", im)
	}
	if !bytes.Equal(im.Data, raw) {
		t.Fatal("Data is not the whole file")
	}
}

// The header fields of a real image (2xDR4 OSFP, 0.5.19): the
// first 64 header bytes as the file has them, with a synthetic payload of the
// real length so both CRCs can be made to match.
func TestParseRealHeaderOffsets(t *testing.T) {
	head := []byte{
		0x03, 0x00, 0x00, 0x01, 0x00, 0x1e, 0x1f, 0x03, 0xa0, 0xc9, 0x04, 0x00, 0, 0, 0, 0,
		0x00, 0x05, 0x13, 0x52, 0xb7, 0x67, 0x48, 0x57, 0x00, 0x01, 0, 0, 0, 0, 0, 0,
		0x00, 0x05, 0x13, 0x52, 0xb7, 0x67, 0x48, 0x57, 0x00, 0x01, 0, 0, 0x03, 0x56, 0x02, 0x02,
		0x00, 0x01, 0x10, 0xbf, 0x00, 0xe8, 0xa5, 0x41, 0x03, 0x57, 0x02, 0x00, 0x64, 0x38, 0x02, 0x00,
	}
	b := make([]byte, HeaderSize+0x4C9A0)
	copy(b, head)
	copy(b[HeaderSize:], payload(0x4C9A0))
	reCRC(b)
	im, err := parsePlain(b)
	if err != nil {
		t.Fatal(err)
	}
	if im.ProductID != pidA || im.Version != (Version{0, 5, 19}) || im.PayloadLen != 313760 {
		t.Fatalf("parsed %+v", im)
	}
}

// reCRC recomputes both CRCs of a plain image in place.
func reCRC(b []byte) {
	n := binary.LittleEndian.Uint32(b[offPayloadLen:])
	binary.LittleEndian.PutUint32(b[offPayloadCRC:], crcOf(b[HeaderSize:HeaderSize+int(n)]))
	binary.LittleEndian.PutUint32(b[offHeaderCRC:], crcOf(b[:offHeaderCRC]))
}

func crcOf(b []byte) uint32 { return crc32.ChecksumIEEE(b) }

func TestParseRejects(t *testing.T) {
	good := Build(pidB, Version{0, 3, 1}, payload(3000))
	cases := []struct {
		name string
		mut  func([]byte) []byte
		want error
	}{
		{"short", func(b []byte) []byte { return b[:100] }, ErrFormat},
		{"payload byte flipped", func(b []byte) []byte { b[HeaderSize+10] ^= 0xFF; return b }, ErrCRC},
		{"header byte flipped", func(b []byte) []byte { b[40] ^= 0x01; return b }, ErrCRC},
		{"truncated payload", func(b []byte) []byte { return b[:len(b)-1] }, ErrFormat},
		{"CRED", func(b []byte) []byte { copy(b, "CRED"); return b }, ErrFormat},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := c.mut(append([]byte(nil), good...))
			if _, err := Parse(b); !errors.Is(err, c.want) {
				t.Fatalf("err %v, want %v", err, c.want)
			}
		})
	}
}

// A file longer than header + payload length is accepted: only the stated
// payload is covered by its CRC (the real images checked matched exactly, but
// padding after it must not break parsing).
func TestParseTrailingPadding(t *testing.T) {
	b := append(Build(pidA, Version{0, 5, 15}, payload(100)), 0xFF, 0xFF)
	if _, err := Parse(b); err != nil {
		t.Fatal(err)
	}
}

func TestSelectPlainMajorOnly(t *testing.T) {
	f, _ := Parse(Build(pidA, Version{0, 5, 19}, payload(10)))
	if _, err := f.Select(ProductID{Major: 30, Minor: 99}); err != nil {
		t.Fatalf("minor mismatch refused: %v (only the major is checked)", err)
	}
	if _, err := f.Select(pidB); !errors.Is(err, ErrProduct) {
		t.Fatalf("err %v, want ErrProduct", err)
	}
}

func TestPack(t *testing.T) {
	a := Build(pidA, Version{0, 5, 19}, payload(700))
	r := Build(pidB, Version{0, 3, 1}, payload(900))
	f, err := Parse(BuildPack(a, r))
	if err != nil {
		t.Fatal(err)
	}
	if f.Format != FormatPack || len(f.Images) != 2 {
		t.Fatalf("format %s, %d images", f.Format, len(f.Images))
	}
	im, err := f.Select(pidB)
	if err != nil || !bytes.Equal(im.Data, r) {
		t.Fatalf("select pidB: %v", err)
	}
	if _, err := f.Select(ProductID{Major: 34, Minor: 1}); !errors.Is(err, ErrProduct) {
		t.Fatalf("PACK must match exactly: err %v", err)
	}
	// A corrupt entry fails the whole bundle.
	bad := BuildPack(a, r)
	bad[len(bad)-1] ^= 0xFF
	if _, err := Parse(bad); !errors.Is(err, ErrCRC) {
		t.Fatalf("err %v, want ErrCRC", err)
	}
}

func TestVersion(t *testing.T) {
	v, err := ParseVersion("0.5.15")
	if err != nil || v != (Version{0, 5, 15}) {
		t.Fatalf("%v %v", v, err)
	}
	if v.Compare(Version{0, 5, 19}) != -1 || (Version{0, 5, 19}).Compare(v) != 1 || v.Compare(v) != 0 {
		t.Fatal("Compare must use the build")
	}
	for _, s := range []string{"", "1.2", "1.x.3", "1.2.-1"} {
		if _, err := ParseVersion(s); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
}
