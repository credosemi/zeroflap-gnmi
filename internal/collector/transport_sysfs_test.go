package collector

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sysfsTree lays out one module's real sx_core-shaped files under a temp root:
// the 256-byte page-0 image (byte i = i) and a 128-byte page 0x9F (byte i =
// 0x80|i), so every read reveals which file and position it came from.
func sysfsTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	pages := filepath.Join(root, "asic0", "module0", "eeprom", "pages")
	image := make([]byte, 256)
	for i := range image {
		image[i] = byte(i)
	}
	cdb := make([]byte, 128)
	for i := range cdb {
		cdb[i] = 0x80 | byte(i)
	}
	for path, data := range map[string][]byte{
		filepath.Join(pages, "0", "i2c-0x50", "data"): image,
		filepath.Join(pages, "159", "data"):           cdb,
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestSysfsReadMapsToFileAndOffset(t *testing.T) {
	tr := newSysfsTransport(0, sysfsTree(t), osFS{})
	cases := []struct {
		name               string
		page, offset, size int
		want               []byte
	}{
		{"lower memory reads the page-0 image", 0x9F, 8, 3, []byte{8, 9, 10}},
		{"upper page 0 reads the page-0 image at the absolute offset", 0, 129, 3, []byte{129, 130, 131}},
		{"other upper pages read pages/<page>/data from offset 128", 0x9F, 136, 3, []byte{0x88, 0x89, 0x8A}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tr.read(context.Background(), 0, tc.page, tc.offset, tc.size)
			if err != nil || !bytes.Equal(got, tc.want) {
				t.Errorf("read(page %#x, offset %d) = %v, %v; want %v", tc.page, tc.offset, got, err, tc.want)
			}
		})
	}
}

func TestSysfsWriteRoundTrip(t *testing.T) {
	root := sysfsTree(t)
	tr := newSysfsTransport(0, root, osFS{})
	if err := tr.write(context.Background(), 0, 0x9F, 130, []byte{1, 2, 3}); err != nil {
		t.Fatalf("write: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(root, "asic0", "module0", "eeprom", "pages", "159", "data"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b[2:5], []byte{1, 2, 3}) || b[1] != 0x81 || b[5] != 0x85 {
		t.Errorf("file bytes 1..5 = %v, want neighbours untouched and 1,2,3 at positions 2..4", b[1:6])
	}
}

func TestSysfsShortReadIsTransportError(t *testing.T) {
	tr := newSysfsTransport(0, sysfsTree(t), osFS{})
	_, err := tr.read(context.Background(), 0, 0x9F, 250, 10) // 6 bytes left in the 128-byte page
	var te *transportError
	if !errors.As(err, &te) || !strings.Contains(err.Error(), "unexpected EOF") {
		t.Errorf("short read error = %v, want a transportError naming unexpected EOF", err)
	}
}

func TestSysfsMissingNodeIsTransportError(t *testing.T) {
	tr := newSysfsTransport(0, sysfsTree(t), osFS{})
	var te *transportError
	if _, err := tr.read(context.Background(), 5, 0, 0, 1); !errors.As(err, &te) || !strings.Contains(err.Error(), "sysfs open") {
		t.Errorf("read of a missing module = %v, want a sysfs open transportError", err)
	}
	if err := tr.write(context.Background(), 0, 3, 128, []byte{1}); !errors.As(err, &te) || !strings.Contains(err.Error(), "sysfs open") {
		t.Errorf("write to a missing page = %v, want a sysfs open transportError", err)
	}
}

func TestSysfsHonoursCancelledContext(t *testing.T) {
	tr := newSysfsTransport(0, sysfsTree(t), osFS{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := tr.read(ctx, 0, 0, 0, 1); !errors.Is(err, context.Canceled) {
		t.Errorf("read with a cancelled context = %v, want context.Canceled", err)
	}
}
