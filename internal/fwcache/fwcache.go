// Package fwcache keeps uploaded firmware images on the switch, so one upload
// serves any number of modules.
//
// Images live in one directory as <sha256>.bin. An image is admitted only if
// it passes internal/fwimage's parse and checks, so anything a job
// reads from the cache is already known good. The cache is bounded: past its
// size limit the least recently used images are evicted, never one a running
// job has pinned. Losing the directory only means uploading again.
package fwcache

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/credosemi/zf-gnmi/internal/fwimage"
)

// MaxImageSize bounds one upload. Credo images are about 330 KB; a PACK bundle
// of several products stays far below this.
const MaxImageSize = 16 << 20

const ext = ".bin"

// Errors a caller can branch on.
var (
	ErrNotFound = errors.New("firmware image not in the cache")
	ErrPinned   = errors.New("firmware image is in use by a running job")
	ErrTooLarge = errors.New("firmware image too large")
)

// ImageInfo describes one image in a cached file (one for a plain image, one
// per entry for a PACK bundle).
type ImageInfo struct {
	ProductID fwimage.ProductID `json:"product_id"`
	Version   fwimage.Version   `json:"version"`
	Size      int               `json:"size"`
}

// Entry is one cached file.
type Entry struct {
	SHA256 string         `json:"sha256"`
	Size   int64          `json:"size"`
	Format fwimage.Format `json:"format"`
	Images []ImageInfo    `json:"images"`
	Used   time.Time      `json:"used"` // last upload or job use (the file's mtime)
	Pinned bool           `json:"pinned"`
}

// Cache is the on-disk image cache.
type Cache struct {
	dir   string
	limit int64
	log   *slog.Logger

	mu      sync.Mutex
	entries map[string]*Entry
	pins    map[string]int
}

// Open opens (creating if needed) the cache in dir, bounded to limit bytes.
// Files that are not valid images are removed.
func Open(dir string, limit int64, log *slog.Logger) (*Cache, error) {
	if log == nil {
		log = slog.Default()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("firmware cache: %w", err)
	}
	c := &Cache{dir: dir, limit: limit, log: log, entries: map[string]*Entry{}, pins: map[string]int{}}
	names, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("firmware cache: %w", err)
	}
	for _, d := range names {
		name := d.Name()
		path := filepath.Join(dir, name)
		if d.IsDir() {
			continue
		}
		sha, ok := strings.CutSuffix(name, ext)
		if !ok || !validSHA(sha) {
			_ = os.Remove(path) // a leftover temp file, or something not ours
			continue
		}
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		e, err := describe(b)
		if err != nil || e.SHA256 != sha {
			log.Warn("firmware cache: removing an invalid image", "file", name, "err", err)
			_ = os.Remove(path)
			continue
		}
		if fi, err := d.Info(); err == nil {
			e.Used = fi.ModTime()
		}
		c.entries[sha] = e
	}
	// A lowered firmware-cache-size takes effect now, not at the next upload.
	c.evictLocked("")
	return c, nil
}

// Dir is the cache directory.
func (c *Cache) Dir() string { return c.dir }

// Put admits an image read from r. It fails with a fwimage error if the image
// does not pass fwimage's checks, and with ErrTooLarge past MaxImageSize or the
// cache limit. wantSHA, when not empty, must match the content. Putting an
// image already cached only refreshes its use time.
func (c *Cache) Put(r io.Reader, wantSHA string) (*Entry, error) {
	b, err := io.ReadAll(io.LimitReader(r, MaxImageSize+1))
	if err != nil {
		return nil, err
	}
	if len(b) > MaxImageSize {
		return nil, fmt.Errorf("%w: over %d bytes", ErrTooLarge, MaxImageSize)
	}
	return c.PutBytes(b, wantSHA)
}

// PutBytes is Put for an image already in memory.
func (c *Cache) PutBytes(b []byte, wantSHA string) (*Entry, error) {
	if int64(len(b)) > c.limit {
		return nil, fmt.Errorf("%w: %d bytes, cache limit %d", ErrTooLarge, len(b), c.limit)
	}
	e, err := describe(b)
	if err != nil {
		return nil, err
	}
	if wantSHA != "" && !strings.EqualFold(wantSHA, e.SHA256) {
		return nil, fmt.Errorf("firmware image SHA-256 %s does not match the %s given", e.SHA256, wantSHA)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	path := c.path(e.SHA256)
	now := time.Now()
	if old, ok := c.entries[e.SHA256]; ok {
		old.Used = now
		_ = os.Chtimes(path, now, now)
		return c.copyOf(old), nil
	}
	tmp, err := os.CreateTemp(c.dir, ".upload-*")
	if err != nil {
		return nil, err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return nil, err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		return nil, err
	}
	e.Used = now
	c.entries[e.SHA256] = e
	c.evictLocked(e.SHA256)
	return c.copyOf(e), nil
}

// Get returns the parsed image file with sha and pins it until release is
// called, so eviction and Remove leave it alone while a job uses it.
func (c *Cache) Get(sha string) (*fwimage.File, func(), error) {
	sha = strings.ToLower(sha)
	c.mu.Lock()
	e, ok := c.entries[sha]
	if ok {
		c.pins[sha]++
		e.Used = time.Now()
	}
	c.mu.Unlock()
	if !ok {
		return nil, nil, fmt.Errorf("%w: %s", ErrNotFound, sha)
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			c.mu.Lock()
			if c.pins[sha]--; c.pins[sha] <= 0 {
				delete(c.pins, sha)
			}
			c.mu.Unlock()
		})
	}
	b, err := os.ReadFile(c.path(sha))
	if err != nil {
		release()
		return nil, nil, fmt.Errorf("%w: %s: %v", ErrNotFound, sha, err)
	}
	now := time.Now()
	_ = os.Chtimes(c.path(sha), now, now)
	f, err := fwimage.Parse(b)
	if err != nil {
		release()
		return nil, nil, err
	}
	return f, release, nil
}

// List returns every cached image, most recently used first.
func (c *Cache) List() []Entry {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]Entry, 0, len(c.entries))
	for _, e := range c.entries {
		out = append(out, *c.copyOf(e))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Used.After(out[j].Used) })
	return out
}

// Remove deletes an image no job has pinned.
func (c *Cache) Remove(sha string) error {
	sha = strings.ToLower(sha)
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.entries[sha]; !ok {
		return fmt.Errorf("%w: %s", ErrNotFound, sha)
	}
	if c.pins[sha] > 0 {
		return fmt.Errorf("%w: %s", ErrPinned, sha)
	}
	delete(c.entries, sha)
	if err := os.Remove(c.path(sha)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// evictLocked removes least recently used unpinned images (never keep) until
// the cache fits its limit.
func (c *Cache) evictLocked(keep string) {
	var total int64
	for _, e := range c.entries {
		total += e.Size
	}
	if total <= c.limit {
		return
	}
	var victims []*Entry
	for sha, e := range c.entries {
		if sha != keep && c.pins[sha] == 0 {
			victims = append(victims, e)
		}
	}
	sort.Slice(victims, func(i, j int) bool { return victims[i].Used.Before(victims[j].Used) })
	for _, e := range victims {
		if total <= c.limit {
			return
		}
		delete(c.entries, e.SHA256)
		_ = os.Remove(c.path(e.SHA256))
		total -= e.Size
		c.log.Info("firmware cache: evicted", "sha256", e.SHA256, "size", e.Size)
	}
}

func (c *Cache) path(sha string) string { return filepath.Join(c.dir, sha+ext) }

func (c *Cache) copyOf(e *Entry) *Entry {
	cp := *e
	cp.Images = append([]ImageInfo(nil), e.Images...)
	cp.Pinned = c.pins[e.SHA256] > 0
	return &cp
}

// describe parses and checks b and summarises it.
func describe(b []byte) (*Entry, error) {
	f, err := fwimage.Parse(b)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(b)
	e := &Entry{SHA256: hex.EncodeToString(sum[:]), Size: int64(len(b)), Format: f.Format}
	for _, im := range f.Images {
		e.Images = append(e.Images, ImageInfo{ProductID: im.ProductID, Version: im.Version, Size: im.Len()})
	}
	return e, nil
}

func validSHA(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == 32 && strings.ToLower(s) == s
}
