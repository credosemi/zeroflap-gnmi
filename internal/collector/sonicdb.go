// SONiC redis access. SONiC's public data model lives in redis: CONFIG_DB's
// PORT table maps every logical interface (Ethernet0, Ethernet4, ...) to its
// physical port via the "index" field, and STATE_DB holds what xcvrd has read
// from each module (identity, presence). We need only a few hash reads, so a
// minimal RESP2 client over the local unix socket is used rather than a redis
// library: a few dozen lines of our own beat a new dependency for so narrow a
// use.
package collector

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// SONiC redis defaults; database_config.json overrides them when present.
const (
	sonicDBConfigPath = "/var/run/redis/sonic-db/database_config.json"
	sonicRedisSocket  = "/var/run/redis/redis.sock"
	sonicConfigDBID   = 4
	sonicStateDBID    = 6
)

// sonicDBDefaults are the database ids SONiC ships with, used when
// database_config.json is missing or does not list the database.
var sonicDBDefaults = map[string]int{"CONFIG_DB": sonicConfigDBID, "STATE_DB": sonicStateDBID}

// sonicDBConfig reads the socket path and database id of the named database
// ("CONFIG_DB", "STATE_DB") from database_config.json, falling back to the
// defaults.
func sonicDBConfig(path, name string) (sock string, db int) {
	sock, db = sonicRedisSocket, sonicDBDefaults[name]
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var cfg struct {
		Instances map[string]struct {
			Socket string `json:"unix_socket_path"`
		} `json:"INSTANCES"`
		Databases map[string]struct {
			ID       int    `json:"id"`
			Instance string `json:"instance"`
		} `json:"DATABASES"`
	}
	if json.Unmarshal(b, &cfg) != nil {
		return
	}
	c, ok := cfg.Databases[name]
	if !ok {
		return
	}
	db = c.ID
	if inst, ok := cfg.Instances[c.Instance]; ok && inst.Socket != "" {
		sock = inst.Socket
	}
	return
}

// respClient is the smallest RESP2 client that can SELECT, KEYS and HGET.
type respClient struct {
	conn net.Conn
	r    *bufio.Reader
}

func dialRESP(ctx context.Context, sock string) (*respClient, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", sock)
	if err != nil {
		return nil, err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	return &respClient{conn: conn, r: bufio.NewReader(conn)}, nil
}

func (c *respClient) Close() error { return c.conn.Close() }

// sonicDBCallTimeout bounds one call on a held connection when the caller's
// context has no earlier deadline. A local redis answers in well under 1 ms.
const sonicDBCallTimeout = 2 * time.Second

// sonicDB is a long-lived client for one SONiC redis database, shared by every
// module worker. It dials on first use and keeps one connection, used by one
// call at a time (each call is one round trip of well under 1 ms, so 64
// workers serialise on it cheaply). The connection is guarded by a one-slot
// channel rather than a mutex so a caller waiting its turn behind a stuck
// redis still returns when its own context ends. Any error drops the
// connection, so the next call redials: a restarted redis or a half-read reply
// never poisons later calls.
type sonicDB struct {
	sock string
	db   int

	slot chan struct{} // holds one token while a call uses c
	c    *respClient   // nil = not connected; guarded by slot
}

func newSonicDB(sock string, db int) *sonicDB {
	return &sonicDB{sock: sock, db: db, slot: make(chan struct{}, 1)}
}

// call sends one command on the held connection, dialing (and SELECTing the
// database) first when there is none.
func (s *sonicDB) call(ctx context.Context, args ...string) (any, error) {
	select {
	case s.slot <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-s.slot }()
	dl := time.Now().Add(sonicDBCallTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(dl) {
		dl = d
	}
	if s.c == nil {
		dctx, cancel := context.WithDeadline(ctx, dl)
		c, err := dialRESP(dctx, s.sock)
		cancel()
		if err != nil {
			return nil, err
		}
		_ = c.conn.SetDeadline(dl)
		if _, err := c.do("SELECT", strconv.Itoa(s.db)); err != nil {
			c.Close()
			return nil, err
		}
		s.c = c
	}
	_ = s.c.conn.SetDeadline(dl)
	v, err := s.c.do(args...)
	if err != nil {
		s.c.Close()
		s.c = nil
		return nil, err
	}
	return v, nil
}

// hget returns a hash field, with ok false when the key or field is missing.
func (s *sonicDB) hget(ctx context.Context, key, field string) (val string, ok bool, err error) {
	v, err := s.call(ctx, "HGET", key, field)
	if err != nil || v == nil {
		return "", false, err
	}
	str, isStr := v.(string)
	if !isStr {
		return "", false, fmt.Errorf("redis: HGET %s %s: unexpected reply %T", key, field, v)
	}
	return str, true, nil
}

// hmget returns the named hash fields in order; a missing field is "" with
// found[i] false (a missing key reports every field missing).
func (s *sonicDB) hmget(ctx context.Context, key string, fields ...string) (vals []string, found []bool, err error) {
	v, err := s.call(ctx, append([]string{"HMGET", key}, fields...)...)
	if err != nil {
		return nil, nil, err
	}
	list, isList := v.([]any)
	if !isList || len(list) != len(fields) {
		return nil, nil, fmt.Errorf("redis: HMGET %s: unexpected reply %v", key, v)
	}
	vals, found = make([]string, len(fields)), make([]bool, len(fields))
	for i, e := range list {
		if str, isStr := e.(string); isStr {
			vals[i], found[i] = str, true
		}
	}
	return vals, found, nil
}

// Close drops the held connection, if any, once any call in progress ends.
func (s *sonicDB) Close() {
	s.slot <- struct{}{}
	defer func() { <-s.slot }()
	if s.c != nil {
		s.c.Close()
		s.c = nil
	}
}

// do sends one command and returns its reply: string for simple/bulk strings,
// nil for a null bulk, []any for arrays, int64 for integers.
func (c *respClient) do(args ...string) (any, error) {
	var sb strings.Builder
	fmt.Fprintf(&sb, "*%d\r\n", len(args))
	for _, a := range args {
		fmt.Fprintf(&sb, "$%d\r\n%s\r\n", len(a), a)
	}
	if _, err := c.conn.Write([]byte(sb.String())); err != nil {
		return nil, err
	}
	return c.readReply()
}

func (c *respClient) readReply() (any, error) {
	line, err := c.r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return nil, errors.New("resp: empty reply")
	}
	body := line[1:]
	switch line[0] {
	case '+':
		return body, nil
	case '-':
		return nil, errors.New("redis: " + body)
	case ':':
		return strconv.ParseInt(body, 10, 64)
	case '$':
		n, err := strconv.Atoi(body)
		if err != nil {
			return nil, err
		}
		if n < 0 {
			return nil, nil
		}
		buf := make([]byte, n+2)
		if _, err := readFull(c.r, buf); err != nil {
			return nil, err
		}
		return string(buf[:n]), nil
	case '*':
		n, err := strconv.Atoi(body)
		if err != nil {
			return nil, err
		}
		if n < 0 {
			return nil, nil
		}
		out := make([]any, 0, n)
		for i := 0; i < n; i++ {
			v, err := c.readReply()
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	}
	return nil, fmt.Errorf("resp: unexpected reply %q", line)
}

func readFull(r *bufio.Reader, buf []byte) (int, error) {
	n := 0
	for n < len(buf) {
		m, err := r.Read(buf[n:])
		n += m
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// sonicPortNames returns physical port index (the PORT "index" field, as the
// platform numbers it: from 0 or from 1, see sonicIndexBase) -> the first
// logical interface on that port (lowest Ethernet number), read from
// CONFIG_DB. A physical port with several logical ports (breakout) is named by
// its first, as sfputil does.
func sonicPortNames(ctx context.Context, sock string, db int) (map[int]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	c, err := dialRESP(ctx, sock)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	if _, err := c.do("SELECT", strconv.Itoa(db)); err != nil {
		return nil, err
	}
	keys, err := c.do("KEYS", "PORT|*")
	if err != nil {
		return nil, err
	}
	list, _ := keys.([]any)
	byIndex := map[int][]string{}
	for _, k := range list {
		key, _ := k.(string)
		name := strings.TrimPrefix(key, "PORT|")
		if name == key || name == "" {
			continue
		}
		v, err := c.do("HGET", key, "index")
		if err != nil {
			return nil, err
		}
		s, _ := v.(string)
		idx, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil || idx < 0 {
			continue
		}
		byIndex[idx] = append(byIndex[idx], name)
	}
	out := make(map[int]string, len(byIndex))
	for idx, names := range byIndex {
		sort.Slice(names, func(i, j int) bool { return ifaceLess(names[i], names[j]) })
		out[idx] = names[0]
	}
	return out, nil
}

// sonicPortsWait is how long startup keeps retrying the CONFIG_DB PORT table
// before falling back to portN names. CONFIG_DB is normally loaded within a
// minute of boot.
const sonicPortsWait = 2 * time.Minute

// waitSonicPortNames reads the PORT table (sonicPortNames), retrying a failed
// or empty read with backoff (from delay, doubling up to 10 s) until it
// succeeds or wait has passed. It returns the last error when it gives up.
func waitSonicPortNames(ctx context.Context, sock string, db int, wait, delay time.Duration, log *slog.Logger) (map[int]string, error) {
	deadline := time.Now().Add(wait)
	for {
		names, err := sonicPortNames(ctx, sock, db)
		if err == nil && len(names) == 0 {
			err = errors.New("PORT table is empty")
		}
		if err == nil {
			return names, nil
		}
		if time.Now().Add(delay).After(deadline) {
			return nil, err
		}
		log.Warn("sonic: CONFIG_DB PORT table not readable yet; retrying", "err", err, "retryIn", delay)
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		delay = min(delay*2, 10*time.Second)
	}
}

// sonicIndexBase is the PORT index of the first physical port: 0 when the table
// has an index 0, else 1. xcvrd passes the PORT index straight to
// sonic_platform's get_sfp, so this is also the platform's SFP numbering; the
// module index (port_id) is the PORT index minus it.
func sonicIndexBase(names map[int]string) int {
	if _, ok := names[0]; ok {
		return 0
	}
	return 1
}

// ifaceLess orders interface names by their trailing number (Ethernet8 before
// Ethernet12), falling back to string order.
func ifaceLess(a, b string) bool {
	na, oka := trailingInt(a)
	nb, okb := trailingInt(b)
	if oka && okb && na != nb {
		return na < nb
	}
	return a < b
}

func trailingInt(s string) (int, bool) {
	i := len(s)
	for i > 0 && s[i-1] >= '0' && s[i-1] <= '9' {
		i--
	}
	if i == len(s) {
		return 0, false
	}
	n, err := strconv.Atoi(s[i:])
	return n, err == nil
}
