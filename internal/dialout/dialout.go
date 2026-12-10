// Package dialout connects zf-gnmi out to tunnel servers over the OpenConfig
// gRPC tunnel (github.com/openconfig/grpctunnel), for switches a collector
// cannot dial: behind NAT or a one-way firewall, or where no listening port is
// allowed.
//
// zf-gnmi is a tunnel client. For each configured tunnel server it opens a
// Register stream and registers one target, its target ID with type GNMI_GNOI.
// A collector asks the tunnel server for a session to that target (embedding
// the server, or as a tunnel client the server bridges to); the server asks
// zf-gnmi over the Register stream, zf-gnmi opens a Tunnel stream back, and the
// stream reaches the gRPC server through Listener.Accept as one more
// connection. gNMI and gNOI are served over it unchanged, inside zf-gnmi's own
// TLS when that is on.
package dialout

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"os"
	"sync"
	"time"

	"github.com/openconfig/grpctunnel/tunnel"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"

	tpb "github.com/openconfig/grpctunnel/proto/tunnel"
)

// TargetType is the type zf-gnmi registers: the tunnel's standard name for a
// gNMI and gNOI server.
const TargetType = "GNMI_GNOI"

// Options configure the tunnel clients (config's dial-out settings).
type Options struct {
	// Servers are the tunnel servers, host:port. Each gets its own tunnel
	// client, so one being down does not affect the others.
	Servers []string
	// TargetID is the registered target ID; it must be unique per server.
	TargetID string
	// CA verifies the servers (TLS); with Cert and Key, zf-gnmi also presents
	// a client certificate (mutual TLS). Insecure is plaintext, and excludes
	// the files.
	CA, Cert, Key string
	Insecure      bool
	// Keepalive is the gRPC keepalive ping interval on each outbound
	// connection. The Register stream is idle most of the time, so without it a
	// connection a NAT or firewall dropped would go unnoticed.
	Keepalive time.Duration
}

// Retry backoff between attempts to reach a tunnel server: doubling from
// retryMin to retryMax, with ±50% jitter, never giving up. A tunnel that stayed
// up for stableAfter starts again from retryMin. Tests shorten them.
var (
	retryMin    = time.Second
	retryMax    = time.Minute
	stableAfter = time.Minute
)

// keepaliveTimeout is how long a keepalive ping may go unanswered before the
// connection is considered dead.
const keepaliveTimeout = 20 * time.Second

// CheckFiles loads the CA and key pair the options name, without connecting:
// what -check-config verifies.
func CheckFiles(o Options) error {
	_, err := transportCredentials(o)
	return err
}

func transportCredentials(o Options) (credentials.TransportCredentials, error) {
	if o.Insecure {
		return insecure.NewCredentials(), nil
	}
	pem, err := os.ReadFile(o.CA)
	if err != nil {
		return nil, fmt.Errorf("dial-out CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("dial-out CA %s: no PEM certificates", o.CA)
	}
	tc := &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	if o.Cert != "" || o.Key != "" {
		kp, err := tls.LoadX509KeyPair(o.Cert, o.Key)
		if err != nil {
			return nil, fmt.Errorf("dial-out client key pair: %w", err)
		}
		tc.Certificates = []tls.Certificate{kp}
	}
	return credentials.NewTLS(tc), nil
}

// Listener is a net.Listener whose connections are tunnel sessions. Serve a
// grpc.Server on it beside the TCP listener.
//
// Close (which grpc.Server.GracefulStop calls) only stops accepting: sessions
// already handed to the gRPC server ride on the tunnel, and cancelling it would
// cut their in-flight calls. Shutdown, after the gRPC server has stopped,
// closes the tunnels.
type Listener struct {
	opts Options
	log  *slog.Logger

	conns     chan net.Conn
	closed    chan struct{}
	closeOnce sync.Once

	ctx    context.Context // cancelled by Shutdown; every tunnel runs on it
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// Start loads the credentials (so bad files fail at startup) and starts one
// tunnel client per server, each reconnecting until Shutdown.
func Start(o Options, log *slog.Logger) (*Listener, error) {
	if len(o.Servers) == 0 {
		return nil, errors.New("dial-out: no tunnel servers")
	}
	if o.TargetID == "" {
		return nil, errors.New("dial-out: no target ID")
	}
	creds, err := transportCredentials(o)
	if err != nil {
		return nil, err
	}
	dialOpts := []grpc.DialOption{
		grpc.WithTransportCredentials(creds),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: o.Keepalive, Timeout: keepaliveTimeout}),
	}
	ctx, cancel := context.WithCancel(context.Background())
	l := &Listener{
		opts:   o,
		log:    log.With("component", "dialout"),
		conns:  make(chan net.Conn),
		closed: make(chan struct{}),
		ctx:    ctx,
		cancel: cancel,
	}
	for _, s := range o.Servers {
		l.wg.Add(1)
		go l.run(s, dialOpts)
	}
	return l, nil
}

// Accept returns the next tunnel session, or net.ErrClosed after Close.
func (l *Listener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

// Close stops handing out sessions; a session that arrives later is closed at
// once. The tunnels stay up until Shutdown.
func (l *Listener) Close() error {
	l.closeOnce.Do(func() { close(l.closed) })
	return nil
}

// Addr names the listener for logs: the target ID it registers.
func (l *Listener) Addr() net.Addr { return addr("tunnel:" + l.opts.TargetID) }

// Shutdown closes the listener and every tunnel, and waits for the tunnel
// clients to end. Call it after the gRPC server has stopped serving, so drained
// calls are not cut.
func (l *Listener) Shutdown() {
	l.Close()
	l.cancel()
	l.wg.Wait()
}

// run keeps one tunnel server's client connected until Shutdown.
func (l *Listener) run(server string, dialOpts []grpc.DialOption) {
	defer l.wg.Done()
	delay := retryMin
	for {
		began := time.Now()
		err := l.tunnel(server, dialOpts)
		if l.ctx.Err() != nil {
			return
		}
		if time.Since(began) >= stableAfter {
			delay = retryMin
		}
		wait := jitter(delay)
		l.log.Warn("dial-out tunnel down; retrying", "server", server, "target", l.opts.TargetID, "err", err, "retry", wait.Round(time.Millisecond))
		select {
		case <-l.ctx.Done():
			return
		case <-time.After(wait):
		}
		delay = min(delay*2, retryMax)
	}
}

func jitter(d time.Duration) time.Duration {
	return time.Duration(float64(d) * (0.5 + rand.Float64()))
}

// tunnel runs one connection to server: register, then serve session requests
// until the Register stream fails or Shutdown. It returns why it ended.
func (l *Listener) tunnel(server string, dialOpts []grpc.DialOption) error {
	conn, err := grpc.NewClient(server, dialOpts...)
	if err != nil {
		return err
	}
	defer conn.Close()

	self := tunnel.Target{ID: l.opts.TargetID, Type: TargetType}
	c, err := tunnel.NewClient(tpb.NewTunnelClient(conn), tunnel.ClientConfig{
		// The server routes only registered targets to a client. An error from
		// either handler ends the whole tunnel (and so the retry loop
		// reconnects), so neither returns one for this target.
		RegisterHandler: func(t tunnel.Target) error {
			if t != self {
				return fmt.Errorf("session for unknown target %s (%s)", t.ID, t.Type)
			}
			return nil
		},
		Handler: func(_ tunnel.Target, rwc io.ReadWriteCloser) error {
			l.deliver(server, rwc)
			return nil
		},
	}, map[tunnel.Target]struct{}{self: {}})
	if err != nil {
		return err
	}
	if err := c.Register(l.ctx); err != nil {
		return err
	}
	// The server accepts or refuses the target only after this, on the
	// Register stream; a refusal comes back from Start as the error.
	l.log.Info("dial-out tunnel opened; registering", "server", server, "target", self.ID, "type", self.Type)
	c.Start(l.ctx) // returns when the Register stream fails
	return c.Error()
}

// deliver hands a session to Accept, or closes it when the listener is closed.
func (l *Listener) deliver(server string, rwc io.ReadWriteCloser) {
	c := &conn{Conn: tunnel.Conn{ReadWriteCloser: rwc}, local: l.Addr(), remote: addr(server)}
	select {
	case l.conns <- c:
	case <-l.closed:
		rwc.Close()
	case <-l.ctx.Done():
		rwc.Close()
	}
}

// conn is a tunnel session with addresses for gRPC's peer info and logs: the
// tunnel's own Conn returns nil ones. Deadlines are not supported (the tunnel's
// are no-ops); keepalives and the gRPC server's own timeouts cover a stalled
// session.
type conn struct {
	tunnel.Conn
	local, remote net.Addr
}

func (c *conn) LocalAddr() net.Addr  { return c.local }
func (c *conn) RemoteAddr() net.Addr { return c.remote }

// addr is a net.Addr for a tunnel endpoint.
type addr string

func (a addr) Network() string { return "tunnel" }
func (a addr) String() string  { return string(a) }
