package collector

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeRedis serves just enough RESP2 for sonicPortNames: SELECT, KEYS PORT|*
// and HGET <key> index, from a fixed PORT table.
func fakeRedis(t *testing.T, ports map[string]string) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "redis.sock")
	fakeRedisAt(t, sock, ports)
	return sock
}

// fakeRedisAt is fakeRedis listening on a given socket path.
func fakeRedisAt(t *testing.T, sock string, ports map[string]string) {
	t.Helper()
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					args, err := readCommand(r)
					if err != nil {
						return
					}
					switch strings.ToUpper(args[0]) {
					case "SELECT":
						fmt.Fprint(c, "+OK\r\n")
					case "KEYS":
						fmt.Fprintf(c, "*%d\r\n", len(ports))
						for k := range ports {
							fmt.Fprintf(c, "$%d\r\n%s\r\n", len("PORT|"+k), "PORT|"+k)
						}
					case "HGET":
						idx, ok := ports[strings.TrimPrefix(args[1], "PORT|")]
						if !ok || args[2] != "index" {
							fmt.Fprint(c, "$-1\r\n")
						} else {
							fmt.Fprintf(c, "$%d\r\n%s\r\n", len(idx), idx)
						}
					default:
						fmt.Fprint(c, "-ERR unknown\r\n")
					}
				}
			}()
		}
	}()
}

func readCommand(r *bufio.Reader) ([]string, error) {
	var n int
	if _, err := fmt.Fscanf(r, "*%d\r\n", &n); err != nil {
		return nil, err
	}
	args := make([]string, n)
	for i := range args {
		var l int
		if _, err := fmt.Fscanf(r, "$%d\r\n", &l); err != nil {
			return nil, err
		}
		buf := make([]byte, l+2)
		if _, err := readFull(r, buf); err != nil {
			return nil, err
		}
		args[i] = string(buf[:l])
	}
	return args, nil
}

// TestSonicPortNames maps physical index -> first logical port, naming a 2x
// breakout by its lower Ethernet number regardless of KEYS order.
func TestSonicPortNames(t *testing.T) {
	sock := fakeRedis(t, map[string]string{
		"Ethernet4": "1", "Ethernet0": "1", // breakout, deliberately out of order
		"Ethernet8": "2", "Ethernet12": "2",
		"Ethernet512":  "65",
		"PortChannel1": "", // no index: ignored
	})
	got, err := sonicPortNames(context.Background(), sock, 4)
	if err != nil {
		t.Fatal(err)
	}
	want := map[int]string{1: "Ethernet0", 2: "Ethernet8", 65: "Ethernet512"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("index %d = %q, want %q", k, got[k], v)
		}
	}
}

// TestSonicPortNamesZeroBased keeps index 0 for a platform whose PORT table
// counts from 0, and sonicIndexBase reports the base.
func TestSonicPortNamesZeroBased(t *testing.T) {
	sock := fakeRedis(t, map[string]string{"Ethernet0": "0", "Ethernet8": "1"})
	got, err := sonicPortNames(context.Background(), sock, 4)
	if err != nil {
		t.Fatal(err)
	}
	if got[0] != "Ethernet0" || got[1] != "Ethernet8" || len(got) != 2 {
		t.Fatalf("got %v, want index 0 and 1 kept", got)
	}
	if b := sonicIndexBase(got); b != 0 {
		t.Errorf("base = %d, want 0", b)
	}
	if b := sonicIndexBase(map[int]string{1: "Ethernet0", 2: "Ethernet8"}); b != 1 {
		t.Errorf("base = %d, want 1", b)
	}
}

func TestSonicPortNamesNoServer(t *testing.T) {
	if _, err := sonicPortNames(context.Background(), filepath.Join(t.TempDir(), "none.sock"), 4); err == nil {
		t.Fatal("want dial error")
	}
}

// TestSonicDBConfig reads socket and db id from database_config.json and
// falls back to defaults when it is absent or malformed.
func TestSonicDBConfig(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "database_config.json")
	os.WriteFile(p, []byte(`{"INSTANCES":{"redis":{"unix_socket_path":"/run/x/redis.sock"}},"DATABASES":{"CONFIG_DB":{"id":7,"instance":"redis"}}}`), 0o644)
	if sock, db := sonicDBConfig(p, "CONFIG_DB"); sock != "/run/x/redis.sock" || db != 7 {
		t.Errorf("got %s/%d", sock, db)
	}
	// A database the file does not list keeps its defaults.
	if sock, db := sonicDBConfig(p, "STATE_DB"); sock != sonicRedisSocket || db != sonicStateDBID {
		t.Errorf("unlisted STATE_DB: got %s/%d", sock, db)
	}
	if sock, db := sonicDBConfig(filepath.Join(dir, "missing.json"), "CONFIG_DB"); sock != sonicRedisSocket || db != sonicConfigDBID {
		t.Errorf("defaults: got %s/%d", sock, db)
	}
	if _, db := sonicDBConfig(filepath.Join(dir, "missing.json"), "STATE_DB"); db != sonicStateDBID {
		t.Errorf("STATE_DB default: got %d", db)
	}
}

// TestWaitSonicPortNames: at boot redis (or CONFIG_DB) can come up after
// zf-gnmi, so a failed read is retried until the PORT table appears.
func TestWaitSonicPortNames(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "redis.sock")
	type result struct {
		names map[int]string
		err   error
	}
	done := make(chan result, 1)
	go func() {
		names, err := waitSonicPortNames(context.Background(), sock, 4, 5*time.Second, 20*time.Millisecond, slog.New(slog.DiscardHandler))
		done <- result{names, err}
	}()
	time.Sleep(150 * time.Millisecond) // a few failed attempts first
	fakeRedisAt(t, sock, map[string]string{"Ethernet0": "1"})
	r := <-done
	if r.err != nil || r.names[1] != "Ethernet0" {
		t.Fatalf("got %v err %v, want index 1 = Ethernet0 once redis is up", r.names, r.err)
	}
}

// TestWaitSonicPortNamesGivesUp: an empty PORT table counts as a failure, and
// the wait ends with an error once its time is up.
func TestWaitSonicPortNamesGivesUp(t *testing.T) {
	sock := fakeRedis(t, map[string]string{})
	start := time.Now()
	_, err := waitSonicPortNames(context.Background(), sock, 4, 200*time.Millisecond, 20*time.Millisecond, slog.New(slog.DiscardHandler))
	if err == nil {
		t.Fatal("want an error for an empty PORT table")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("gave up after %v, want about 200ms", d)
	}
}

func TestIfaceLess(t *testing.T) {
	if !ifaceLess("Ethernet8", "Ethernet12") || ifaceLess("Ethernet12", "Ethernet8") || !ifaceLess("a", "b") {
		t.Error("ifaceLess ordering wrong")
	}
}
