package e2e

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/openconfig/gnoi/file"
	"github.com/openconfig/grpctunnel/dialer"
	"github.com/openconfig/grpctunnel/tunnel"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	tpb "github.com/openconfig/grpctunnel/proto/tunnel"

	"github.com/credosemi/zf-gnmi/internal/lockfile"
)

// tunnelTargetType is what zf-gnmi registers as.
const tunnelTargetType = "GNMI_GNOI"

// tunnelServer is a grpctunnel server in the test process, standing in for the
// one a dial-out user runs (gnmic's, or one embedded in their collector).
type tunnelServer struct {
	addr    string
	ts      *tunnel.Server
	gs      *grpc.Server
	added   chan string
	deleted chan string
}

// startTunnelServer serves a tunnel server on addr ("127.0.0.1:0" for any port).
func startTunnelServer(t *testing.T, addr string, opts ...grpc.ServerOption) *tunnelServer {
	t.Helper()
	s := &tunnelServer{added: make(chan string, 16), deleted: make(chan string, 16)}
	ts, err := tunnel.NewServer(tunnel.ServerConfig{
		AddTargetHandler:    func(tg tunnel.Target) error { s.added <- tg.ID; return nil },
		DeleteTargetHandler: func(tg tunnel.Target) error { s.deleted <- tg.ID; return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for range ts.ErrorChan() { // the server blocks on reporting errors
		}
	}()
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	s.addr, s.ts, s.gs = lis.Addr().String(), ts, grpc.NewServer(opts...)
	tpb.RegisterTunnelServer(s.gs, ts)
	go func() { _ = s.gs.Serve(lis) }()
	t.Cleanup(s.gs.Stop)
	return s
}

// waitTarget waits for ch to report id.
func waitTarget(t *testing.T, ch <-chan string, id, what string) {
	t.Helper()
	select {
	case got := <-ch:
		if got != id {
			t.Fatalf("%s: target %q, want %q", what, got, id)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("%s: target %q not reported within 20s", what, id)
	}
}

// dial connects to target id through the tunnel server, as a collector with an
// embedded tunnel server does.
func (s *tunnelServer) dial(t *testing.T, id string) *grpc.ClientConn {
	t.Helper()
	d, err := dialer.FromServer(s.ts)
	if err != nil {
		t.Fatal(err)
	}
	// The dialer opens tunnel sessions on this context whenever gRPC connects,
	// which is lazily, so it lives as long as the test.
	conn, err := d.DialContext(t.Context(), id, tunnelTargetType, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial %s through the tunnel: %v", id, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func targetPrefix(id string) *gpb.Path { return &gpb.Path{Origin: "credo", Target: id} }

// checkTargets fails unless every notification's prefix carries id.
func checkTargets(t *testing.T, what string, notifs []*gpb.Notification, id string) {
	t.Helper()
	for i, n := range notifs {
		if got := n.GetPrefix().GetTarget(); got != id {
			t.Fatalf("%s: notification %d prefix target %q, want %q", what, i, got, id)
		}
	}
}

// TestDialOutServesThroughTunnel: with dial-in off, zf-gnmi registers with a
// tunnel server, and a collector reaching it only through the tunnel can read
// capabilities, change an interface's mode with Set, read telemetry with Get
// and Subscribe, and use gNOI File, every response echoing the prefix target.
func TestDialOutServesThroughTunnel(t *testing.T) {
	const id = "sw-e2e"
	ts := startTunnelServer(t, "127.0.0.1:0")
	startServerRaw(t, "0-1", simModulesDefault,
		"-listen", "", "-dial-out", ts.addr, "-dial-out-insecure", "-dial-out-target-id", id)
	waitTarget(t, ts.added, id, "registration")
	conn := ts.dial(t, id)
	client := gpb.NewGNMIClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	if _, err := client.Capabilities(ctx, &gpb.CapabilityRequest{}); err != nil {
		t.Fatalf("Capabilities: %v", err)
	}

	set, err := client.Set(ctx, &gpb.SetRequest{Prefix: targetPrefix(id), Update: []*gpb.Update{{
		Path: &gpb.Path{Elem: []*gpb.PathElem{
			{Name: "interfaces"}, {Name: "interface", Key: map[string]string{"name": "swp1,swp2"}}, {Name: "operation-mode"},
		}},
		Val: &gpb.TypedValue{Value: &gpb.TypedValue_StringVal{StringVal: "staging"}},
	}}})
	if err != nil {
		t.Fatalf("Set operation-mode: %v", err)
	}
	if got := set.GetPrefix().GetTarget(); got != id {
		t.Errorf("SetResponse prefix target %q, want %q", got, id)
	}

	// Staging collects: wait for telemetry over the tunnel.
	telemetryPath := &gpb.Path{Elem: []*gpb.PathElem{
		{Name: "interfaces"}, {Name: "interface"}, {Name: "target"}, {Name: "module"},
		{Name: "dport"}, {Name: "side"}, {Name: "telemetry"},
	}}
	var notifs []*gpb.Notification
	waitFor(t, "telemetry through the tunnel", func() bool {
		resp, err := client.Get(ctx, &gpb.GetRequest{Prefix: targetPrefix(id), Path: []*gpb.Path{telemetryPath}})
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		notifs = resp.GetNotification()
		return len(notifs) >= wantSamples
	})
	checkTargets(t, "Get", notifs, id)

	stream, err := client.Subscribe(ctx)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	if err := stream.Send(&gpb.SubscribeRequest{Request: &gpb.SubscribeRequest_Subscribe{Subscribe: &gpb.SubscriptionList{
		Mode: gpb.SubscriptionList_ONCE, Prefix: targetPrefix(id),
	}}}); err != nil {
		t.Fatalf("Subscribe send: %v", err)
	}
	var updates []*gpb.Notification
	for {
		resp, err := stream.Recv()
		if err != nil {
			t.Fatalf("Subscribe recv: %v", err)
		}
		if resp.GetSyncResponse() {
			break
		}
		updates = append(updates, resp.GetUpdate())
	}
	if len(updates) == 0 {
		t.Fatal("Subscribe ONCE sent no updates")
	}
	checkTargets(t, "Subscribe ONCE", updates, id)

	if _, err := file.NewFileClient(conn).Stat(ctx, &file.StatRequest{Path: "firmware/"}); err != nil {
		t.Fatalf("gNOI File Stat through the tunnel: %v", err)
	}
}

// TestDialOutReconnects: dial-in and dial-out run side by side, and when the
// tunnel server restarts zf-gnmi registers again by itself.
func TestDialOutReconnects(t *testing.T) {
	const id = "sw-reconnect"
	ts := startTunnelServer(t, "127.0.0.1:0")
	addr := startServerRaw(t, "0-1", simModulesDefault, "-dial-out", ts.addr, "-dial-out-insecure", "-dial-out-target-id", id)
	waitTarget(t, ts.added, id, "registration")

	ts.gs.Stop()
	ts = startTunnelServer(t, ts.addr)
	waitTarget(t, ts.added, id, "re-registration")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := gpb.NewGNMIClient(ts.dial(t, id)).Capabilities(ctx, &gpb.CapabilityRequest{}); err != nil {
		t.Fatalf("Capabilities through the new tunnel: %v", err)
	}

	direct, dctx, done := dialGNMI(t, addr) // dial-in still works beside it
	defer done()
	if _, err := direct.Capabilities(dctx, &gpb.CapabilityRequest{}); err != nil {
		t.Fatalf("Capabilities over dial-in: %v", err)
	}
}

// TestDialOutMutualTLS: with dial-out-ca, -cert and -key, zf-gnmi verifies the
// tunnel server and presents its client certificate; a switch whose
// certificate another CA signed is never registered.
func TestDialOutMutualTLS(t *testing.T) {
	dir := t.TempDir()
	ca := newTestCA(t, dir, "ca")
	serverCert, serverKey := ca.leaf(t, dir, "tunnel-server", x509.ExtKeyUsageServerAuth)
	clientCert, clientKey := ca.leaf(t, dir, "sw-mtls", x509.ExtKeyUsageClientAuth)
	other := newTestCA(t, dir, "other-ca")
	otherCert, otherKey := other.leaf(t, dir, "sw-rogue", x509.ExtKeyUsageClientAuth)

	opts, err := tunnel.ServermTLSCredsOpts(serverCert, serverKey, ca.certPath)
	if err != nil {
		t.Fatal(err)
	}
	ts := startTunnelServer(t, "127.0.0.1:0", opts...)

	startServerRaw(t, "0-1", simModulesDefault, "-dial-out", ts.addr, "-dial-out-target-id", "sw-mtls",
		"-dial-out-ca", ca.certPath, "-dial-out-cert", clientCert, "-dial-out-key", clientKey)
	waitTarget(t, ts.added, "sw-mtls", "mTLS registration")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := gpb.NewGNMIClient(ts.dial(t, "sw-mtls")).Capabilities(ctx, &gpb.CapabilityRequest{}); err != nil {
		t.Fatalf("Capabilities through the mTLS tunnel: %v", err)
	}

	startServerRaw(t, "2-3", simModulesDefault, "-dial-out", ts.addr, "-dial-out-target-id", "sw-rogue",
		"-dial-out-ca", ca.certPath, "-dial-out-cert", otherCert, "-dial-out-key", otherKey)
	select {
	case got := <-ts.added:
		t.Fatalf("target %q registered with a certificate the server's CA did not sign", got)
	case <-time.After(3 * time.Second):
	}
}

// TestDialOutSIGTERMWithOpenStream: a SIGTERM ends a Subscribe stream held open
// through the tunnel as it does over dial-in, then the switch deregisters and
// exits.
func TestDialOutSIGTERMWithOpenStream(t *testing.T) {
	const id = "sw-sigterm"
	ts := startTunnelServer(t, "127.0.0.1:0")
	lock := filepath.Join(t.TempDir(), "zf-gnmi.pid")
	startServer(t, "0-1", simModulesDefault, "-lock-file", lock, "-stop-timeout", "20s",
		"-dial-out", ts.addr, "-dial-out-insecure", "-dial-out-target-id", id)
	waitTarget(t, ts.added, id, "registration")
	b, err := os.ReadFile(lock)
	if err != nil {
		t.Fatalf("read lock file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatalf("lock file %q does not hold a pid", b)
	}

	sctx, scancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer scancel()
	stream, err := gpb.NewGNMIClient(ts.dial(t, id)).Subscribe(sctx)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	if err := stream.Send(&gpb.SubscribeRequest{Request: &gpb.SubscribeRequest_Subscribe{Subscribe: &gpb.SubscriptionList{
		Mode: gpb.SubscriptionList_STREAM,
	}}}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	for synced := false; !synced; {
		resp, err := stream.Recv()
		if err != nil {
			t.Fatalf("Recv before sync: %v", err)
		}
		synced = resp.GetSyncResponse()
	}
	ended := make(chan error, 1)
	go func() {
		for {
			if _, err := stream.Recv(); err != nil {
				ended <- err
				return
			}
		}
	}()

	start := time.Now()
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM %d: %v", pid, err)
	}
	const limit = 10 * time.Second
	select {
	case <-ended:
	case <-time.After(limit):
		t.Fatalf("tunneled stream still open %v after SIGTERM", limit)
	}
	waitTarget(t, ts.deleted, id, "deregistration")
	for {
		if l, err := lockfile.Acquire(lock); err == nil {
			l.Release()
			break
		}
		if time.Since(start) > limit {
			t.Fatalf("server still running %v after SIGTERM", limit)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// testCA is a throwaway certificate authority for the mTLS test.
type testCA struct {
	cert     *x509.Certificate
	key      *ecdsa.PrivateKey
	certPath string
}

func newTestCA(t *testing.T, dir, name string) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name+".crt")
	writePEM(t, path, "CERTIFICATE", der)
	return &testCA{cert: cert, key: key, certPath: path}
}

// leaf issues a certificate for 127.0.0.1 with the given extended key usage
// and returns its cert and key paths.
func (ca *testCA) leaf(t *testing.T, dir, name string, usage x509.ExtKeyUsage) (certPath, keyPath string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: name},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	certPath, keyPath = filepath.Join(dir, name+".crt"), filepath.Join(dir, name+".key")
	writePEM(t, certPath, "CERTIFICATE", der)
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	writePEM(t, keyPath, "EC PRIVATE KEY", keyDER)
	return certPath, keyPath
}
