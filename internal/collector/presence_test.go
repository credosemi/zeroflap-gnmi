package collector

import (
	"io"
	"io/fs"
	"log/slog"
	"slices"
	"testing"
)

// fakeSysfs is a path -> contents map; missing paths read as fs.ErrNotExist.
type fakeSysfs map[string]string

func (f fakeSysfs) read(path string) ([]byte, error) {
	v, ok := f[path]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return []byte(v + "\n"), nil
}

func testPoller(files fakeSysfs, modules ...int) (*presencePoller, *[]int) {
	var invalidated []int
	return &presencePoller{
		modules:    modules,
		moduleRoot: "/sx",
		netRoot:    "/net",
		iface:      func(m int) string { return "swp" + string(rune('1'+m)) },
		invalidate: func(m int) { invalidated = append(invalidated, m) },
		readFile:   files.read,
		log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	}, &invalidated
}

func TestPresencePollerTriggersOnChange(t *testing.T) {
	// swp1 is broken out (swp1s0 is read, not swp1); swp2 is not.
	files := fakeSysfs{
		"/sx/asic0/module0/present":   "1",
		"/net/swp1s0/carrier_changes": "2",
		"/net/swp1/carrier_changes":   "99",
		"/sx/asic0/module1/present":   "1",
		"/net/swp2/carrier_changes":   "5",
	}
	p, invalidated := testPoller(files, 0, 1)

	p.poll()
	if len(*invalidated) != 0 {
		t.Fatalf("baseline poll invalidated %v, want nothing", *invalidated)
	}
	p.poll()
	if len(*invalidated) != 0 {
		t.Fatalf("unchanged poll invalidated %v, want nothing", *invalidated)
	}

	files["/net/swp1s0/carrier_changes"] = "4"
	files["/net/swp1/carrier_changes"] = "100" // ignored: swp1s0 exists
	p.poll()
	if !slices.Equal(*invalidated, []int{0}) {
		t.Fatalf("carrier change on swp1s0: invalidated %v, want [0]", *invalidated)
	}

	*invalidated = nil
	files["/sx/asic0/module1/present"] = "0"
	p.poll()
	if !slices.Equal(*invalidated, []int{1}) {
		t.Fatalf("present change on module 1: invalidated %v, want [1]", *invalidated)
	}

	*invalidated = nil
	delete(files, "/sx/asic0/module1/present") // file vanished: also a change
	p.poll()
	if !slices.Equal(*invalidated, []int{1}) {
		t.Fatalf("present file gone on module 1: invalidated %v, want [1]", *invalidated)
	}
}

func TestPresencePollerNoFiles(t *testing.T) {
	p, invalidated := testPoller(fakeSysfs{}, 0, 1, 2)
	p.poll()
	p.poll()
	if len(*invalidated) != 0 || !p.warnedEmpty {
		t.Fatalf("no signal files: invalidated %v, warned %v; want nothing invalidated and one warning", *invalidated, p.warnedEmpty)
	}
}

func TestPresencePollerCachesCarrierDevice(t *testing.T) {
	files := fakeSysfs{
		"/sx/asic0/module0/present": "1",
		"/net/swp1/carrier_changes": "5",
	}
	p, invalidated := testPoller(files, 0)
	reads := map[string]int{}
	p.readFile = func(path string) ([]byte, error) {
		reads[path]++
		return files.read(path)
	}

	p.poll() // baseline: probes swp1s0 (missing), then swp1
	p.poll()
	p.poll()
	if got := reads["/net/swp1s0/carrier_changes"]; got != 1 {
		t.Fatalf("swp1s0 read %d times over 3 polls, want 1 (swp1 cached after the first)", got)
	}
	if got := reads["/net/swp1/carrier_changes"]; got != 3 {
		t.Fatalf("swp1 read %d times over 3 polls, want 3", got)
	}

	// The cage is broken out: swp1 goes away and swp1s0 appears. The same poll
	// re-probes, so the reading moves to swp1s0 instead of going blank.
	delete(files, "/net/swp1/carrier_changes")
	files["/net/swp1s0/carrier_changes"] = "7"
	p.poll()
	if got := p.last[0].carrier; got != "7" {
		t.Fatalf("after breakout: carrier %q, want 7 from swp1s0", got)
	}
	if p.dev[0] != "swp1s0" {
		t.Fatalf("after breakout: cached device %q, want swp1s0", p.dev[0])
	}
	if !slices.Equal(*invalidated, []int{0}) {
		t.Fatalf("after breakout: invalidated %v, want [0] (the counter changed)", *invalidated)
	}
}
