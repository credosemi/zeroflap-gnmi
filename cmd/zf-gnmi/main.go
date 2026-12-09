// Command zf-gnmi collects ZeroFlap module telemetry on a switch (Cumulus, SONiC
// or Arista EOS) and serves it over gNMI, e.g. to Telegraf / Prometheus.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/openconfig/gnoi/file"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/credosemi/zf-gnmi/internal/collector"
	"github.com/credosemi/zf-gnmi/internal/config"
	"github.com/credosemi/zf-gnmi/internal/dialout"
	"github.com/credosemi/zf-gnmi/internal/fwcache"
	"github.com/credosemi/zf-gnmi/internal/gnmiserver"
	"github.com/credosemi/zf-gnmi/internal/gnoiserver"
	"github.com/credosemi/zf-gnmi/internal/lockfile"
	"github.com/credosemi/zf-gnmi/internal/logging"
	"github.com/credosemi/zf-gnmi/internal/persist"
	"github.com/credosemi/zf-gnmi/internal/runtimecfg"
	"github.com/credosemi/zf-gnmi/internal/store"
)

// version is zf-gnmi's release version, set at build time from the VERSION
// file (make build: -ldflags "-X main.version=..."). It is independent of git
// tags. A plain `go build` reports "dev".
var version = "dev"

func main() {
	// -version is handled before config.Load so it reads no zf-gnmi-data/
	// folder and takes no lock: an installer runs it on a staged binary while
	// another zf-gnmi may be running.
	if len(os.Args) == 2 && (os.Args[1] == "-version" || os.Args[1] == "--version") {
		fmt.Println(version)
		return
	}
	// -check-config loads and validates zf-gnmi-data/config.yaml from the
	// working directory (and the TLS and dial-out files it names) the way a start would,
	// then exits: 0 if a start would accept it, 2 with the reason if not. It
	// takes no lock and touches no hardware, so an installer can run a staged
	// binary against the live config before stopping the running daemon.
	if len(os.Args) == 2 && (os.Args[1] == "-check-config" || os.Args[1] == "--check-config") {
		os.Exit(checkConfig())
	}
	cfg, err := config.Load()
	if errors.Is(err, flag.ErrHelp) {
		os.Exit(0) // -h: the usage text has been printed
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		os.Exit(2)
	}
	logger := logging.Setup(logging.Options{Level: cfg.LogLevel, Format: cfg.LogFormat})
	if cfg.PlatformSource == "default" {
		logger.Warn("no platform marker found; defaulting (set platform in zf-gnmi-data/config.yaml to choose explicitly)", "platform", cfg.Platform, "source", cfg.PlatformSource)
	} else {
		logger.Info("platform", "platform", cfg.Platform, "source", cfg.PlatformSource)
	}
	// The data folder comes from the working directory, so a start from the
	// wrong place silently runs on defaults: always say which folder was used.
	if cfg.ConfigFile != "" {
		logger.Info("config file loaded", "path", cfg.ConfigFile)
	} else {
		logger.Info("no config file; using defaults", "expected", filepath.Join(cfg.DataDir, config.ConfigFileName))
	}
	// One zf-gnmi per switch: two collectors would interleave their CDB
	// conversations on the same modules and corrupt each other's replies. Take
	// the lock before anything touches the register bus; exit if another
	// instance holds it.
	if lock := acquireInstanceLock(logger, cfg.LockFile); lock != nil {
		defer lock.Release()
	}
	// Event-log cursors and interface modes survive restarts through the state
	// store; it is opened under the lock and closed before the lock is released.
	ps := openStateStore(logger, cfg.StateFile)
	defer ps.Close()
	// Bound our Go-runtime footprint before any work starts (the switch's CPU and
	// RAM belong to the platform agents that keep its ports up), and
	// clear inherited GO* vars so they reach neither us nor our subprocesses.
	runtimecfg.Apply(logger, cfg.Threads, cfg.MemLimit)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	st := store.New()
	st.SetEventCap(cfg.EventLogBuffer)
	col := collector.New(cfg, st)
	col.SetPersist(ps)
	// Uploaded firmware images (gNOI File.Put) live in the data folder. A cache
	// that cannot be opened disables firmware update only.
	fwCache, err := fwcache.Open(cfg.FirmwareDir, cfg.FirmwareCacheSize, logger)
	if err != nil {
		logger.Warn("firmware update unavailable: image cache", "dir", cfg.FirmwareDir, "err", err)
		fwCache = nil
	} else {
		col.SetFirmwareCache(fwCache)
	}
	collectorDone := make(chan struct{})
	go func() {
		col.Run(ctx)
		close(collectorDone)
	}()

	var opts []grpc.ServerOption
	if cfg.TLSEnabled() {
		creds, err := credentials.NewServerTLSFromFile(cfg.CertFile, cfg.KeyFile)
		if err != nil {
			logger.Error("load TLS keypair", "cert", cfg.CertFile, "key", cfg.KeyFile, "err", err)
			os.Exit(1)
		}
		opts = append(opts, grpc.Creds(creds))
		logger.Info("TLS enabled", "cert", cfg.CertFile)
	} else {
		logger.Warn("serving gNMI without TLS", "listen", cfg.ListenAddr)
	}

	grpcServer := grpc.NewServer(opts...)
	gnmiSrv := gnmiserver.New(st, col)
	gnmiSrv.SetVersion(version)
	gpb.RegisterGNMIServer(grpcServer, gnmiSrv)
	shutdowns := []func(){gnmiSrv.Shutdown}
	if fwCache != nil {
		gnmiSrv.SetFirmwareImages(fwCache)
		fileSrv := gnoiserver.New(fwCache)
		file.RegisterFileServer(grpcServer, fileSrv)
		shutdowns = append(shutdowns, fileSrv.Shutdown)
	}

	// Dial-in on listen, dial-out through the tunnel servers, or both: the same
	// gRPC server (and its TLS) serves every connection.
	var listeners []net.Listener
	if cfg.ListenAddr != "" {
		lis, err := net.Listen("tcp", cfg.ListenAddr)
		if err != nil {
			logger.Error("listen failed", "listen", cfg.ListenAddr, "err", err)
			os.Exit(1)
		}
		listeners = append(listeners, lis)
	}
	var tunnels *dialout.Listener
	if cfg.DialOutEnabled() {
		tunnels, err = dialout.Start(dialOutOptions(cfg), logger)
		if err != nil {
			logger.Error("dial-out failed", "err", err)
			os.Exit(1)
		}
		listeners = append(listeners, tunnels)
	}

	go func() {
		<-ctx.Done()
		logger.Info("shutting down")
		stopServing(logger, grpcServer, shutdowns, cfg.StopTimeout)
	}()

	attrs := []any{
		"version", version,
		"listen", cfg.ListenAddr,
		"sides", cfg.Sides,
		"dports", cfg.Dports,
		"targets", cfg.Targets,
		"poll", cfg.PollInterval,
		"logLevel", cfg.LogLevel,
	}
	if cfg.DialOutEnabled() {
		attrs = append(attrs, "dialOut", cfg.DialOut, "dialOutTarget", cfg.DialOutTargetID)
	}
	logger.Info("zf-gnmi serving", attrs...)
	err = serveAll(grpcServer, listeners)
	// Serve returns once a graceful stop has drained the calls, so the tunnels
	// those calls rode on can close now.
	if tunnels != nil {
		tunnels.Shutdown()
	}
	if err != nil {
		logger.Error("serve failed", "err", err)
		stop()
		waitCollector(logger, collectorDone)
		os.Exit(1)
	}
	// On graceful stop, wait for the collector to exit so its diagnostic-mode
	// cleanup (EOS) completes before the process terminates.
	waitCollector(logger, collectorDone)
}

// serveAll serves grpcServer on every listener and returns when all have
// stopped (nil after a graceful stop) or at the first that fails.
func serveAll(grpcServer *grpc.Server, listeners []net.Listener) error {
	errc := make(chan error, len(listeners))
	for _, l := range listeners {
		go func() { errc <- grpcServer.Serve(l) }()
	}
	for range listeners {
		if err := <-errc; err != nil {
			return err
		}
	}
	return nil
}

// dialOutOptions are the tunnel client settings from the config.
func dialOutOptions(cfg *config.Config) dialout.Options {
	return dialout.Options{
		Servers:   cfg.DialOut,
		TargetID:  cfg.DialOutTargetID,
		CA:        cfg.DialOutCA,
		Cert:      cfg.DialOutCert,
		Key:       cfg.DialOutKey,
		Insecure:  cfg.DialOutInsecure,
		Keepalive: cfg.DialOutKeepalive,
	}
}

// checkConfig is -check-config: load the configuration as a start would and
// report whether it is usable. Returns the exit code.
func checkConfig() int {
	os.Args = os.Args[:1] // the flag itself is not a setting
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		return 2
	}
	if cfg.TLSEnabled() {
		if _, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile); err != nil {
			fmt.Fprintln(os.Stderr, "config: TLS key pair:", err)
			return 2
		}
	}
	if cfg.DialOutEnabled() {
		if err := dialout.CheckFiles(dialOutOptions(cfg)); err != nil {
			fmt.Fprintln(os.Stderr, "config:", err)
			return 2
		}
	}
	if cfg.ConfigFile != "" {
		fmt.Println("config ok:", cfg.ConfigFile)
	} else {
		fmt.Println("config ok: no config file, defaults", filepath.Join(cfg.DataDir, config.ConfigFileName))
	}
	return 0
}

// stopServing stops the gRPC server without waiting on clients. Subscribe
// streams only end when their client cancels, so a plain GracefulStop would
// wait as long as any subscriber (e.g. Telegraf) stays connected. Instead:
// end every stream (clients see Unavailable and reconnect; an upload in
// progress fails the same way), let in-flight Gets and Sets finish, and stop
// hard if they take longer than timeout.
func stopServing(logger *slog.Logger, grpcServer *grpc.Server, shutdowns []func(), timeout time.Duration) {
	for _, f := range shutdowns {
		f()
	}
	done := make(chan struct{})
	go func() {
		grpcServer.GracefulStop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		logger.Warn("in-flight gNMI calls did not finish; stopping them", "timeout", timeout)
		grpcServer.Stop()
		<-done
	}
}

// waitCollector blocks until the collector goroutine returns (running its diag
// cleanup) or a short deadline elapses, so shutdown never hangs on a wedged
// device.
func waitCollector(logger *slog.Logger, done <-chan struct{}) {
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		logger.Warn("collector shutdown timed out; diagnostic-mode cleanup may be incomplete")
	}
}

// acquireInstanceLock takes the single-instance lock at path. If another
// zf-gnmi holds it, it logs the holder's PID and exits. If the lock cannot be
// set up at all, it warns and returns nil: the lock is a supervision aid, and a
// filesystem quirk must not stop telemetry.
func acquireInstanceLock(logger *slog.Logger, path string) *lockfile.Lock {
	lock, err := lockfile.Acquire(path)
	var held *lockfile.HeldError
	switch {
	case errors.As(err, &held):
		logger.Error("another zf-gnmi is already running; exiting", "pid", held.PID, "lock", held.Path)
		os.Exit(1)
	case err != nil:
		logger.Warn("single-instance lock disabled", "lock", path, "err", err)
		return nil
	}
	logger.Info("single-instance lock acquired", "lock", lock.Path())
	return lock
}

// openStateStore opens the configured state file. Like the lock, it is a
// supervision aid: if it cannot be opened the daemon warns and runs memory-only.
func openStateStore(logger *slog.Logger, path string) *persist.Store {
	ps, err := persist.OpenFile(path, logger)
	if err != nil {
		logger.Warn("state store disabled; modes and event-log positions will not survive a restart", "path", path, "err", err)
		return nil
	}
	logger.Info("state store opened", "path", ps.Path())
	return ps
}
