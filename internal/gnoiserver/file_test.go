package gnoiserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"testing"

	"github.com/openconfig/gnoi/file"
	"github.com/openconfig/gnoi/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/credosemi/zf-gnmi/internal/fwcache"
	"github.com/credosemi/zf-gnmi/internal/fwimage"
)

func client(t *testing.T) (file.FileClient, *fwcache.Cache) {
	t.Helper()
	cache, err := fwcache.Open(t.TempDir(), 1<<20, nil)
	if err != nil {
		t.Fatal(err)
	}
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	file.RegisterFileServer(srv, New(cache))
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///buf",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return file.NewFileClient(conn), cache
}

func image() []byte {
	p := make([]byte, 3000)
	for i := range p {
		p[i] = byte(i)
	}
	return fwimage.Build(fwimage.ProductID{Major: 34, Minor: 32}, fwimage.Version{Major: 0, Minor: 3, Build: 1}, p)
}

// put uploads b to remote in chunks of 1000, with a SHA-256 hash unless hash is nil.
func put(c file.FileClient, remote string, b, hash []byte) error {
	s, err := c.Put(context.Background())
	if err != nil {
		return err
	}
	if err := s.Send(&file.PutRequest{Request: &file.PutRequest_Open{Open: &file.PutRequest_Details{RemoteFile: remote, Permissions: 0o644}}}); err != nil {
		return err
	}
	for i := 0; i < len(b); i += 1000 {
		end := min(i+1000, len(b))
		if err := s.Send(&file.PutRequest{Request: &file.PutRequest_Contents{Contents: b[i:end]}}); err != nil {
			return err
		}
	}
	if hash != nil {
		if err := s.Send(&file.PutRequest{Request: &file.PutRequest_Hash{Hash: &types.HashType{Method: types.HashType_SHA256, Hash: hash}}}); err != nil {
			return err
		}
	}
	_, err = s.CloseAndRecv()
	return err
}

func code(err error) codes.Code { return status.Code(err) }

func TestPutStatRemove(t *testing.T) {
	c, cache := client(t)
	b := image()
	sum := sha256.Sum256(b)
	sha := hex.EncodeToString(sum[:])
	if err := put(c, "firmware/image-0.3.1.bin", b, sum[:]); err != nil {
		t.Fatalf("put: %v", err)
	}
	if l := cache.List(); len(l) != 1 || l[0].SHA256 != sha {
		t.Fatalf("cache %+v", l)
	}
	st, err := c.Stat(context.Background(), &file.StatRequest{Path: "firmware/"})
	if err != nil || len(st.Stats) != 1 || st.Stats[0].Path != "firmware/"+sha+".bin" || st.Stats[0].Size != uint64(len(b)) {
		t.Fatalf("stat dir: %v %+v", err, st)
	}
	if _, err := c.Stat(context.Background(), &file.StatRequest{Path: "/firmware/" + sha + ".bin"}); err != nil {
		t.Fatalf("stat one: %v", err)
	}
	if _, err := c.Remove(context.Background(), &file.RemoveRequest{RemoteFile: "firmware/" + sha + ".bin"}); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if _, err := c.Stat(context.Background(), &file.StatRequest{Path: "firmware/" + sha + ".bin"}); code(err) != codes.NotFound {
		t.Fatalf("stat removed: %v", err)
	}
}

func TestPutRefusals(t *testing.T) {
	c, cache := client(t)
	good := image()
	bad := append([]byte(nil), good...)
	bad[1000] ^= 0xFF
	cases := []struct {
		name   string
		remote string
		b      []byte
		hash   []byte
		want   codes.Code
	}{
		{"outside firmware/", "etc/passwd", good, nil, codes.InvalidArgument},
		{"nested path", "firmware/a/b.bin", good, nil, codes.InvalidArgument},
		{"corrupt image", "firmware/x.bin", bad, nil, codes.InvalidArgument},
		{"hash mismatch", "firmware/x.bin", good, make([]byte, 32), codes.DataLoss},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := put(c, tc.remote, tc.b, tc.hash); code(err) != tc.want {
				t.Fatalf("err %v, want %v", err, tc.want)
			}
		})
	}
	if len(cache.List()) != 0 {
		t.Fatal("a refused upload was cached")
	}
	if _, err := c.Remove(context.Background(), &file.RemoveRequest{RemoteFile: "firmware/nope"}); code(err) != codes.InvalidArgument {
		t.Fatalf("remove bad name: %v", err)
	}
}

func TestRemovePinnedRefused(t *testing.T) {
	c, cache := client(t)
	e, err := cache.PutBytes(image(), "")
	if err != nil {
		t.Fatal(err)
	}
	_, release, _ := cache.Get(e.SHA256)
	defer release()
	if _, err := c.Remove(context.Background(), &file.RemoveRequest{RemoteFile: "firmware/" + e.SHA256 + ".bin"}); code(err) != codes.FailedPrecondition {
		t.Fatalf("remove pinned: %v", err)
	}
}
