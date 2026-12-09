package dialout

import (
	"context"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/openconfig/grpctunnel/tunnel"
	"google.golang.org/grpc"

	tpb "github.com/openconfig/grpctunnel/proto/tunnel"
)

func TestMain(m *testing.M) {
	retryMin, retryMax = 20*time.Millisecond, 100*time.Millisecond
	os.Exit(m.Run())
}

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// tunnelServer is an in-process grpctunnel server that reports target
// registrations and removals.
type tunnelServer struct {
	addr    string
	ts      *tunnel.Server
	gs      *grpc.Server
	added   chan string
	deleted chan string
}

// startTunnelServer serves a tunnel server on addr ("127.0.0.1:0" for any port).
func startTunnelServer(t *testing.T, addr string) *tunnelServer {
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
	s.addr, s.ts, s.gs = lis.Addr().String(), ts, grpc.NewServer()
	tpb.RegisterTunnelServer(s.gs, ts)
	go func() { _ = s.gs.Serve(lis) }()
	t.Cleanup(s.gs.Stop)
	return s
}

func wait(t *testing.T, ch <-chan string, want, what string) {
	t.Helper()
	select {
	case got := <-ch:
		if got != want {
			t.Fatalf("%s: got %q, want %q", what, got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: nothing within 5s", what)
	}
}

func start(t *testing.T, id string, servers ...string) *Listener {
	t.Helper()
	l, err := Start(Options{Servers: servers, TargetID: id, Insecure: true, Keepalive: time.Minute}, quiet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Shutdown)
	return l
}

// session opens a session to id through the tunnel server, as a collector does.
func (s *tunnelServer) session(t *testing.T, id string) net.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := tunnel.ServerConn(ctx, s.ts, &tunnel.Target{ID: id, Type: TargetType})
	if err != nil {
		t.Fatalf("session to %s: %v", id, err)
	}
	return c
}

// accept waits for the listener to hand out a session.
func accept(t *testing.T, l *Listener) net.Conn {
	t.Helper()
	ch := make(chan net.Conn, 1)
	go func() {
		c, err := l.Accept()
		if err == nil {
			ch <- c
		}
	}()
	select {
	case c := <-ch:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("no session accepted within 5s")
		return nil
	}
}

func TestSessionReachesAccept(t *testing.T) {
	srv := startTunnelServer(t, "127.0.0.1:0")
	l := start(t, "sw1", srv.addr)
	wait(t, srv.added, "sw1", "registration")

	collector := srv.session(t, "sw1")
	switchSide := accept(t, l)
	if got := switchSide.RemoteAddr().String(); got != srv.addr {
		t.Errorf("RemoteAddr = %q, want the tunnel server %q", got, srv.addr)
	}
	if _, err := collector.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(switchSide, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("switch read %q, %v", buf, err)
	}
	if _, err := switchSide.Write([]byte("pong")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(collector, buf); err != nil || string(buf) != "pong" {
		t.Fatalf("collector read %q, %v", buf, err)
	}
}

func TestReconnectsAfterServerRestart(t *testing.T) {
	srv := startTunnelServer(t, "127.0.0.1:0")
	l := start(t, "sw1", srv.addr)
	wait(t, srv.added, "sw1", "registration")

	srv.gs.Stop()
	srv = startTunnelServer(t, srv.addr)
	wait(t, srv.added, "sw1", "re-registration")
	srv.session(t, "sw1")
	accept(t, l)
}

func TestReconnectsWhenServerStartsLater(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	lis.Close() // nothing listens yet
	start(t, "sw1", addr)
	time.Sleep(100 * time.Millisecond) // a few failed attempts
	srv := startTunnelServer(t, addr)
	wait(t, srv.added, "sw1", "registration")
}

// A second switch registering an ID already taken is refused and keeps
// retrying; once the first leaves, it gets the ID.
func TestDuplicateTargetIDRetried(t *testing.T) {
	srv := startTunnelServer(t, "127.0.0.1:0")
	first := start(t, "sw1", srv.addr)
	wait(t, srv.added, "sw1", "first registration")
	start(t, "sw1", srv.addr)
	select {
	case id := <-srv.added:
		t.Fatalf("duplicate %q was registered", id)
	case <-time.After(200 * time.Millisecond):
	}
	first.Shutdown()
	wait(t, srv.deleted, "sw1", "first removed")
	wait(t, srv.added, "sw1", "second registration")
}

// After Close, a new session is closed at once, and the tunnel stays
// registered (no error tears it down).
func TestCloseRefusesNewSessionsKeepsTunnel(t *testing.T) {
	srv := startTunnelServer(t, "127.0.0.1:0")
	l := start(t, "sw1", srv.addr)
	wait(t, srv.added, "sw1", "registration")
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Accept(); err != net.ErrClosed {
		t.Fatalf("Accept after Close = %v, want net.ErrClosed", err)
	}
	for i := 0; i < 2; i++ {
		c := srv.session(t, "sw1")
		done := make(chan error, 1)
		go func() { _, err := c.Read(make([]byte, 1)); done <- err }()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("read on a refused session returned data")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("refused session was not closed")
		}
	}
	select {
	case <-srv.deleted:
		t.Fatal("Close tore the tunnel down")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestShutdownDeregisters(t *testing.T) {
	srv := startTunnelServer(t, "127.0.0.1:0")
	l := start(t, "sw1", srv.addr)
	wait(t, srv.added, "sw1", "registration")
	done := make(chan struct{})
	go func() { l.Shutdown(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown did not return")
	}
	wait(t, srv.deleted, "sw1", "removal")
}

func TestSeveralServers(t *testing.T) {
	a, b := startTunnelServer(t, "127.0.0.1:0"), startTunnelServer(t, "127.0.0.1:0")
	start(t, "sw1", a.addr, b.addr)
	wait(t, a.added, "sw1", "registration with a")
	wait(t, b.added, "sw1", "registration with b")
	b.gs.Stop()
	a.session(t, "sw1") // a is unaffected by b going away
}

func TestStartChecksFiles(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.pem")
	notPEM := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(notPEM, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, o := range []Options{
		{CA: missing},
		{CA: notPEM},
	} {
		o.Servers, o.TargetID = []string{"127.0.0.1:1"}, "sw1"
		if err := CheckFiles(o); err == nil {
			t.Errorf("CheckFiles(%+v) expected an error", o)
		}
		if _, err := Start(o, quiet); err == nil {
			t.Errorf("Start(%+v) expected an error", o)
		}
	}
	if err := CheckFiles(Options{Insecure: true}); err != nil {
		t.Errorf("insecure: %v", err)
	}
}
