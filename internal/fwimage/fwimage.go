// Package fwimage parses Credo module firmware images and runs the checks that
// must pass before any byte of one is sent to a module.
//
// Two container formats are understood:
//
//   - plain: a 256-byte header followed by the payload. This is what a module
//     receives, header included, exactly as Credo's tools send it.
//   - PACK: a bundle of plain images for several products. The entry whose
//     product ID matches the module is extracted and sent on its own.
//
// Header layout of a plain image (confirmed on real module images):
//
//	offset  size  field
//	5       1     product ID major (module page 0xF9 reg 128)
//	6       1     product ID minor (module page 0xF9 reg 129)
//	8       4 LE  payload length (bytes after the header)
//	12      4 LE  CRC-32 (IEEE, zlib) of the payload
//	32      3     version major, minor, build
//	252     4 LE  CRC-32 (IEEE) of header bytes 0..251
//
// The CRED format (version at bytes 9-10, layout otherwise unknown) and
// anything else is refused until its layout is confirmed.
package fwimage

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"strconv"
	"strings"
)

// HeaderSize is the length of a plain image's header.
const HeaderSize = 256

const (
	offPIDMajor   = 5
	offPIDMinor   = 6
	offPayloadLen = 8
	offPayloadCRC = 12
	offVersion    = 32
	offHeaderCRC  = 252

	magicPACK = 0x5041434B // "PACK", big-endian at byte 0
	magicCRED = 0x43524544 // "CRED"

	packEntrySize = 10
)

// Errors a caller can branch on.
var (
	ErrFormat  = errors.New("unrecognised firmware image format")
	ErrCRC     = errors.New("firmware image CRC mismatch")
	ErrProduct = errors.New("firmware image is not for this product")
)

// ProductID is Credo's product identifier, as in the image header and the
// module's page 0xF9 regs 128/129.
type ProductID struct {
	Major int `json:"major"`
	Minor int `json:"minor"`
}

func (p ProductID) String() string { return fmt.Sprintf("%d/%d", p.Major, p.Minor) }

// Version is a firmware version. Get FW Info reports the build as 16 bits; the
// image header carries it in one byte. Compare uses all three fields: ZF
// releases often differ only in the build.
type Version struct {
	Major int `json:"major"`
	Minor int `json:"minor"`
	Build int `json:"build"`
}

func (v Version) String() string { return fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Build) }

// Compare returns -1, 0 or 1 as v is older than, equal to or newer than o.
func (v Version) Compare(o Version) int {
	for _, d := range [3]int{v.Major - o.Major, v.Minor - o.Minor, v.Build - o.Build} {
		switch {
		case d < 0:
			return -1
		case d > 0:
			return 1
		}
	}
	return 0
}

// ParseVersion parses "major.minor.build", the form model.FirmwareInfo reports.
func ParseVersion(s string) (Version, error) {
	parts := strings.Split(strings.TrimSpace(s), ".")
	if len(parts) != 3 {
		return Version{}, fmt.Errorf("version %q: want major.minor.build", s)
	}
	var n [3]int
	for i, p := range parts {
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 {
			return Version{}, fmt.Errorf("version %q: bad field %q", s, p)
		}
		n[i] = v
	}
	return Version{Major: n[0], Minor: n[1], Build: n[2]}, nil
}

// Image is one plain firmware image: what a module receives.
type Image struct {
	ProductID  ProductID `json:"product_id"`
	Version    Version   `json:"version"`
	PayloadLen int       `json:"payload_len"`
	PayloadCRC uint32    `json:"payload_crc"`
	HeaderCRC  uint32    `json:"header_crc"`
	// Data is the whole image, header included: the bytes Start Download is
	// sized by and the EPL blocks carry.
	Data []byte `json:"-"`
}

// Len is the image length a download sends (before block padding).
func (im *Image) Len() int { return len(im.Data) }

func (im *Image) String() string {
	return fmt.Sprintf("product %s version %s (%d bytes)", im.ProductID, im.Version, len(im.Data))
}

// Format names a container format.
type Format string

const (
	FormatPlain Format = "plain"
	FormatPack  Format = "pack"
)

// File is a parsed image file: one image for a plain file, one per entry for a
// PACK bundle.
type File struct {
	Format Format   `json:"format"`
	Images []*Image `json:"images"`
}

// Parse parses and checks an image file. Every image it returns has passed the
// header and payload CRC checks.
func Parse(b []byte) (*File, error) {
	if len(b) >= 4 {
		switch binary.BigEndian.Uint32(b) {
		case magicPACK:
			return parsePack(b)
		case magicCRED:
			return nil, fmt.Errorf("%w: CRED images are not supported yet", ErrFormat)
		}
	}
	im, err := parsePlain(b)
	if err != nil {
		return nil, err
	}
	return &File{Format: FormatPlain, Images: []*Image{im}}, nil
}

func parsePlain(b []byte) (*Image, error) {
	if len(b) < HeaderSize {
		return nil, fmt.Errorf("%w: %d bytes, shorter than the %d-byte header", ErrFormat, len(b), HeaderSize)
	}
	hdrCRC := binary.LittleEndian.Uint32(b[offHeaderCRC:])
	if got := crc32.ChecksumIEEE(b[:offHeaderCRC]); got != hdrCRC {
		return nil, fmt.Errorf("%w: header CRC 0x%08x, header says 0x%08x", ErrCRC, got, hdrCRC)
	}
	n := int(binary.LittleEndian.Uint32(b[offPayloadLen:]))
	if n <= 0 || n > len(b)-HeaderSize {
		return nil, fmt.Errorf("%w: payload length %d, file has %d bytes after the header", ErrFormat, n, len(b)-HeaderSize)
	}
	payCRC := binary.LittleEndian.Uint32(b[offPayloadCRC:])
	if got := crc32.ChecksumIEEE(b[HeaderSize : HeaderSize+n]); got != payCRC {
		return nil, fmt.Errorf("%w: payload CRC 0x%08x, header says 0x%08x", ErrCRC, got, payCRC)
	}
	return &Image{
		ProductID:  ProductID{Major: int(b[offPIDMajor]), Minor: int(b[offPIDMinor])},
		Version:    Version{Major: int(b[offVersion]), Minor: int(b[offVersion+1]), Build: int(b[offVersion+2])},
		PayloadLen: n,
		PayloadCRC: payCRC,
		HeaderCRC:  hdrCRC,
		Data:       b,
	}, nil
}

// parsePack splits a PACK bundle: a count (LE) at byte 4, then 10-byte entries
// of product major, product minor, offset (LE) and size (LE), as Credo's CDB.py
// reads them. Each entry must itself be a valid plain image.
func parsePack(b []byte) (*File, error) {
	if len(b) < 8 {
		return nil, fmt.Errorf("%w: PACK bundle too short", ErrFormat)
	}
	count := int(binary.LittleEndian.Uint32(b[4:]))
	if count <= 0 || 8+count*packEntrySize > len(b) {
		return nil, fmt.Errorf("%w: PACK bundle with %d entries", ErrFormat, count)
	}
	f := &File{Format: FormatPack}
	for i := 0; i < count; i++ {
		e := b[8+i*packEntrySize:]
		pid := ProductID{Major: int(e[0]), Minor: int(e[1])}
		off := int(binary.LittleEndian.Uint32(e[2:]))
		size := int(binary.LittleEndian.Uint32(e[6:]))
		if off < 0 || size <= 0 || off+size > len(b) {
			return nil, fmt.Errorf("%w: PACK entry %d (product %s) out of range", ErrFormat, i, pid)
		}
		im, err := parsePlain(b[off : off+size])
		if err != nil {
			return nil, fmt.Errorf("PACK entry %d (product %s): %w", i, pid, err)
		}
		if im.ProductID != pid {
			return nil, fmt.Errorf("%w: PACK entry %d lists product %s but its image is for %s", ErrFormat, i, pid, im.ProductID)
		}
		f.Images = append(f.Images, im)
	}
	return f, nil
}

// Select returns the image to send to a module with product ID pid.
//
// A plain image matches on the product major only, as Credo's CDB.py checks:
// the module rejects a wrong minor itself (SKU check, CDB status 0x79).
// A PACK bundle is searched for an exact match, as CDB.py does when extracting.
func (f *File) Select(pid ProductID) (*Image, error) {
	switch f.Format {
	case FormatPack:
		for _, im := range f.Images {
			if im.ProductID == pid {
				return im, nil
			}
		}
		return nil, fmt.Errorf("%w: bundle has no image for product %s", ErrProduct, pid)
	default:
		im := f.Images[0]
		if im.ProductID.Major != pid.Major {
			return nil, fmt.Errorf("%w: image is for product %s, module is %s", ErrProduct, im.ProductID, pid)
		}
		return im, nil
	}
}

// Build makes a valid plain image for product pid at version v around payload:
// header fields at their offsets and both CRCs set. Tests and the simulator use
// it; real images come from Credo.
func Build(pid ProductID, v Version, payload []byte) []byte {
	b := make([]byte, HeaderSize+len(payload))
	b[0], b[3] = 0x03, 0x01 // as real images begin (meaning not documented)
	b[offPIDMajor], b[offPIDMinor] = byte(pid.Major), byte(pid.Minor)
	binary.LittleEndian.PutUint32(b[offPayloadLen:], uint32(len(payload)))
	copy(b[HeaderSize:], payload)
	binary.LittleEndian.PutUint32(b[offPayloadCRC:], crc32.ChecksumIEEE(payload))
	b[offVersion], b[offVersion+1], b[offVersion+2] = byte(v.Major), byte(v.Minor), byte(v.Build)
	binary.LittleEndian.PutUint32(b[offHeaderCRC:], crc32.ChecksumIEEE(b[:offHeaderCRC]))
	return b
}

// BuildPack bundles plain images into a PACK file.
func BuildPack(images ...[]byte) []byte {
	size := 8 + len(images)*packEntrySize
	for _, im := range images {
		size += len(im)
	}
	b := make([]byte, 8+len(images)*packEntrySize, size)
	binary.BigEndian.PutUint32(b, magicPACK)
	binary.LittleEndian.PutUint32(b[4:], uint32(len(images)))
	off := len(b)
	for i, im := range images {
		e := b[8+i*packEntrySize : 8+(i+1)*packEntrySize]
		e[0], e[1] = im[offPIDMajor], im[offPIDMinor]
		binary.LittleEndian.PutUint32(e[2:], uint32(off))
		binary.LittleEndian.PutUint32(e[6:], uint32(len(im)))
		off += len(im)
	}
	for _, im := range images {
		b = append(b, im...)
	}
	return b
}
