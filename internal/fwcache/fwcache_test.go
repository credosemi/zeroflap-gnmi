package fwcache

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/credosemi/zf-gnmi/internal/fwimage"
)

func img(build, size int) []byte {
	p := bytes.Repeat([]byte{byte(build)}, size)
	return fwimage.Build(fwimage.ProductID{Major: 30, Minor: 31}, fwimage.Version{Major: 0, Minor: 5, Build: build}, p)
}

func TestPutGetList(t *testing.T) {
	c, err := Open(t.TempDir(), 1<<20, nil)
	if err != nil {
		t.Fatal(err)
	}
	e, err := c.PutBytes(img(19, 1000), "")
	if err != nil {
		t.Fatal(err)
	}
	if e.Format != fwimage.FormatPlain || len(e.Images) != 1 || e.Images[0].Version.Build != 19 || e.Size != 1256 {
		t.Fatalf("entry %+v", e)
	}
	f, release, err := c.Get(e.SHA256)
	if err != nil || f.Images[0].Version.Build != 19 {
		t.Fatalf("get: %v", err)
	}
	if l := c.List(); len(l) != 1 || !l[0].Pinned {
		t.Fatalf("list while pinned %+v", l)
	}
	if err := c.Remove(e.SHA256); !errors.Is(err, ErrPinned) {
		t.Fatalf("remove pinned: %v", err)
	}
	release()
	release() // idempotent
	if err := c.Remove(e.SHA256); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if _, _, err := c.Get(e.SHA256); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get removed: %v", err)
	}
}

func TestPutRejects(t *testing.T) {
	c, _ := Open(t.TempDir(), 1<<20, nil)
	bad := img(19, 500)
	bad[300] ^= 0xFF
	if _, err := c.PutBytes(bad, ""); !errors.Is(err, fwimage.ErrCRC) {
		t.Fatalf("corrupt image: %v", err)
	}
	good := img(19, 500)
	if _, err := c.PutBytes(good, "00"+string(bytes.Repeat([]byte("0"), 62))); err == nil {
		t.Fatal("wrong SHA accepted")
	}
	small, _ := Open(t.TempDir(), 500, nil) // the image is 756 bytes
	if _, err := small.PutBytes(good, ""); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("over the cache limit: %v", err)
	}
	if len(c.List()) != 0 {
		t.Fatal("rejected images were kept")
	}
}

func TestEvictsLRUButNotPinned(t *testing.T) {
	c, _ := Open(t.TempDir(), 3000, nil) // room for two 1256-byte images
	a, _ := c.PutBytes(img(1, 1000), "")
	time.Sleep(10 * time.Millisecond)
	b, _ := c.PutBytes(img(2, 1000), "")
	_, release, _ := c.Get(a.SHA256) // pin and touch a: b is now the LRU
	defer release()
	time.Sleep(10 * time.Millisecond)
	if _, err := c.PutBytes(img(3, 1000), ""); err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, e := range c.List() {
		have[e.SHA256] = true
	}
	if !have[a.SHA256] || have[b.SHA256] || len(have) != 2 {
		t.Fatalf("after eviction %v (a pinned, b least recent)", have)
	}
}

func TestReopenKeepsValidDropsJunk(t *testing.T) {
	dir := t.TempDir()
	c, _ := Open(dir, 1<<20, nil)
	e, _ := c.PutBytes(img(19, 800), "")
	_ = os.WriteFile(filepath.Join(dir, ".upload-123"), []byte("partial"), 0o644)
	bad := filepath.Join(dir, string(bytes.Repeat([]byte("a"), 64))+".bin")
	_ = os.WriteFile(bad, []byte("not an image"), 0o644)
	c2, err := Open(dir, 1<<20, nil)
	if err != nil {
		t.Fatal(err)
	}
	if l := c2.List(); len(l) != 1 || l[0].SHA256 != e.SHA256 {
		t.Fatalf("reopened %+v", l)
	}
	if _, err := os.Stat(bad); !os.IsNotExist(err) {
		t.Fatal("invalid image kept")
	}
}
