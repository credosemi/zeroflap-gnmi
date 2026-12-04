package collector

import (
	"encoding/binary"
	"testing"
)

// rev2Entry is one revision-2 event-log record as the module stores it.
type rev2Entry struct {
	uid            uint16
	ns             uint64
	id             uint16
	d1, d2, d3, d4 uint32
}

// buildRev2Reply builds an event-log reply of 32-byte revision-2 records.
func buildRev2Reply(entries ...rev2Entry) []byte {
	le := binary.LittleEndian
	rpl := make([]byte, 1+32*len(entries))
	rpl[0] = byte(len(entries))
	for i, e := range entries {
		r := rpl[1+32*i:]
		le.PutUint16(r[0:2], e.uid)
		le.PutUint64(r[2:10], e.ns)
		le.PutUint16(r[10:12], e.id)
		le.PutUint32(r[12:16], e.d1)
		le.PutUint32(r[16:20], e.d2)
		le.PutUint32(r[20:24], e.d3)
		le.PutUint32(r[24:28], e.d4)
	}
	return rpl
}

func TestDecodeEventLogRev2(t *testing.T) {
	ns := uint64(1_700_000_000)*1e9 + 123_456_000 // .123456 s
	rpl := buildRev2Reply(
		rev2Entry{uid: 9, ns: ns, id: 0x0109, d1: 0x03, d2: 0x12, d3: 42, d4: 7},
		rev2Entry{uid: 10, ns: elogEmptyEpochNs, id: 0x0100}, // empty slot
	)
	got := decodeEventLog(rpl, 2, true)
	if len(got) != 1 {
		t.Fatalf("entries = %d, want 1 (empty slot skipped)", len(got))
	}
	e := got[0]
	if e.UID != 9 || e.EventID != 0x0109 || e.Event != "DSP FEC Bin" || e.Revision != 2 {
		t.Errorf("entry = %+v", e)
	}
	if e.Timestamp != "2023-11-14T22:13:20.123456Z" {
		t.Errorf("timestamp = %q, want microsecond precision", e.Timestamp)
	}
	if e.Detail3 != 42 || e.Detail4 != 7 {
		t.Errorf("detail3/4 = %d/%d, want 42/7", e.Detail3, e.Detail4)
	}
	if e.Detail1Desc != "Bin 8,9" || e.Detail2Desc != "Media Port2" || e.Detail3Desc != "Frames 42" {
		t.Errorf("descs = %q / %q / %q", e.Detail1Desc, e.Detail2Desc, e.Detail3Desc)
	}
}

func TestDecodeEventLogRev1Unchanged(t *testing.T) {
	le := binary.LittleEndian
	rpl := make([]byte, 1+18)
	rpl[0] = 1
	le.PutUint16(rpl[1:3], 4)
	le.PutUint32(rpl[3:7], 1_700_000_000)
	le.PutUint16(rpl[7:9], 250)
	le.PutUint16(rpl[9:11], 0x0108)
	got := decodeEventLog(rpl, 1, false)
	if len(got) != 1 || got[0].Timestamp != "2023-11-14T22:13:20.250Z" || got[0].Revision != 1 {
		t.Fatalf("got %+v", got)
	}
	if got[0].Detail1Desc != "> 1e-5" {
		t.Errorf("1.x pre-FEC description = %q, want the 1.x text", got[0].Detail1Desc)
	}
}

func TestDescribeEventDetailsV2(t *testing.T) {
	for _, tc := range []struct {
		name       string
		id         int
		d1, d2, d3 uint32
		rev        int
		w1, w2, w3 string
	}{
		{"MCU temp signed 1/256", 0x0008, 0x04, 0xFE00, 0, 2, "Warn_H", "(-2.00° C)", ""},
		{"MCU voltage", 0x0009, 0x40, 33000, 0, 2, "Warn_H", "(3.30 V)", ""},
		{"module reset", 0x000A, 0x0100434C, 0x01024142, 0, 2, "Slot 1 COLD", "AB 1.2", ""},
		{"optical power rev2", 0x000B, 0x11, 0x00000064, 0x000000C8, 2, "Tx:H Rx:H", "TxH:10.0uW", "RxH:20.0uW"},
		{"pre-FEC rev2", 0x0108, 100 | 16<<11, 0x13, 0, 2, "1.0e-06", "Media Port3", ""},
		{"pre-FEC rev1 on a 2.x module", 0x0108, 100 | 16<<11, 0x13, 0, 1, "", "", ""},
		{"FEC bin rev1", 0x0109, 0x80, 0x01, 0, 1, "Bin 15", "Host Port1", ""},
		{"LOS unchanged", 0x0106, 0, 0, 0, 2, "Tx(Host)", "Rx(Media)", ""},
	} {
		d1, d2, d3, _ := describeEventDetailsV2(tc.id, tc.d1, tc.d2, tc.d3, 0, tc.rev)
		if d1 != tc.w1 || d2 != tc.w2 || d3 != tc.w3 {
			t.Errorf("%s: got %q / %q / %q, want %q / %q / %q", tc.name, d1, d2, d3, tc.w1, tc.w2, tc.w3)
		}
	}
}

func TestEventBatchCapsRevision2(t *testing.T) {
	if got := (&cdbSession{elogRev: 2}).eventBatch(6); got != elogMaxBatchV2 {
		t.Errorf("rev 2 batch = %d, want %d", got, elogMaxBatchV2)
	}
	if got := (&cdbSession{elogRev: 1}).eventBatch(6); got != 6 {
		t.Errorf("rev 1 batch = %d, want 6 (unchanged)", got)
	}
}
