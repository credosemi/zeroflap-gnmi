// Package gnoiserver serves gNOI on the daemon's gRPC listener. Only the File
// service's firmware-image subset is implemented:
//
//   - Put "firmware/<name>": upload an image into the firmware cache. The image
//     must pass internal/fwimage's checks and, when the client sends a
//     hash, match it. It is stored by its SHA-256; <name> is informational.
//   - Stat "firmware/" (or "firmware/<sha256>.bin"): list cached images.
//   - Remove "firmware/<sha256>.bin": delete an image no running job uses.
//
// Every other path, and Get / TransferToRemote, is refused. The service shares
// the listener's TLS with gNMI and has the same (no) authentication.
package gnoiserver

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"crypto/sha512"
	"errors"
	"hash"
	"io"
	"strings"
	"sync"

	"github.com/openconfig/gnoi/file"
	"github.com/openconfig/gnoi/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/credosemi/zf-gnmi/internal/fwcache"
	"github.com/credosemi/zf-gnmi/internal/fwimage"
)

// Prefix is the only remote path family the File service accepts.
const Prefix = "firmware/"

// FileServer is the gNOI File service over the firmware cache.
type FileServer struct {
	file.UnimplementedFileServer
	cache *fwcache.Cache

	stopping chan struct{}
	stopOnce sync.Once
}

// New returns the File service over cache.
func New(cache *fwcache.Cache) *FileServer {
	return &FileServer{cache: cache, stopping: make(chan struct{})}
}

// Shutdown ends in-flight uploads with Unavailable so a graceful stop does not
// wait on a client that is still streaming (as gnmiserver.Shutdown does for
// Subscribe).
func (s *FileServer) Shutdown() { s.stopOnce.Do(func() { close(s.stopping) }) }

// Put receives one image: an open message, the contents in any number of
// chunks, then an optional hash.
func (s *FileServer) Put(stream file.File_PutServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	open := first.GetOpen()
	if open == nil {
		return status.Error(codes.InvalidArgument, "the first message must be open (remote_file)")
	}
	if _, err := firmwareName(open.GetRemoteFile()); err != nil {
		return err
	}
	var buf bytes.Buffer
	var sent *types.HashType
	for {
		select {
		case <-s.stopping:
			return status.Error(codes.Unavailable, "server shutting down")
		default:
		}
		req, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if c := req.GetContents(); c != nil {
			if sent != nil {
				return status.Error(codes.InvalidArgument, "contents after the hash")
			}
			if buf.Len()+len(c) > fwcache.MaxImageSize {
				return status.Errorf(codes.ResourceExhausted, "image over %d bytes", fwcache.MaxImageSize)
			}
			buf.Write(c)
			continue
		}
		if h := req.GetHash(); h != nil {
			sent = h
			continue
		}
		return status.Error(codes.InvalidArgument, "unexpected message after open")
	}
	b := buf.Bytes()
	if sent != nil {
		if err := checkHash(sent, b); err != nil {
			return err
		}
	}
	if _, err := s.cache.PutBytes(b, ""); err != nil {
		return cacheStatus(err)
	}
	return stream.SendAndClose(&file.PutResponse{})
}

// Stat lists cached images ("firmware" or "firmware/"), or one image.
func (s *FileServer) Stat(_ context.Context, req *file.StatRequest) (*file.StatResponse, error) {
	p := strings.TrimPrefix(strings.TrimSpace(req.GetPath()), "/")
	one := ""
	if p != strings.TrimSuffix(Prefix, "/") && p != Prefix {
		sha, err := shaName(p)
		if err != nil {
			return nil, err
		}
		one = sha
	}
	resp := &file.StatResponse{}
	for _, e := range s.cache.List() {
		if one != "" && e.SHA256 != one {
			continue
		}
		resp.Stats = append(resp.Stats, &file.StatInfo{
			Path:         Prefix + e.SHA256 + ".bin",
			LastModified: uint64(e.Used.UnixNano()),
			Permissions:  0o644,
			Size:         uint64(e.Size),
		})
	}
	if one != "" && len(resp.Stats) == 0 {
		return nil, status.Errorf(codes.NotFound, "%s%s.bin is not cached", Prefix, one)
	}
	return resp, nil
}

// Remove deletes one cached image.
func (s *FileServer) Remove(_ context.Context, req *file.RemoveRequest) (*file.RemoveResponse, error) {
	sha, err := shaName(strings.TrimPrefix(strings.TrimSpace(req.GetRemoteFile()), "/"))
	if err != nil {
		return nil, err
	}
	if err := s.cache.Remove(sha); err != nil {
		return nil, cacheStatus(err)
	}
	return &file.RemoveResponse{}, nil
}

// firmwareName checks a Put path is firmware/<name> and returns <name>.
func firmwareName(remote string) (string, error) {
	p := strings.TrimPrefix(strings.TrimSpace(remote), "/")
	name, ok := strings.CutPrefix(p, Prefix)
	if !ok || name == "" || strings.Contains(name, "/") {
		return "", status.Errorf(codes.InvalidArgument, "only %s<name> is accepted, got %q", Prefix, remote)
	}
	return name, nil
}

// shaName extracts the SHA-256 from firmware/<sha256>[.bin].
func shaName(p string) (string, error) {
	name, err := firmwareName(p)
	if err != nil {
		return "", err
	}
	sha := strings.ToLower(strings.TrimSuffix(name, ".bin"))
	if len(sha) != 64 || strings.Trim(sha, "0123456789abcdef") != "" {
		return "", status.Errorf(codes.InvalidArgument, "%q is not %s<sha256>.bin", p, Prefix)
	}
	return sha, nil
}

// checkHash verifies the client's hash of the content (SHA-256, SHA-512 or
// MD5, as gNOI allows).
func checkHash(h *types.HashType, b []byte) error {
	var d hash.Hash
	switch h.GetMethod() {
	case types.HashType_SHA256:
		d = sha256.New()
	case types.HashType_SHA512:
		d = sha512.New()
	case types.HashType_MD5:
		d = md5.New()
	default:
		return status.Errorf(codes.InvalidArgument, "unsupported hash method %v", h.GetMethod())
	}
	d.Write(b)
	if !bytes.Equal(d.Sum(nil), h.GetHash()) {
		return status.Error(codes.DataLoss, "content does not match the hash sent")
	}
	return nil
}

// cacheStatus maps a cache or image error to a gRPC status naming the check
// that failed.
func cacheStatus(err error) error {
	switch {
	case errors.Is(err, fwimage.ErrFormat), errors.Is(err, fwimage.ErrCRC), errors.Is(err, fwimage.ErrProduct):
		return status.Errorf(codes.InvalidArgument, "firmware image refused: %v", err)
	case errors.Is(err, fwcache.ErrTooLarge):
		return status.Errorf(codes.ResourceExhausted, "%v", err)
	case errors.Is(err, fwcache.ErrNotFound):
		return status.Errorf(codes.NotFound, "%v", err)
	case errors.Is(err, fwcache.ErrPinned):
		return status.Errorf(codes.FailedPrecondition, "%v", err)
	default:
		return status.Errorf(codes.Internal, "%v", err)
	}
}
