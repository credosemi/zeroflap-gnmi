// Command zfctl is a small gNMI client for zf-gnmi. Read commands
// (telemetry, eventlogs, state, inventory, firmware, jobs) print a table by
// default or JSON with --json; mutating actions are explicit git-style
// subcommands such as "telemetry clear", "time sync", "state set-mode" and
// "jobs cancel", each taking the interface as a required positional argument
// ("all" = every one).
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/credosemi/zf-gnmi/internal/logging"
	"github.com/credosemi/zf-gnmi/internal/model"
)

func main() {
	if err := newRootCmd().Execute(); err != nil {
		fatalf("%v", err)
	}
}

// globalFlags and commonFlags hold the connection/output options shared by every
// command; they are bound to the root command's persistent flags.
type globalFlags struct {
	useTLS     bool
	skipVerify bool
	caFile     string // --tls-ca: PEM certificate(s) to trust in place of the system roots
	serverName string // --tls-server-name: name to verify the server certificate against
}

type commonFlags struct {
	addr     string
	asJSON   bool
	timeout  time.Duration
	logLevel string
	portIDs  string // --port-id: select interfaces by port_id instead of (or as well as) by name
}

var (
	globals globalFlags
	common  commonFlags
)

// newRootCmd builds the zfctl command tree: read commands print data, and
// mutating actions are explicit git-style subcommands (clear, set-mode,
// cancel). Connection flags (--tls, --addr, ...) are persistent across them all.
func newRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "zfctl <command>",
		Short: "gNMI client for zf-gnmi",
		Long: "zfctl — gNMI client for zf-gnmi\n\n" +
			"Read commands (telemetry, eventlogs, state, inventory, firmware, jobs) print a\n" +
			"table by default, or JSON with --json, and take an optional interface positional\n" +
			"(a name, a comma-separated list, or \"all\"/omitted for every interface):\n" +
			"  zfctl telemetry [interface|all]\n" +
			"  zfctl eventlogs [interface|all]\n" +
			"  zfctl state     [interface|all]\n" +
			"  zfctl inventory [interface|all]\n" +
			"  zfctl firmware  [interface|all]\n\n" +
			"Mutating actions are explicit subcommands that take the interface as a required\n" +
			"positional argument (use \"all\" for every interface):\n" +
			"  zfctl telemetry clear <interface|all>\n" +
			"  zfctl eventlogs clear <interface|all>\n" +
			"  zfctl time sync      <interface|all>\n" +
			"  zfctl state set-mode  <interface|all> <mode>\n" +
			"  zfctl jobs cancel     <id>\n\n" +
			"-p/--port-id selects interfaces by port_id (the 0-based interface index, the same on every\n" +
			"platform) in place of the interface argument, e.g. `zfctl telemetry -p 3` or\n" +
			"`zfctl telemetry clear -p 0-7`; given with a name, both must agree.\n\n" +
			"Schedules control the collector's periodic jobs at runtime:\n" +
			"  zfctl schedules                 (show every schedule)\n" +
			"  zfctl schedules enable  <name>\n" +
			"  zfctl schedules disable <name>\n" +
			"Operation modes: debug, provisioning, staging, production, down.",
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			logging.Setup(logging.Options{Level: common.logLevel})
			return checkPortIDUse(cmd)
		},
	}
	pf := root.PersistentFlags()
	pf.BoolVar(&globals.useTLS, "tls", false, "connect with TLS")
	pf.BoolVarP(&globals.skipVerify, "tls-skip-verify", "k", false, "skip TLS certificate verification (implies --tls)")
	pf.StringVar(&globals.caFile, "tls-ca", "", "PEM CA or self-signed server certificate to verify the server against (implies --tls)")
	pf.StringVar(&globals.serverName, "tls-server-name", "", "name to verify the server certificate against, when it differs from the --addr host (implies --tls)")
	// 127.0.0.1 (not "localhost") avoids gRPC DNS resolution, which stalls on
	// hosts where localhost is IPv6-only or DNS is behind a mgmt VRF.
	pf.StringVarP(&common.addr, "addr", "a", envOr("CREDO_ADDR", "127.0.0.1:9339"), "gNMI server address host:port ($CREDO_ADDR sets the default)")
	pf.BoolVarP(&common.asJSON, "json", "j", false, "output JSON instead of a table")
	pf.DurationVar(&common.timeout, "timeout", 10*time.Second, "per-request timeout")
	pf.StringVar(&common.logLevel, "log-level", envOr("CREDO_LOG_LEVEL", "warn"), "log verbosity: debug, info, warn, error")
	pf.StringVarP(&common.portIDs, "port-id", "p", "", "select interfaces by port_id (0-based interface index), e.g. 3, 0-7 or 0,4,8; "+
		"replaces the interface argument, or must name the same interfaces when both are given")
	root.AddCommand(newTelemetryCmd(), newEventlogsCmd(), newTimeCmd(), newStateCmd(), newInventoryCmd(), newFirmwareCmd(), newJobsCmd(), newSchedulesCmd(), newASDCmd(), newESDCmd())
	return root
}

// scopeIface maps a required positional interface argument to a filter scope,
// treating the literal "all" as every interface (an empty scope server-side)
// and expanding ranges (see expandIfaces) into the explicit comma-separated
// list the server and the client-side filters understand.
//
// With --port-id the port_ids are resolved to names through the server's
// link-state view; "all" then means no name constraint, and a named interface
// must match them (see matchPortIDs).
func scopeIface(arg string) (string, error) {
	names := ""
	if !strings.EqualFold(arg, "all") {
		var err error
		if names, err = expandIfaces(arg); err != nil {
			return "", err
		}
	}
	if common.portIDs == "" {
		return names, nil
	}
	ids, err := expandPortIDs(common.portIDs)
	if err != nil {
		return "", err
	}
	client, conn := dial()
	defer conn.Close()
	byID, err := portIDMap(client, common.timeout)
	if err != nil {
		return "", fmt.Errorf("resolve --port-id: %w", err)
	}
	return matchPortIDs(names, ids, byID)
}

// checkPortIDUse rejects --port-id on a command that does not select
// interfaces. The flag is persistent so it can come before the command
// (`zfctl -p 3 telemetry`), which also lets jobs, schedules and the like
// accept it; ignoring it there would print everything as if it had been
// scoped. A command selects interfaces exactly when its usage names an
// interface argument ([interface|all] or <interface|all>).
func checkPortIDUse(cmd *cobra.Command) error {
	if common.portIDs == "" || strings.Contains(cmd.Use, "interface") {
		return nil
	}
	return fmt.Errorf("--port-id is not used by %q: it selects interfaces, and this command takes none", cmd.CommandPath())
}

// ifaceArgs is cobra.ExactArgs(n) for a command whose first argument is the
// interface: with --port-id the interface may be left out (n-1 arguments).
func ifaceArgs(n int) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if common.portIDs != "" && len(args) == n-1 {
			return nil
		}
		return cobra.ExactArgs(n)(cmd, args)
	}
}

// splitIfaceArg separates a required interface argument from the rest of a
// command's n arguments, standing in "all" when --port-id let it be left out.
func splitIfaceArg(args []string, n int) (iface string, rest []string) {
	if len(args) < n {
		return "all", args
	}
	return args[0], args[1:]
}

// firstArg is splitIfaceArg for a command whose only argument is the interface.
func firstArg(args []string) string {
	iface, _ := splitIfaceArg(args, 1)
	return iface
}

// expandPortIDs parses --port-id: comma-separated port_ids and lo-hi ranges.
func expandPortIDs(arg string) ([]int, error) {
	var out []int
	seen := map[int]bool{}
	for _, item := range strings.Split(arg, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		lo, hi, isRange := strings.Cut(item, "-")
		if !isRange {
			hi = lo
		}
		l, lerr := strconv.Atoi(strings.TrimSpace(lo))
		h, herr := strconv.Atoi(strings.TrimSpace(hi))
		if lerr != nil || herr != nil || l < 0 || h < l {
			return nil, fmt.Errorf("invalid --port-id %q (want numbers or ranges, e.g. 3, 0-7, 0,4,8)", item)
		}
		if h-l+1 > maxIfaceRange {
			return nil, fmt.Errorf("--port-id range %q: more than %d ports", item, maxIfaceRange)
		}
		for n := l; n <= h; n++ {
			if !seen[n] {
				seen[n] = true
				out = append(out, n)
			}
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("--port-id names no ports")
	}
	return out, nil
}

// portIDMap reads port_id -> interface name from the server's link-state view.
func portIDMap(client gpb.GNMIClient, timeout time.Duration) (map[int]string, error) {
	states, err := getLinkStates(client, timeout, filter{})
	if err != nil {
		return nil, err
	}
	byID := map[int]string{}
	for _, s := range states {
		if s.PortID != nil {
			byID[*s.PortID] = s.Interface
		}
	}
	if len(states) > 0 && len(byID) == 0 {
		return nil, fmt.Errorf("the server does not report port_id (an older zf-gnmi?)")
	}
	return byID, nil
}

// matchPortIDs resolves port_ids to interface names. When names (the expanded
// interface argument) is also given, both must select the same interfaces;
// otherwise the error spells out the current mapping, the same rule the server
// applies to a path carrying both keys.
func matchPortIDs(names string, ids []int, byID map[int]string) (string, error) {
	resolved := make([]string, 0, len(ids))
	for _, id := range ids {
		name, ok := byID[id]
		if !ok {
			return "", fmt.Errorf("no interface has port_id %d", id)
		}
		resolved = append(resolved, name)
	}
	if names == "" {
		return strings.Join(resolved, ","), nil
	}
	idOf := map[string]int{}
	for id, name := range byID {
		idOf[name] = id
	}
	given := strings.Split(names, ",")
	var diffs []string
	for _, n := range given {
		if slices.Contains(resolved, n) {
			continue
		}
		if id, ok := idOf[n]; ok {
			diffs = append(diffs, fmt.Sprintf("%s is port_id %d", n, id))
		} else {
			diffs = append(diffs, fmt.Sprintf("%s has no port_id", n))
		}
	}
	for i, n := range resolved {
		if !slices.Contains(given, n) {
			diffs = append(diffs, fmt.Sprintf("port_id %d is %s", ids[i], n))
		}
	}
	if len(diffs) > 0 {
		return "", fmt.Errorf("interface and --port-id disagree: %s", strings.Join(diffs, "; "))
	}
	return names, nil
}

// ifaceArg maps an optional positional interface argument to a filter scope:
// absent or "all" means every interface, a name, list or range narrows.
func ifaceArg(args []string) (string, error) {
	if len(args) == 0 {
		return scopeIface("all")
	}
	return scopeIface(args[0])
}

// maxIfaceRange bounds how many names one range may expand to, so a typo like
// swp1-100000 fails instead of building a huge request.
const maxIfaceRange = 4096

// expandIfaces expands the interface shorthand an operator may type into an
// explicit comma-separated list, preserving order and dropping duplicates:
//
//	swp1,swp2        explicit list (unchanged)
//	swp1-9           swp1 … swp9
//	swp1-swp9        the same; both ends must share the prefix
//	swp1-9,12        a bare number or range borrows the previous item's prefix
//	swp1-9,swp12     mixed
//
// A name's prefix is everything before its trailing digits (swp, Ethernet,
// Ethernet5/), so Ethernet5/1-4 is Ethernet5/1 … Ethernet5/4. Names without a
// trailing number pass through as they are.
func expandIfaces(arg string) (string, error) {
	var (
		out    []string
		seen   = map[string]bool{}
		prefix string // of the previous item, for bare numbers
	)
	add := func(name string) {
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	for _, item := range strings.Split(arg, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		lo, hi, ok := strings.Cut(item, "-")
		if !ok {
			p, n, numbered := splitIfaceName(item)
			if !numbered {
				add(item)
				continue
			}
			if p == "" {
				if prefix == "" {
					return "", fmt.Errorf("interface %q: a bare number needs a named interface before it (e.g. swp1-9,%s)", item, item)
				}
				p = prefix
			}
			prefix = p
			add(p + strconv.Itoa(n))
			continue
		}
		lp, ln, lok := splitIfaceName(lo)
		hp, hn, hok := splitIfaceName(hi)
		if !lok || !hok {
			return "", fmt.Errorf("interface range %q: both ends must end in a number", item)
		}
		if lp == "" {
			if prefix == "" {
				return "", fmt.Errorf("interface range %q: a bare range needs a named interface before it (e.g. swp1-9,%s)", item, item)
			}
			lp = prefix
		}
		if hp != "" && hp != lp {
			return "", fmt.Errorf("interface range %q: ends differ (%s vs %s)", item, lp, hp)
		}
		if hn < ln {
			return "", fmt.Errorf("interface range %q: end is before start", item)
		}
		if hn-ln+1 > maxIfaceRange {
			return "", fmt.Errorf("interface range %q: more than %d interfaces", item, maxIfaceRange)
		}
		prefix = lp
		for n := ln; n <= hn; n++ {
			add(lp + strconv.Itoa(n))
		}
	}
	return strings.Join(out, ","), nil
}

// splitIfaceName splits a name into the prefix before its trailing digits and
// the number they form. numbered is false when the name has no trailing digits.
func splitIfaceName(name string) (prefix string, n int, numbered bool) {
	i := len(name)
	for i > 0 && name[i-1] >= '0' && name[i-1] <= '9' {
		i--
	}
	if i == len(name) {
		return name, 0, false
	}
	n, err := strconv.Atoi(name[i:])
	if err != nil {
		return name, 0, false
	}
	return name[:i], n, true
}

// moduleFlag is the -m/--module selection: the module at the chosen target end
// of the cable (0 for local; 0..remotes-1 for remote). Event logs and firmware
// are per module and select with it instead of --dport.
type moduleFlag struct{ n int }

func (m *moduleFlag) bind(f *pflag.FlagSet, what string) {
	f.IntVarP(&m.n, "module", "m", -1, what+": module at the target end, 0 for local, 0..N-1 for a breakout's far ends (-1 = all)")
}

// ptr is the selection as a filter value: nil for all.
func (m moduleFlag) ptr() *int {
	if m.n < 0 {
		return nil
	}
	n := m.n
	return &n
}

// linkScope is the --target / --side selection shared by every command that
// narrows to a subset of a link's ends, with boolean shorthands: --local and
// --remote stand for --target, --host and --media for --side. resolve turns
// whichever were given into the two lower-case values, rejecting conflicts.
type linkScope struct {
	target, side               string
	local, remote, host, media bool
}

// bindTarget adds --target with its --local/--remote shorthands. what is the
// usage prefix ("filter" or "scope").
func (s *linkScope) bindTarget(f *pflag.FlagSet, what string) {
	f.StringVarP(&s.target, "target", "t", "", what+": target local|remote (empty = all)")
	f.BoolVar(&s.local, "local", false, "shorthand for --target local")
	f.BoolVar(&s.remote, "remote", false, "shorthand for --target remote")
}

// bindSide adds --side with its --host/--media shorthands.
func (s *linkScope) bindSide(f *pflag.FlagSet, what string) {
	f.StringVarP(&s.side, "side", "s", "", what+": side host|media (empty = all)")
	f.BoolVar(&s.host, "host", false, "shorthand for --side host")
	f.BoolVar(&s.media, "media", false, "shorthand for --side media")
}

// resolve returns the selected target and side ("" = all), or an error when
// the flags disagree or name an unknown value.
func (s *linkScope) resolve() (target, side string, err error) {
	target, err = pickScope("target", s.target, map[string]bool{"local": s.local, "remote": s.remote})
	if err != nil {
		return "", "", err
	}
	side, err = pickScope("side", s.side, map[string]bool{"host": s.host, "media": s.media})
	if err != nil {
		return "", "", err
	}
	return target, side, nil
}

// pickScope merges an explicit --<name> value with its boolean shorthands,
// where shorthands maps each valid value to whether its flag was set.
func pickScope(name, explicit string, shorthands map[string]bool) (string, error) {
	chosen := strings.ToLower(explicit)
	if chosen != "" {
		if _, ok := shorthands[chosen]; !ok {
			return "", fmt.Errorf("invalid --%s %q (valid: %s)", name, explicit, strings.Join(sortedKeys(shorthands), ", "))
		}
	}
	for _, v := range sortedKeys(shorthands) {
		if !shorthands[v] {
			continue
		}
		if chosen != "" && chosen != v {
			return "", fmt.Errorf("--%s conflicts with --%s %s", v, name, chosen)
		}
		chosen = v
	}
	return chosen, nil
}

func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// actionTimeout gives mutating ops a roomier default (they wait on background
// work on each interface they touch and run per-link) unless the caller set
// --timeout explicitly.
func actionTimeout(cmd *cobra.Command) time.Duration {
	to := common.timeout
	if !cmd.Flags().Changed("timeout") && to < 2*time.Minute {
		to = 2 * time.Minute
	}
	return to
}

// dial connects to the gNMI server; the caller must close the returned conn.
func dial() (gpb.GNMIClient, *grpc.ClientConn) {
	useTLS := globals.useTLS || globals.skipVerify || globals.caFile != "" || globals.serverName != ""
	creds := insecure.NewCredentials()
	if useTLS {
		cfg := &tls.Config{InsecureSkipVerify: globals.skipVerify, ServerName: globals.serverName}
		if globals.caFile != "" {
			pem, err := os.ReadFile(globals.caFile)
			if err != nil {
				fatalf("read --tls-ca: %v", err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				fatalf("--tls-ca %s: no PEM certificates found", globals.caFile)
			}
			cfg.RootCAs = pool
		}
		creds = credentials.NewTLS(cfg)
	}
	slog.Debug("dialing gNMI server", "addr", common.addr, "tls", useTLS)
	conn, err := grpc.NewClient(common.addr, grpc.WithTransportCredentials(creds))
	if err != nil {
		fatalf("connect %s: %v", common.addr, err)
	}
	return gpb.NewGNMIClient(conn), conn
}

// newTelemetryCmd builds "telemetry" (show) and its "clear" subcommand.
func newTelemetryCmd() *cobra.Command {
	view := &telemetryView{}
	cmd := &cobra.Command{
		Use:   "telemetry [interface|all]",
		Short: "show module telemetry (table by default, or --json)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			iface, err := ifaceArg(args)
			if err != nil {
				return err
			}
			client, conn := dial()
			defer conn.Close()
			return view.show(client, iface, common.asJSON)
		},
	}
	view.bind(cmd.Flags())
	cmd.AddCommand(newTelemetryClearCmd(), newRoutineRunCmd("telemetry", "read",
		"read telemetry on the selected interfaces now (the same collection the daemon runs on its schedule) and show the result",
		&telemetryView{}))
	return cmd
}

// routineView is the show side of a routine's data (telemetry rows, event-log
// entries): the filter/format flags it takes and how to fetch and render for
// one interface scope. "telemetry" and "telemetry read" share one view so the
// rows shown after an on-demand routine accept the same flags as the show command.
type routineView interface {
	bind(f *pflag.FlagSet)
	// fetch returns the rows for iface ("" = all) in the view's JSON shape.
	fetch(client gpb.GNMIClient, iface string) (any, error)
	// show fetches and renders (table or JSON).
	show(client gpb.GNMIClient, iface string, asJSON bool) error
}

// telemetryView is the filter/format flag set of "telemetry [interface]".
type telemetryView struct {
	scope                  linkScope
	columns, sortBy, order string
	dport                  int
	module                 moduleFlag
	onlyCols               bool
}

func (v *telemetryView) bind(f *pflag.FlagSet) {
	f.IntVarP(&v.dport, "dport", "d", -1, "filter: datapath id (-1 = all)")
	v.module.bind(f, "filter")
	v.scope.bindSide(f, "filter")
	v.scope.bindTarget(f, "filter")
	f.StringVarP(&v.columns, "columns", "c", defaultTelColumns, "extra metric columns inserted between the standard identity and timestamp columns, or \"all\"; \"fec\" expands to all bins; keys: "+telColumnKeys())
	f.BoolVar(&v.onlyCols, "only-columns", false, "treat --columns as the exact, complete column set (omit the always-on identity/timestamp columns)")
	f.StringVar(&v.sortBy, "sort", "interface", "comma-separated sort columns; prefix \"+\"/\"-\" overrides --order per column")
	f.StringVarP(&v.order, "order", "o", "asc", "default sort direction: asc|desc")
}

func (v *telemetryView) rows(client gpb.GNMIClient, iface string) ([]row, []telColumn, error) {
	target, side, err := v.scope.resolve()
	if err != nil {
		return nil, nil, err
	}
	f := filter{iface: iface, module: v.module.ptr(), dport: v.dport, side: side, target: target}
	cols, err := buildTelColumns(v.columns, v.onlyCols)
	if err != nil {
		return nil, nil, err
	}
	sortKeys, err := parseTelSort(v.sortBy, v.order)
	if err != nil {
		return nil, nil, err
	}
	notifs, err := fetchKind(client, "telemetry", f)
	if err != nil {
		return nil, nil, err
	}
	return sortTelRows(filterRows(rowsFromNotifications(notifs), f), sortKeys), cols, nil
}

func (v *telemetryView) fetch(client gpb.GNMIClient, iface string) (any, error) {
	rows, _, err := v.rows(client, iface)
	if rows == nil {
		rows = []row{}
	}
	return rows, err
}

func (v *telemetryView) show(client gpb.GNMIClient, iface string, asJSON bool) error {
	rows, cols, err := v.rows(client, iface)
	if err != nil {
		return err
	}
	render(rows, asJSON, cols)
	return nil
}

// fetchKind Gets one kind ("telemetry", "event-log" or "firmware") narrowed
// to the filter's interfaces, target and module, plus dport and side for
// telemetry, so the server sends only what the command shows. Only an
// unscoped request (every interface) gets the kind's whole store; a whole-tree
// Get would carry every kind and can pass gRPC's 4 MB receive limit once the
// event-log rings fill. The event-id filter has no path key and stays
// client-side, as do the others, harmlessly.
func fetchKind(client gpb.GNMIClient, kind string, f filter) ([]*gpb.Notification, error) {
	ctx, cancel := context.WithTimeout(context.Background(), common.timeout)
	defer cancel()
	resp, err := client.Get(ctx, &gpb.GetRequest{Encoding: gpb.Encoding_PROTO, Path: []*gpb.Path{kindPath(kind, f)}})
	if err != nil {
		return nil, fmt.Errorf("get: %w", err)
	}
	slog.Debug("received snapshot", "kind", kind, "notifications", len(resp.Notification))
	return resp.Notification, nil
}

// kindPath is interfaces/interface/target/module[/dport/side]/<kind> with a
// keyed element for each set selector (an interface list goes as one
// comma-separated key); dport and side apply to telemetry only.
func kindPath(kind string, f filter) *gpb.Path {
	elem := moduleScopeElems(f.iface, f.target, f.module)
	if kind == "telemetry" {
		if f.dport >= 0 {
			elem = append(elem, &gpb.PathElem{Name: "dport", Key: map[string]string{"id": strconv.Itoa(f.dport)}})
		}
		if f.side != "" {
			elem = append(elem, &gpb.PathElem{Name: "side", Key: map[string]string{"side": strings.ToLower(f.side)}})
		}
	}
	elem = append(elem, &gpb.PathElem{Name: kind})
	return &gpb.Path{Origin: "credo", Elem: elem}
}

// newTelemetryClearCmd builds "telemetry clear <interface|all>".
func newTelemetryClearCmd() *cobra.Command {
	var (
		scope  linkScope
		dport  int
		module moduleFlag
	)
	cmd := &cobra.Command{
		Use:   "clear <interface|all>",
		Short: "clear hardware telemetry counters for the selected links",
		Args:  ifaceArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target, side, err := scope.resolve()
			if err != nil {
				return err
			}
			iface, err := scopeIface(firstArg(args))
			if err != nil {
				return err
			}
			client, conn := dial()
			defer conn.Close()
			if err := doClear(client, actionTimeout(cmd), iface, module.ptr(), dport, side, target); err != nil {
				return fmt.Errorf("clear: %w", err)
			}
			fmt.Println("counters cleared")
			return nil
		},
	}
	f := cmd.Flags()
	f.IntVarP(&dport, "dport", "d", -1, "scope: datapath id (-1 = all)")
	module.bind(f, "scope")
	scope.bindSide(f, "scope")
	scope.bindTarget(f, "scope")
	return cmd
}

// newEventlogsCmd builds "eventlogs" (show) and its "clear" subcommand.
func newEventlogsCmd() *cobra.Command {
	view := &eventsView{}
	cmd := &cobra.Command{
		Use:   "eventlogs [interface|all]",
		Short: "show captured module event-log entries",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			iface, err := ifaceArg(args)
			if err != nil {
				return err
			}
			client, conn := dial()
			defer conn.Close()
			return view.show(client, iface, common.asJSON)
		},
	}
	view.bind(cmd.Flags())
	cmd.AddCommand(newEventlogsClearCmd(), newRoutineRunCmd("event-log", "capture",
		"capture new event-log entries on the selected interfaces now (the same collection the daemon runs on its schedule) and show the entries held for them",
		&eventsView{}))
	return cmd
}

// eventsView is the filter/format flag set of "eventlogs [interface]". Event
// logs are per module, so they select with -m/--module, not --dport.
type eventsView struct {
	scope           linkScope
	sortBy, eventID string
	module          moduleFlag
}

func (v *eventsView) bind(f *pflag.FlagSet) {
	v.module.bind(f, "filter")
	v.scope.bindTarget(f, "filter")
	f.StringVar(&v.sortBy, "sort", "captured", "primary sort key: captured (collection time) or timestamp (device time); entries are then ordered by interface, target, module, uid")
	f.StringVarP(&v.eventID, "event-id", "e", "", "filter: only entries with this event id (hex e.g. 0x0106 or decimal; empty = all)")
}

func (v *eventsView) rows(client gpb.GNMIClient, iface string) ([]eventRow, error) {
	target, _, err := v.scope.resolve()
	if err != nil {
		return nil, err
	}
	f := filter{iface: iface, module: v.module.ptr(), dport: -1, target: target, eventID: -1}
	if v.eventID != "" {
		id, err := strconv.ParseInt(v.eventID, 0, 32)
		if err != nil {
			return nil, fmt.Errorf("invalid --event-id %q: %w", v.eventID, err)
		}
		f.eventID = int(id)
	}
	switch v.sortBy {
	case "captured", "timestamp":
	default:
		return nil, fmt.Errorf("unknown --sort %q (valid: captured, timestamp)", v.sortBy)
	}
	notifs, err := fetchKind(client, "event-log", f)
	if err != nil {
		return nil, err
	}
	rows := filterEvents(eventsFromNotifications(notifs), f)
	sortEvents(rows, v.sortBy)
	return rows, nil
}

func (v *eventsView) fetch(client gpb.GNMIClient, iface string) (any, error) {
	rows, err := v.rows(client, iface)
	if rows == nil {
		rows = []eventRow{}
	}
	return rows, err
}

func (v *eventsView) show(client gpb.GNMIClient, iface string, asJSON bool) error {
	rows, err := v.rows(client, iface)
	if err != nil {
		return err
	}
	renderEvents(rows, asJSON)
	return nil
}

// newEventlogsClearCmd builds "eventlogs clear <interface|all>".
func newEventlogsClearCmd() *cobra.Command {
	var (
		scope  linkScope
		module moduleFlag
		noWait bool
	)
	cmd := &cobra.Command{
		Use:   "clear <interface|all>",
		Short: "wipe the event logs of the selected modules (streams per-module progress)",
		Args:  ifaceArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target, _, err := scope.resolve()
			if err != nil {
				return err
			}
			iface, err := scopeIface(firstArg(args))
			if err != nil {
				return err
			}
			client, conn := dial()
			defer conn.Close()
			id, n, err := startClearEventLogs(client, actionTimeout(cmd), iface, module.ptr(), target)
			if err != nil {
				return fmt.Errorf("clear event logs: %w", err)
			}
			if n > 0 {
				fmt.Printf("clearing %d links (job #%d)\n", n, id)
			} else {
				fmt.Printf("clearing event logs (job #%d)\n", id)
			}
			if noWait {
				return nil
			}
			if err := streamJob(client, common.timeout, id, common.asJSON); err != nil {
				return fmt.Errorf("poll job: %w", err)
			}
			return nil
		},
	}
	f := cmd.Flags()
	module.bind(f, "scope")
	scope.bindTarget(f, "scope")
	f.BoolVarP(&noWait, "no-wait", "n", false, "start the clear and exit without streaming per-link progress")
	return cmd
}

// newRoutineRunCmd builds an on-demand run of one of the collector's periodic
// routines: "<verb> <interface|all>" under the routine's show command, submitted as
// a job and followed to completion. Once the job ends the routine's data for the
// scope is shown through view (which contributes the show command's
// filter/format flags), unless --no-show or --no-wait. With --json the output
// is one object: {"job": ..., "result": [...]}.
func newRoutineRunCmd(routine, verb, short string, view routineView) *cobra.Command {
	var noWait, noShow bool
	cmd := &cobra.Command{
		Use:   verb + " <interface|all>",
		Short: short,
		Args:  ifaceArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			scope, err := scopeIface(firstArg(args))
			if err != nil {
				return err
			}
			client, conn := dial()
			defer conn.Close()
			id, n, err := requestRoutineRun(client, actionTimeout(cmd), routine, scope)
			if err != nil {
				return fmt.Errorf("%s %s: %w", routine, verb, err)
			}
			show := !noWait && !noShow
			if !common.asJSON || !show {
				if n > 0 {
					fmt.Printf("%s: %d links (job #%d)\n", routine, n, id)
				} else {
					fmt.Printf("%s started (job #%d)\n", routine, id)
				}
			}
			if noWait {
				return nil
			}
			if !show {
				if err := streamJob(client, common.timeout, id, common.asJSON); err != nil {
					return fmt.Errorf("poll job: %w", err)
				}
				return nil
			}
			job, err := followJob(client, common.timeout, id, common.asJSON)
			if err != nil {
				return fmt.Errorf("poll job: %w", err)
			}
			if !common.asJSON {
				printJobSummary(*job)
				fmt.Println()
				return view.show(client, scope, false)
			}
			result, err := view.fetch(client, scope)
			if err != nil {
				return err
			}
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(struct {
				Job    jobRow `json:"job"`
				Result any    `json:"result"`
			}{*job, result})
		},
	}
	f := cmd.Flags()
	f.BoolVarP(&noWait, "no-wait", "n", false, "start and exit without streaming per-link progress (implies --no-show)")
	f.BoolVar(&noShow, "no-show", false, "report how it went but do not show the data it produced")
	view.bind(f)
	return cmd
}

// requestRoutineRun issues a gNMI Set on `<routine>/run`, scoped to iface ("" = all),
// returning the job id and planned link count.
func requestRoutineRun(client gpb.GNMIClient, timeout time.Duration, routine, iface string) (int64, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	elem := []*gpb.PathElem{{Name: "interfaces"}}
	if iface != "" {
		elem = append(elem, &gpb.PathElem{Name: "interface", Key: map[string]string{"name": iface}})
	}
	elem = append(elem, &gpb.PathElem{Name: routine}, &gpb.PathElem{Name: "run"})
	resp, err := client.Set(ctx, &gpb.SetRequest{
		Update: []*gpb.Update{{
			Path: &gpb.Path{Origin: "credo", Elem: elem},
			Val:  &gpb.TypedValue{Value: &gpb.TypedValue_BoolVal{BoolVal: true}},
		}},
	})
	if err != nil {
		return 0, 0, err
	}
	id, links := setRespJob(resp)
	return id, links, nil
}

// newTimeCmd builds "time" and its "sync" subcommand.
func newTimeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "time",
		Short: "manage on-module time",
	}
	cmd.AddCommand(newTimeSyncCmd())
	return cmd
}

// newTimeSyncCmd builds "time sync <interface|all>".
func newTimeSyncCmd() *cobra.Command {
	var (
		scope  linkScope
		module moduleFlag
	)
	cmd := &cobra.Command{
		Use:   "sync <interface|all>",
		Short: "sync on-module event-log timestamps to system UTC on the selected modules",
		Args:  ifaceArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target, _, err := scope.resolve()
			if err != nil {
				return err
			}
			iface, err := scopeIface(firstArg(args))
			if err != nil {
				return err
			}
			client, conn := dial()
			defer conn.Close()
			n, err := doEventAction(client, actionTimeout(cmd), "sync-time", iface, module.ptr(), target)
			if err != nil {
				return fmt.Errorf("sync event-log time: %w", err)
			}
			fmt.Println(actionSummary("event-log timestamps synced", n))
			return nil
		},
	}
	f := cmd.Flags()
	module.bind(f, "scope")
	scope.bindTarget(f, "scope")
	return cmd
}

// filter selects a subset of rows by interface/target/module/dport/side. An
// empty interface, nil module, negative dport, or empty side/target matches
// everything.
type filter struct {
	iface   string
	module  *int
	dport   int
	side    string
	target  string
	eventID int // event-log id to match; -1 = all
}

// matchesModule reports whether module is in the filter scope.
func (f filter) matchesModule(module int) bool {
	return f.module == nil || *f.module == module
}

func (f filter) matchRow(r row) bool {
	if !f.matchesIface(r.Interface) {
		return false
	}
	if !f.matchesModule(r.Module) {
		return false
	}
	if f.dport >= 0 && r.Dport != f.dport {
		return false
	}
	if f.side != "" && r.Side != f.side {
		return false
	}
	if f.target != "" && r.Target != f.target {
		return false
	}
	return true
}

func (f filter) matchEvent(r eventRow) bool {
	if !f.matchesIface(r.Interface) {
		return false
	}
	if !f.matchesModule(r.Module) {
		return false
	}
	if f.target != "" && r.Target != f.target {
		return false
	}
	if f.eventID >= 0 && r.EventID != f.eventID {
		return false
	}
	return true
}

// matchesIface reports whether name is in the filter scope. An empty scope
// matches everything; a comma-separated list matches any of its members.
func (f filter) matchesIface(name string) bool {
	if f.iface == "" {
		return true
	}
	for _, n := range strings.Split(f.iface, ",") {
		if strings.TrimSpace(n) == name {
			return true
		}
	}
	return false
}

func filterRows(in []row, f filter) []row {
	out := make([]row, 0, len(in))
	for _, r := range in {
		if f.matchRow(r) {
			out = append(out, r)
		}
	}
	return out
}

func filterEvents(in []eventRow, f filter) []eventRow {
	out := make([]eventRow, 0, len(in))
	for _, r := range in {
		if f.matchEvent(r) {
			out = append(out, r)
		}
	}
	return out
}

// doClear issues a gNMI Set whose path ends in clear-counters, asking the
// server to reset hardware telemetry counters for the selected links.
func doClear(client gpb.GNMIClient, timeout time.Duration, iface string, module *int, dport int, side, target string) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_, err := client.Set(ctx, &gpb.SetRequest{
		Update: []*gpb.Update{{
			Path: buildClearPath(iface, module, dport, side, target),
			Val:  &gpb.TypedValue{Value: &gpb.TypedValue_BoolVal{BoolVal: true}},
		}},
	})
	return err
}

// buildClearPath builds the clear-counters path,
// interfaces/interface/target/module/dport/side/telemetry/clear-counters, adding
// a keyed element for each set scope filter so omitted filters widen the
// selection server-side.
func buildClearPath(iface string, module *int, dport int, side, target string) *gpb.Path {
	elem := moduleScopeElems(iface, target, module)
	if dport >= 0 {
		elem = append(elem, &gpb.PathElem{Name: "dport", Key: map[string]string{"id": strconv.Itoa(dport)}})
	}
	if side != "" {
		elem = append(elem, &gpb.PathElem{Name: "side", Key: map[string]string{"side": strings.ToLower(side)}})
	}
	elem = append(elem, &gpb.PathElem{Name: "telemetry"}, &gpb.PathElem{Name: "clear-counters"})
	return &gpb.Path{Origin: "credo", Elem: elem}
}

// moduleScopeElems is interfaces/interface/target/module with a keyed element
// for each set selector; an unset one is left out (all).
func moduleScopeElems(iface, target string, module *int) []*gpb.PathElem {
	elem := []*gpb.PathElem{{Name: "interfaces"}}
	if iface != "" {
		elem = append(elem, &gpb.PathElem{Name: "interface", Key: map[string]string{"name": iface}})
	}
	if target != "" {
		elem = append(elem, &gpb.PathElem{Name: "target", Key: map[string]string{"target": strings.ToLower(target)}})
	}
	if module != nil {
		elem = append(elem, &gpb.PathElem{Name: "module", Key: map[string]string{"module": strconv.Itoa(*module)}})
	}
	return elem
}

// doEventAction issues a gNMI Set whose path ends in event-log/<action> (clear
// or sync-time), asking the server to wipe or time-sync event logs for the
// selected links. It returns the number of links the server reported completing
// (-1 if the server did not report a count).
func doEventAction(client gpb.GNMIClient, timeout time.Duration, action string, iface string, module *int, target string) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	resp, err := client.Set(ctx, &gpb.SetRequest{
		Update: []*gpb.Update{{
			Path: buildEventPath(action, iface, module, target),
			Val:  &gpb.TypedValue{Value: &gpb.TypedValue_BoolVal{BoolVal: true}},
		}},
	})
	if err != nil {
		return 0, err
	}
	return setRespLinks(resp), nil
}

// actionSummary appends the completed link count to msg when the server
// reported one (n >= 0), pluralising "link" appropriately.
func actionSummary(msg string, n int) string {
	if n < 0 {
		return msg
	}
	unit := "links"
	if n == 1 {
		unit = "link"
	}
	return fmt.Sprintf("%s on %d %s", msg, n, unit)
}

// setRespLinks extracts the links[count=N] value the server encodes on a Set
// result path, returning -1 when absent.
func setRespLinks(resp *gpb.SetResponse) int {
	for _, r := range resp.GetResponse() {
		for _, e := range r.GetPath().GetElem() {
			if e.GetName() == "links" {
				if v, err := strconv.Atoi(e.GetKey()["count"]); err == nil {
					return v
				}
			}
		}
	}
	return -1
}

// setRespJob extracts the job[id=..][links=..] values the server encodes on a
// Set result path, returning (0, -1) when absent.
func setRespJob(resp *gpb.SetResponse) (id int64, links int) {
	links = -1
	for _, r := range resp.GetResponse() {
		for _, e := range r.GetPath().GetElem() {
			if e.GetName() == "job" {
				if v, err := strconv.ParseInt(e.GetKey()["id"], 10, 64); err == nil {
					id = v
				}
				if v, err := strconv.Atoi(e.GetKey()["links"]); err == nil {
					links = v
				}
			}
		}
	}
	return id, links
}

// startClearEventLogs asks the server to begin an asynchronous clear-eventlogs
// operation over the selected links. It returns the started job id and the
// number of links enrolled; the caller polls the job for per-link progress.
func startClearEventLogs(client gpb.GNMIClient, timeout time.Duration, iface string, module *int, target string) (int64, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	resp, err := client.Set(ctx, &gpb.SetRequest{
		Update: []*gpb.Update{{
			Path: buildEventPath("clear", iface, module, target),
			Val:  &gpb.TypedValue{Value: &gpb.TypedValue_BoolVal{BoolVal: true}},
		}},
	})
	if err != nil {
		return 0, 0, err
	}
	id, links := setRespJob(resp)
	return id, links, nil
}

// linkState is one interface's live activity, decoded from a link-state Get.
// When busy, Dport/Target/Side report where the running operation currently is
// (Dport is -1 when there is no current position).
type linkState struct {
	Interface       string  `json:"interface"`
	PortID          *int    `json:"port_id,omitempty"` // 0-based interface index; nil from servers without port_id
	Mode            string  `json:"mode,omitempty"`
	State           string  `json:"state"` // idle | busy
	Operation       string  `json:"operation,omitempty"`
	Present         *bool   `json:"present,omitempty"`
	Credo           *bool   `json:"credo,omitempty"`
	Module          string  `json:"module_state,omitempty"` // ready | low-power | absent | ...
	Form            string  `json:"form_factor,omitempty"`  // qsfp | qsfp-dd | osfp | ...
	Vendor          string  `json:"vendor,omitempty"`
	Part            string  `json:"part_number,omitempty"`
	Serial          string  `json:"serial,omitempty"`
	Media           string  `json:"media_interface,omitempty"` // speed+reach, e.g. 400GBASE-DR4
	Cable           string  `json:"cable_type,omitempty"`
	Remotes         int     `json:"remote_count,omitempty"`       // far-end modules the cable fans out to; >1 = breakout
	DportsPerModule int     `json:"dports_per_module,omitempty"`  // datapaths mapped to each far-end module
	TelemetryVer    *string `json:"telemetry_version,omitempty"`  // Credo telemetry version: "0.9" or "1.0"
	EventLogRev     *int    `json:"event_log_revision,omitempty"` // event-log entry format revision
	FaultCause      *int    `json:"fault_cause,omitempty"`        // CMIS fault cause while in fault; 0x26 = auto-shutdown
	// ASDDesired is the interface's desired auto-shutdown setting, ASDActual
	// what its module last reported (enabled|disabled|unsupported; "" unknown).
	ASDDesired string `json:"auto_shutdown_desired,omitempty"`
	ASDActual  string `json:"auto_shutdown_actual,omitempty"`
	// Onboarding is managed-mode onboarding's status for the interface's
	// module; nil from an unmanaged server or before a module is seen.
	Onboarding *onboarding `json:"onboarding,omitempty"`
	Dport      int         `json:"dport"`
	Target     string      `json:"target,omitempty"`
	Side       string      `json:"side,omitempty"`
	// Last periodic routine of each kind on this interface, run by its worker.
	Telemetry *routineResult `json:"telemetry,omitempty"`
	EventLog  *routineResult `json:"event_log,omitempty"`
	TimeSync  *routineResult `json:"time_sync,omitempty"`
	// AutoShutdown is the last auto-shutdown check (read, and rewrite if needed).
	AutoShutdown *routineResult `json:"auto_shutdown,omitempty"`
}

// onboarding is where an interface's module is in managed-mode onboarding.
type onboarding struct {
	State  string `json:"state"` // pending | running | done | failed | skipped
	At     string `json:"at,omitempty"`
	Serial string `json:"serial,omitempty"`
	Reason string `json:"reason,omitempty"`
	Job    int64  `json:"job,omitempty"`
}

func (l *linkState) onboard() *onboarding {
	if l.Onboarding == nil {
		l.Onboarding = &onboarding{}
	}
	return l.Onboarding
}

// routineResult is how an interface's last periodic routine of one kind went.
type routineResult struct {
	LastAt string `json:"last_at"`
	OK     bool   `json:"ok"`
	Links  int    `json:"links"`
	Failed int    `json:"failed"`
	Reason string `json:"reason,omitempty"`
}

func (l *linkState) routine(name string) *routineResult {
	var p **routineResult
	switch name {
	case "telemetry":
		p = &l.Telemetry
	case "event-log":
		p = &l.EventLog
	case "time-sync":
		p = &l.TimeSync
	case "auto-shutdown":
		p = &l.AutoShutdown
	default:
		return nil
	}
	if *p == nil {
		*p = &routineResult{}
	}
	return *p
}

// streamJob polls job id and prints new stdout lines as they appear, then a
// final status line once the job reaches a terminal state.
func streamJob(client gpb.GNMIClient, pollTimeout time.Duration, id int64, asJSON bool) error {
	job, err := followJob(client, pollTimeout, id, asJSON)
	if err != nil {
		return err
	}
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(job)
	}
	printJobSummary(*job)
	return nil
}

// followJob polls job id until it reaches a terminal state and returns it. In
// table mode it prints the job's new stdout lines as they appear; in JSON mode
// it prints nothing, leaving the caller to encode the result.
func followJob(client gpb.GNMIClient, pollTimeout time.Duration, id int64, asJSON bool) (*jobRow, error) {
	printed := 0
	for {
		job, err := getJob(client, pollTimeout, id)
		if err != nil {
			return nil, err
		}
		if job == nil {
			time.Sleep(500 * time.Millisecond)
			continue
		}
		if !asJSON {
			lines := stdoutLines(job.Stdout)
			for ; printed < len(lines); printed++ {
				fmt.Printf("  %s\n", lines[printed])
			}
		}
		if jobTerminal(job.State) {
			return job, nil
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// printJobSummary prints a finished job's one-line outcome. A set-mode job's
// units are interfaces, every other job's are links.
func printJobSummary(job jobRow) {
	unit := "links"
	if job.Kind == "set-mode" {
		unit = "interfaces"
	}
	fmt.Printf("%s — %d/%d %s: %d ok, %d failed, %d blocked, %d canceled (%s)\n",
		job.State, job.Succeeded+job.Failed+job.Blocked+job.Canceled, job.links(), unit,
		job.Succeeded, job.Failed, job.Blocked, job.Canceled, jobDuration(job))
}

// jobTerminal reports whether a job state is final.
func jobTerminal(state string) bool {
	return state == "completed" || state == "failed" || state == "blocked" || state == "canceled"
}

// stdoutLines splits a job's accumulated stdout into non-empty lines.
func stdoutLines(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	for _, line := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		out = append(out, line)
	}
	return out
}

// getLinkStates fetches and decodes the per-link state matching scope.
func getLinkStates(client gpb.GNMIClient, timeout time.Duration, scope filter) ([]linkState, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	resp, err := client.Get(ctx, &gpb.GetRequest{
		Encoding: gpb.Encoding_PROTO,
		Path:     []*gpb.Path{linkStatePath(scope)},
	})
	if err != nil {
		return nil, err
	}
	return parseLinkStates(resp.GetNotification()), nil
}

// linkStatePath builds the link-state Get path, adding the interface key when a
// scope filter is set so an omitted interface widens the selection server-side.
func linkStatePath(scope filter) *gpb.Path {
	elem := []*gpb.PathElem{{Name: "link-state"}}
	if scope.iface != "" {
		elem = append(elem, &gpb.PathElem{Name: "interface", Key: map[string]string{"name": scope.iface}})
	}
	return &gpb.Path{Origin: "credo", Elem: elem}
}

// parseLinkStates decodes link-state notifications into sorted linkState rows.
func parseLinkStates(notifs []*gpb.Notification) []linkState {
	var out []linkState
	for _, n := range notifs {
		ls := linkState{Dport: -1}
		for _, e := range n.GetPrefix().GetElem() {
			if e.Name == "interface" {
				ls.Interface = e.Key["name"]
				if id, err := strconv.Atoi(e.Key["port_id"]); err == nil {
					ls.PortID = &id
				}
			}
		}
		for _, u := range n.GetUpdate() {
			v := u.GetVal()
			switch leafName(u.GetPath()) {
			case "state":
				ls.State = v.GetStringVal()
			case "operation":
				ls.Operation = v.GetStringVal()
			case "telemetry-last-at", "event-log-last-at", "time-sync-last-at", "auto-shutdown-last-at":
				ls.routine(strings.TrimSuffix(leafName(u.GetPath()), "-last-at")).LastAt = v.GetStringVal()
			case "telemetry-ok", "event-log-ok", "time-sync-ok", "auto-shutdown-ok":
				ls.routine(strings.TrimSuffix(leafName(u.GetPath()), "-ok")).OK = v.GetBoolVal()
			case "telemetry-links", "event-log-links", "time-sync-links", "auto-shutdown-links":
				ls.routine(strings.TrimSuffix(leafName(u.GetPath()), "-links")).Links, _ = strconv.Atoi(v.GetStringVal())
			case "telemetry-failed", "event-log-failed", "time-sync-failed", "auto-shutdown-failed":
				ls.routine(strings.TrimSuffix(leafName(u.GetPath()), "-failed")).Failed, _ = strconv.Atoi(v.GetStringVal())
			case "telemetry-reason", "event-log-reason", "time-sync-reason", "auto-shutdown-reason":
				ls.routine(strings.TrimSuffix(leafName(u.GetPath()), "-reason")).Reason = v.GetStringVal()
			case "auto-shutdown-desired":
				ls.ASDDesired = v.GetStringVal()
			case "auto-shutdown-actual":
				ls.ASDActual = v.GetStringVal()
			case "onboarding-state":
				ls.onboard().State = v.GetStringVal()
			case "onboarding-at":
				ls.onboard().At = v.GetStringVal()
			case "onboarding-serial":
				ls.onboard().Serial = v.GetStringVal()
			case "onboarding-reason":
				ls.onboard().Reason = v.GetStringVal()
			case "onboarding-job":
				ls.onboard().Job, _ = strconv.ParseInt(v.GetStringVal(), 10, 64)
			case "fault-cause":
				n := int(v.GetIntVal())
				ls.FaultCause = &n
			case "mode":
				ls.Mode = v.GetStringVal()
			case "present":
				b := v.GetBoolVal()
				ls.Present = &b
			case "credo":
				b := v.GetBoolVal()
				ls.Credo = &b
			case "module-state":
				ls.Module = v.GetStringVal()
			case "form-factor":
				ls.Form = v.GetStringVal()
			case "vendor":
				ls.Vendor = v.GetStringVal()
			case "part-number":
				ls.Part = v.GetStringVal()
			case "serial":
				ls.Serial = v.GetStringVal()
			case "media-interface":
				ls.Media = v.GetStringVal()
			case "cable-type":
				ls.Cable = v.GetStringVal()
			case "remote-count":
				ls.Remotes = int(v.GetIntVal())
			case "dports-per-module":
				ls.DportsPerModule = int(v.GetIntVal())
			case "telemetry-version":
				name := v.GetStringVal()
				if name == "" { // an older server sends the raw register value
					name = model.TelemetryVersionName(int(v.GetIntVal()))
				}
				ls.TelemetryVer = &name
			case "event-log-revision":
				n := int(v.GetIntVal())
				ls.EventLogRev = &n
			case "dport":
				ls.Dport, _ = strconv.Atoi(v.GetStringVal())
			case "target":
				ls.Target = v.GetStringVal()
			case "side":
				ls.Side = v.GetStringVal()
			}
		}
		out = append(out, ls)
	}
	sort.Slice(out, func(i, j int) bool { return lessInterface(out[i].Interface, out[j].Interface) })
	return out
}

// leafName returns the final path element name of a leaf update path.
func leafName(p *gpb.Path) string {
	elems := p.GetElem()
	if len(elems) == 0 {
		return ""
	}
	return elems[len(elems)-1].Name
}

// buildEventPath builds the event-log/<action> path, adding a keyed element for
// each set scope filter so omitted filters widen the selection server-side.
// Event logs are per module: interfaces/interface/target/module/event-log/<action>.
func buildEventPath(action string, iface string, module *int, target string) *gpb.Path {
	elem := moduleScopeElems(iface, target, module)
	elem = append(elem, &gpb.PathElem{Name: "event-log"}, &gpb.PathElem{Name: action})
	return &gpb.Path{Origin: "credo", Elem: elem}
}

// row is one telemetry sample identified by (interface, target, module, dport,
// side).
type row struct {
	Interface string                 `json:"name"`
	Target    string                 `json:"target"`
	Module    int                    `json:"module"`
	Dport     int                    `json:"dport"`
	Side      string                 `json:"side"`
	UpdatedAt time.Time              `json:"updated_at"`
	Metrics   map[string]interface{} `json:"metrics"`
	EyeHeight []int64                `json:"eye_height,omitempty"`
	FecHist   []int64                `json:"fec_histogram,omitempty"`
}

func rowsFromNotifications(notifs []*gpb.Notification) []row {
	var rows []row
	for _, n := range notifs {
		if isEventNotification(n) {
			continue // event-log entries are rendered separately (eventlogs)
		}
		if isFirmwareNotification(n) {
			continue // firmware readings are rendered separately (firmware)
		}
		r := row{Metrics: map[string]interface{}{}}
		if ts := n.GetTimestamp(); ts > 0 {
			r.UpdatedAt = time.Unix(0, ts).UTC()
		}
		eyes := map[int]int64{}
		hist := map[int]int64{}

		for _, e := range n.GetPrefix().GetElem() {
			switch e.Name {
			case "interface":
				r.Interface = e.Key["name"]
			case "target":
				r.Target = e.Key["target"]
			case "module":
				r.Module = atoi(e.Key["module"])
			case "dport":
				r.Dport = atoi(e.Key["id"])
			case "side":
				r.Side = e.Key["side"]
			}
		}

		for _, u := range n.GetUpdate() {
			elem := u.GetPath().GetElem()
			if len(elem) == 0 {
				continue
			}
			leaf := elem[len(elem)-1]
			val := decodeValue(u.GetVal())
			switch leaf.Name {
			case "eye-height":
				eyes[atoi(leaf.Key["level"])] = toInt64(val)
			case "fec-histogram":
				hist[atoi(leaf.Key["bin"])] = toInt64(val)
			default:
				r.Metrics[leaf.Name] = val
			}
		}
		r.EyeHeight = denseInts(eyes)
		r.FecHist = denseInts(hist)
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool {
		return identityLess(rows[i], rows[j])
	})
	return rows
}

// telColumn describes one telemetry table column: how to pull the raw value
// from a row, how to format it, and whether it is numeric (right-aligned).
type telColumn struct {
	key    string
	header string
	num    bool
	raw    func(r row) interface{}
	fmt    func(interface{}) string
}

func metric(key string) func(r row) interface{} {
	return func(r row) interface{} { return r.Metrics[key] }
}

// telColumns is the ordered registry of selectable telemetry columns.
var telColumns = []telColumn{
	{"interface", "INTERFACE", false, func(r row) interface{} { return r.Interface }, strFmt},
	{"dport", "DP", true, func(r row) interface{} { return r.Dport }, num},
	{"side", "SIDE", false, func(r row) interface{} { return r.Side }, strFmt},
	{"target", "TARGET", false, func(r row) interface{} { return r.Target }, strFmt},
	{"status", "STATUS", false, metric("status"), strFmt},
	{"link", "LINK", false, metric("link-status"), link},
	{"rating", "RATING", true, metric("rating-score"), num},
	{"category", "CATEGORY", false, metric("lowest-rating-category"), strFmt},
	{"snr", "SNR", true, metric("snr"), num},
	{"mpi", "MPI", true, metric("mpi"), num},
	{"ltp", "LTP", true, metric("ltp"), num},
	{"ber", "PRE-FEC-BER", true, metric("pre-fec-ber"), sci},
	{"postfec", "POST-FEC", true, metric("post-fec-errors"), num},
	{"fecbin", "FEC-BIN", true, metric("fec-bin-max"), num},
	{"eye", "EYE", false, func(r row) interface{} { return r.EyeHeight }, eyeFmt},
	{"temp", "TEMP", true, metric("temperature"), num},
	{"volt", "VOLT", true, metric("voltage"), num},
	{"lasertemp", "LASER-TEMP", true, metric("laser-temperature"), num},
	{"txmin", "TX-MIN", true, metric("optical-tx-power-min"), num},
	{"txmax", "TX-MAX", true, metric("optical-tx-power-max"), num},
	{"rxmin", "RX-MIN", true, metric("optical-rx-power-min"), num},
	{"rxmax", "RX-MAX", true, metric("optical-rx-power-max"), num},
	{"downcnt", "DOWN-CNT", true, metric("link-down-counter"), num},
	{"uptime", "UP-TIME", true, metric("link-up-time"), upFmt},
	{"modflag", "MOD-FLAG", false, metric("module-flag"), modFlagFmt},
	{"optflag", "OPT-FLAG", false, metric("optical-power-flag"), optFlagFmt},
	{"biasflag", "BIAS-FLAG", false, metric("optical-laser-bias-flag"), biasFlagFmt},
	{"serial", "SERIAL", false, metric("serial-number"), strFmt},
	{"timestamp", "TIMESTAMP", false, func(r row) interface{} { return r.UpdatedAt }, tsFmt},
	{"lastupdate", "LAST-UPDATE", true, func(r row) interface{} { return r.UpdatedAt }, ageFmt},
}

// defaultTelColumns is the metric set inserted between the always-on identity
// and timestamp columns.
const defaultTelColumns = "status,link,rating,category,snr,ber,postfec,temp,volt"

// init appends one numeric column per FEC histogram bin (fec0..fec15).
func init() {
	for i := 0; i < 16; i++ {
		i := i
		telColumns = append(telColumns, telColumn{
			key:    fmt.Sprintf("fec%d", i),
			header: fmt.Sprintf("FEC%d", i),
			num:    true,
			raw:    func(r row) interface{} { return fecBin(r, i) },
			fmt:    fecFmt,
		})
	}
}

// fecBin returns the count in FEC histogram bin i. Bins past the highest
// non-zero bin are returned as nil so they render as blank space.
func fecBin(r row, i int) interface{} {
	if i >= len(r.FecHist) {
		return nil
	}
	v := r.FecHist[i]
	if v == 0 && i > lastFecBin(r.FecHist) {
		return nil
	}
	return v
}

// lastFecBin returns the index of the highest non-zero bin, or -1 if none.
func lastFecBin(h []int64) int {
	last := -1
	for i, v := range h {
		if v != 0 {
			last = i
		}
	}
	return last
}

// fixedLeadingKeys and fixedTrailingKeys are always shown (in this order),
// bracketing the user-selected metric columns unless -only-columns is set.
var (
	fixedLeadingKeys  = []string{"interface", "dport", "side", "target"}
	fixedTrailingKeys = []string{"timestamp", "lastupdate", "serial"}
)

func telColByKey(key string) (telColumn, bool) {
	for _, c := range telColumns {
		if c.key == key {
			return c, true
		}
	}
	return telColumn{}, false
}

func telColumnKeys() string {
	keys := make([]string, len(telColumns))
	for i, c := range telColumns {
		keys[i] = c.key
	}
	return strings.Join(keys, ", ")
}

// resolveTelColumns maps a comma-separated key list (or "all") to columns.
func resolveTelColumns(spec string) ([]telColumn, error) {
	if strings.TrimSpace(spec) == "all" {
		return telColumns, nil
	}
	var out []telColumn
	for _, k := range strings.Split(spec, ",") {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		if k == "fec" || k == "fechist" {
			out = append(out, fecBinColumns()...)
			continue
		}
		c, ok := telColByKey(k)
		if !ok {
			return nil, fmt.Errorf("unknown column %q (valid: %s)", k, telColumnKeys())
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no columns selected")
	}
	return out, nil
}

// fecBinColumns returns the per-bin FEC columns (fec0..fec15) in order.
func fecBinColumns() []telColumn {
	cols := make([]telColumn, 16)
	for i := 0; i < 16; i++ {
		cols[i], _ = telColByKey(fmt.Sprintf("fec%d", i))
	}
	return cols
}

// buildTelColumns resolves the -columns spec into the final ordered column set.
// Unless exact is set, the standard identity columns are prepended and the
// timestamp/serial columns appended, with any duplicates dropped from the middle.
func buildTelColumns(spec string, exact bool) ([]telColumn, error) {
	mid, err := resolveTelColumns(spec)
	if err != nil {
		return nil, err
	}
	if exact {
		return mid, nil
	}
	fixed := map[string]bool{}
	var out []telColumn
	for _, k := range fixedLeadingKeys {
		fixed[k] = true
		c, _ := telColByKey(k)
		out = append(out, c)
	}
	for _, k := range fixedTrailingKeys {
		fixed[k] = true
	}
	for _, c := range mid {
		if fixed[c.key] {
			continue
		}
		out = append(out, c)
	}
	for _, k := range fixedTrailingKeys {
		c, _ := telColByKey(k)
		out = append(out, c)
	}
	return out, nil
}

// sortKey is one column to sort by, optionally descending.
type sortKey struct {
	col  telColumn
	desc bool
}

// parseTelSort parses a comma-separated sort spec. Each column defaults to the
// direction given by order ("asc"/"desc"); a "+"/"-" prefix overrides it.
func parseTelSort(spec, order string) ([]sortKey, error) {
	defaultDesc := false
	switch strings.ToLower(strings.TrimSpace(order)) {
	case "", "asc", "ascending":
		defaultDesc = false
	case "desc", "descending":
		defaultDesc = true
	default:
		return nil, fmt.Errorf("unknown order %q (valid: asc, desc)", order)
	}
	var out []sortKey
	for _, k := range strings.Split(spec, ",") {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		desc := defaultDesc
		switch {
		case strings.HasPrefix(k, "-"):
			desc, k = true, strings.TrimPrefix(k, "-")
		case strings.HasPrefix(k, "+"):
			desc, k = false, strings.TrimPrefix(k, "+")
		}
		c, ok := telColByKey(k)
		if !ok {
			return nil, fmt.Errorf("unknown sort column %q (valid: %s)", k, telColumnKeys())
		}
		out = append(out, sortKey{col: c, desc: desc})
	}
	return out, nil
}

// sortTelRows stably sorts rows by the given keys; the incoming order (interface,
// dport, side, target) breaks ties.
func sortTelRows(rows []row, keys []sortKey) []row {
	if len(keys) == 0 {
		return rows
	}
	sort.SliceStable(rows, func(i, j int) bool {
		for _, k := range keys {
			less, equal := compareTel(k.col, rows[i], rows[j])
			if equal {
				continue
			}
			if k.desc {
				return !less
			}
			return less
		}
		return identityLess(rows[i], rows[j])
	})
	return rows
}

// identityLess breaks sort ties by link identity (interface, dport, side,
// target), always ascending, so equal-metric rows keep a stable order.
func identityLess(a, b row) bool {
	if a.Interface != b.Interface {
		return lessInterface(a.Interface, b.Interface)
	}
	if a.Dport != b.Dport {
		return a.Dport < b.Dport
	}
	if a.Side != b.Side {
		return a.Side < b.Side
	}
	return a.Target < b.Target
}

// lessInterface orders interface names naturally, so swp2 sorts before swp10 by
// comparing digit runs numerically and everything else lexically.
func lessInterface(a, b string) bool {
	for len(a) > 0 && len(b) > 0 {
		ad, bd := a[0] >= '0' && a[0] <= '9', b[0] >= '0' && b[0] <= '9'
		if ad && bd {
			an, aRest := leadingDigits(a)
			bn, bRest := leadingDigits(b)
			if an != bn {
				return an < bn
			}
			a, b = aRest, bRest
			continue
		}
		if a[0] != b[0] {
			return a[0] < b[0]
		}
		a, b = a[1:], b[1:]
	}
	return len(a) < len(b)
}

// leadingDigits returns the numeric value of the leading digit run and the rest.
func leadingDigits(s string) (uint64, string) {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	n, _ := strconv.ParseUint(s[:i], 10, 64)
	return n, s[i:]
}

// compareTel reports whether a<b for a column, and whether they compare equal.
func compareTel(c telColumn, a, b row) (less, equal bool) {
	if c.key == "interface" {
		if a.Interface == b.Interface {
			return false, true
		}
		return lessInterface(a.Interface, b.Interface), false
	}
	if c.num {
		av, bv := toFloat(c.raw(a)), toFloat(c.raw(b))
		return av < bv, av == bv
	}
	as, bs := c.fmt(c.raw(a)), c.fmt(c.raw(b))
	return as < bs, as == bs
}

func render(rows []row, asJSON bool, cols []telColumn) {
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if rows == nil {
			rows = []row{}
		}
		_ = enc.Encode(rows)
		return
	}
	if len(rows) == 0 {
		fmt.Println("(no samples — is the server discovering modules yet?)")
		return
	}
	headers := make([]string, len(cols))
	rightAlign := make([]bool, len(cols))
	for i, c := range cols {
		headers[i] = c.header
		rightAlign[i] = c.num
	}
	cells := make([][]string, len(rows))
	for i, r := range rows {
		line := make([]string, len(cols))
		for j, c := range cols {
			line[j] = c.fmt(c.raw(r))
		}
		cells[i] = line
	}
	gutters := make([]int, len(cols))
	for i, c := range cols {
		g := 3
		if i > 0 && isFecBinCol(c.key) && isFecBinCol(cols[i-1].key) {
			g = 1 // pack adjacent FEC-bin columns tightly
		}
		gutters[i] = g
	}
	renderTable(headers, rightAlign, cells, gutters)
}

// isFecBinCol reports whether key is a per-bin FEC column (fec0..fec15).
func isFecBinCol(key string) bool {
	return len(key) > 3 && key[:3] == "fec" && key[3] >= '0' && key[3] <= '9'
}

// renderTable prints a fixed-width table, right-aligning the flagged (numeric)
// columns; gutters[i] is the number of spaces before column i (i > 0).
func renderTable(headers []string, rightAlign []bool, rows [][]string, gutters []int) {
	widths := make([]int, len(headers))
	for i, h := range headers {
		widths[i] = len(h)
	}
	for _, r := range rows {
		for i, c := range r {
			if len(c) > widths[i] {
				widths[i] = len(c)
			}
		}
	}
	var sb strings.Builder
	writeRow := func(cells []string) {
		for i, c := range cells {
			if i > 0 {
				sb.WriteString(strings.Repeat(" ", gutters[i]))
			}
			pad := widths[i] - len(c)
			last := i == len(cells)-1
			if rightAlign[i] {
				sb.WriteString(strings.Repeat(" ", pad))
				sb.WriteString(c)
			} else {
				sb.WriteString(c)
				if !last {
					sb.WriteString(strings.Repeat(" ", pad))
				}
			}
		}
		sb.WriteByte('\n')
	}
	writeRow(headers)
	for _, r := range rows {
		writeRow(r)
	}
	fmt.Print(sb.String())
}

// eventRow is one captured event-log entry identified by (interface, target,
// module, uid).
type eventRow struct {
	Interface        string `json:"name"`
	Target           string `json:"target"`
	Module           int    `json:"module"`
	UID              uint64 `json:"uid"`
	Timestamp        string `json:"timestamp"`
	CaptureTimestamp string `json:"capture_timestamp"`
	Event            string `json:"event"`
	EventID          int    `json:"event_id"`
	Detail1          string `json:"detail1"`
	Detail2          string `json:"detail2"`
	Detail1Desc      string `json:"detail1_desc,omitempty"`
	Detail2Desc      string `json:"detail2_desc,omitempty"`
	// Detail3/4 are present only for revision-2 event-log entries.
	Detail3     string `json:"detail3,omitempty"`
	Detail4     string `json:"detail4,omitempty"`
	Detail3Desc string `json:"detail3_desc,omitempty"`
	Detail4Desc string `json:"detail4_desc,omitempty"`
}

// eventsFromNotifications extracts event-log entries (notifications whose prefix
// contains an "event-log" element), ignoring telemetry notifications.
func eventsFromNotifications(notifs []*gpb.Notification) []eventRow {
	var rows []eventRow
	for _, n := range notifs {
		if !isEventNotification(n) {
			continue
		}
		var r eventRow
		for _, e := range n.GetPrefix().GetElem() {
			switch e.Name {
			case "interface":
				r.Interface = e.Key["name"]
			case "target":
				r.Target = e.Key["target"]
			case "module":
				r.Module = atoi(e.Key["module"])
			case "entry":
				r.UID, _ = strconv.ParseUint(e.Key["uid"], 10, 64)
			}
		}
		for _, u := range n.GetUpdate() {
			elem := u.GetPath().GetElem()
			if len(elem) == 0 {
				continue
			}
			val := decodeValue(u.GetVal())
			switch elem[len(elem)-1].Name {
			case "timestamp":
				r.Timestamp, _ = val.(string)
			case "capture-timestamp":
				r.CaptureTimestamp, _ = val.(string)
			case "event":
				r.Event, _ = val.(string)
			case "event-id":
				r.EventID = int(toInt64(val))
			case "detail1":
				r.Detail1, _ = val.(string)
			case "detail2":
				r.Detail2, _ = val.(string)
			case "detail1-desc":
				r.Detail1Desc, _ = val.(string)
			case "detail2-desc":
				r.Detail2Desc, _ = val.(string)
			case "detail3":
				r.Detail3, _ = val.(string)
			case "detail4":
				r.Detail4, _ = val.(string)
			case "detail3-desc":
				r.Detail3Desc, _ = val.(string)
			case "detail4-desc":
				r.Detail4Desc, _ = val.(string)
			}
		}
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.Interface != b.Interface {
			return a.Interface < b.Interface
		}
		if a.Target != b.Target {
			return a.Target < b.Target
		}
		if a.Module != b.Module {
			return a.Module < b.Module
		}
		return a.UID < b.UID
	})
	return rows
}

// sortEvents applies one absolute total order: primary time key (capture time by
// default, device timestamp when key=="timestamp"), then interface, target, module, uid.
func sortEvents(rows []eventRow, key string) {
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		at, bt := a.CaptureTimestamp, b.CaptureTimestamp
		if key == "timestamp" {
			at, bt = a.Timestamp, b.Timestamp
		}
		if at != bt {
			return at < bt
		}
		if a.Interface != b.Interface {
			return lessInterface(a.Interface, b.Interface)
		}
		if a.Target != b.Target {
			return a.Target < b.Target
		}
		if a.Module != b.Module {
			return a.Module < b.Module
		}
		return a.UID < b.UID
	})
}

func renderEvents(rows []eventRow, asJSON bool) {
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if rows == nil {
			rows = []eventRow{}
		}
		_ = enc.Encode(rows)
		return
	}
	if len(rows) == 0 {
		fmt.Println("(no event-log entries captured yet)")
		return
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "INTERFACE\tTARGET\tMOD\tUID\tTIMESTAMP\tCAPTURED\tEVENT-ID\tEVENT\tDESCRIPTION\tDETAIL1\tDETAIL2")
	for _, r := range rows {
		fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%s\t%s\t0x%04X\t%s\t%s\t%s\t%s\n",
			r.Interface, r.Target, r.Module, r.UID, r.Timestamp, r.CaptureTimestamp, r.EventID, r.Event,
			eventDescription(r), r.Detail1, r.Detail2)
	}
	_ = w.Flush()
}

// eventDescription joins the decoded detail descriptions into one column, or "-"
// when the event carries no decoded detail.
func eventDescription(r eventRow) string {
	var parts []string
	if r.Detail1Desc != "" {
		parts = append(parts, r.Detail1Desc)
	}
	if r.Detail2Desc != "" {
		parts = append(parts, r.Detail2Desc)
	}
	if r.Detail3Desc != "" {
		parts = append(parts, r.Detail3Desc)
	}
	if r.Detail4Desc != "" {
		parts = append(parts, r.Detail4Desc)
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, " ")
}

// newStateCmd builds "state" (show) and its "set-mode" subcommand. "state"
// shows the per-interface link-state view (idle/busy plus the running
// operation's current position), filterable by interface.
func newStateCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "state [interface|all]",
		Short: "show per-interface link state",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			iface, err := ifaceArg(args)
			if err != nil {
				return err
			}
			client, conn := dial()
			defer conn.Close()
			states, err := getLinkStates(client, common.timeout, filter{iface: iface})
			if err != nil {
				return fmt.Errorf("get link state: %w", err)
			}
			renderLinks(states, common.asJSON)
			return nil
		},
	}
	cmd.AddCommand(newSetModeCmd(), newStateDumpCmd())
	return cmd
}

// newSetModeCmd builds "state set-mode <interface|all> <mode>". "all" is expanded
// to the live interface list because the server needs an explicit set to write.
// The mode is applied by a job (one task per interface, run after anything
// already running there); the command follows it and reports where it applied.
func newSetModeCmd() *cobra.Command {
	var noWait bool
	cmd := &cobra.Command{
		Use:   "set-mode <interface|all> <mode>",
		Short: "set the interface operation mode: debug|provisioning|staging|production|down",
		Args:  ifaceArgs(2),
		RunE: func(_ *cobra.Command, args []string) error {
			iface, rest := splitIfaceArg(args, 2)
			mode := strings.ToLower(rest[0])
			client, conn := dial()
			defer conn.Close()
			ifaces, err := resolveModeScope(client, common.timeout, iface)
			if err != nil {
				return fmt.Errorf("set operation-mode: %w", err)
			}
			id, n, err := doSetMode(client, common.timeout, ifaces, mode)
			if err != nil {
				return fmt.Errorf("set operation-mode: %w", err)
			}
			if !common.asJSON || noWait {
				fmt.Printf("operation-mode %s on %d interfaces (job #%d; applies after any running job)\n", mode, n, id)
			}
			if noWait {
				return nil
			}
			if err := streamJob(client, common.timeout, id, common.asJSON); err != nil {
				return fmt.Errorf("poll job: %w", err)
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&noWait, "no-wait", "n", false, "queue the mode change and exit without waiting for it to apply")
	return cmd
}

// resolveModeScope turns the positional interface argument into the explicit
// comma-separated list the server requires, enumerating every interface for
// "all" and expanding ranges otherwise. --port-id narrows or replaces it as in
// scopeIface.
func resolveModeScope(client gpb.GNMIClient, timeout time.Duration, arg string) (string, error) {
	if common.portIDs != "" {
		return scopeIface(arg)
	}
	if !strings.EqualFold(arg, "all") {
		return expandIfaces(arg)
	}
	states, err := getLinkStates(client, timeout, filter{})
	if err != nil {
		return "", err
	}
	names := make([]string, 0, len(states))
	for _, s := range states {
		names = append(names, s.Interface)
	}
	if len(names) == 0 {
		return "", fmt.Errorf("no interfaces found")
	}
	return strings.Join(names, ","), nil
}

// firmwareRow is one firmware reading identified by (interface, target, module).
type firmwareRow struct {
	Interface      string `json:"name"`
	Target         string `json:"target"`
	Module         int    `json:"module"`
	Mode           string `json:"operation_mode,omitempty"`
	PartNumber     string `json:"part_number,omitempty"`
	Serial         string `json:"serial,omitempty"`
	StatusFlags    int    `json:"status_flags"`
	ImageA         string `json:"image_a,omitempty"`
	ImageB         string `json:"image_b,omitempty"`
	ImageBoot      string `json:"image_boot,omitempty"`
	Operational    string `json:"operational,omitempty"`
	Administrative string `json:"administrative,omitempty"`
	// Uncommitted: the module runs an image it will not boot next.
	Uncommitted bool `json:"uncommitted,omitempty"`
}

// newFirmwareCmd builds "firmware": the per-module firmware image view (image
// A/B and boot revisions plus which image is running/committed), read by the
// module's worker when it first sees a module, when a far end comes back, and
// on demand ("firmware read").
func newFirmwareCmd() *cobra.Command {
	view := &firmwareView{}
	cmd := &cobra.Command{
		Use:   "firmware [interface|all]",
		Short: "show module firmware image revisions",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			iface, err := ifaceArg(args)
			if err != nil {
				return err
			}
			client, conn := dial()
			defer conn.Close()
			return view.show(client, iface, common.asJSON)
		},
	}
	view.bind(cmd.Flags())
	cmd.AddCommand(newRoutineRunCmd("firmware", "read",
		"re-read firmware on the selected interfaces now, local and far ends (nothing is changed on the module) and show the result",
		&firmwareView{}))
	addFirmwareActions(cmd)
	return cmd
}

// firmwareView is the filter flag set of "firmware [interface]", shared with
// "firmware read".
type firmwareView struct {
	scope  linkScope
	module moduleFlag
}

func (v *firmwareView) bind(f *pflag.FlagSet) {
	v.module.bind(f, "filter")
	v.scope.bindTarget(f, "filter")
}

func (v *firmwareView) rows(client gpb.GNMIClient, iface string) ([]firmwareRow, error) {
	target, _, err := v.scope.resolve()
	if err != nil {
		return nil, err
	}
	f := filter{iface: iface, module: v.module.ptr(), dport: -1, target: target, eventID: -1}
	notifs, err := fetchKind(client, "firmware", f)
	if err != nil {
		return nil, err
	}
	return filterFirmware(firmwareFromNotifications(notifs), f), nil
}

func (v *firmwareView) fetch(client gpb.GNMIClient, iface string) (any, error) {
	rows, err := v.rows(client, iface)
	if rows == nil {
		rows = []firmwareRow{}
	}
	return rows, err
}

func (v *firmwareView) show(client gpb.GNMIClient, iface string, asJSON bool) error {
	rows, err := v.rows(client, iface)
	if err != nil {
		return err
	}
	renderFirmware(rows, asJSON)
	return nil
}

// firmwareFromNotifications extracts firmware readings (notifications whose
// prefix contains a "firmware" element), ignoring telemetry and event-log
// notifications.
func firmwareFromNotifications(notifs []*gpb.Notification) []firmwareRow {
	var rows []firmwareRow
	for _, n := range notifs {
		if !isFirmwareNotification(n) {
			continue
		}
		var r firmwareRow
		for _, e := range n.GetPrefix().GetElem() {
			switch e.Name {
			case "interface":
				r.Interface = e.Key["name"]
			case "target":
				r.Target = e.Key["target"]
			case "module":
				r.Module = atoi(e.Key["module"])
			}
		}
		for _, u := range n.GetUpdate() {
			elem := u.GetPath().GetElem()
			if len(elem) == 0 {
				continue
			}
			val := decodeValue(u.GetVal())
			switch elem[len(elem)-1].Name {
			case "operation-mode":
				r.Mode, _ = val.(string)
			case "part-number":
				r.PartNumber, _ = val.(string)
			case "serial":
				r.Serial, _ = val.(string)
			case "status-flags":
				r.StatusFlags = int(toInt64(val))
			case "image-a":
				r.ImageA, _ = val.(string)
			case "image-b":
				r.ImageB, _ = val.(string)
			case "image-boot":
				r.ImageBoot, _ = val.(string)
			case "operational":
				r.Operational, _ = val.(string)
			case "administrative":
				r.Administrative, _ = val.(string)
			case "uncommitted":
				r.Uncommitted, _ = val.(bool)
			}
		}
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.Interface != b.Interface {
			return lessInterface(a.Interface, b.Interface)
		}
		if a.Target != b.Target {
			return a.Target < b.Target
		}
		return a.Module < b.Module
	})
	return rows
}

// filterFirmware narrows firmware rows by the interface/target/module scope.
func filterFirmware(in []firmwareRow, f filter) []firmwareRow {
	out := make([]firmwareRow, 0, len(in))
	for _, r := range in {
		if !f.matchesIface(r.Interface) {
			continue
		}
		if !f.matchesModule(r.Module) {
			continue
		}
		if f.target != "" && r.Target != f.target {
			continue
		}
		out = append(out, r)
	}
	return out
}

func renderFirmware(rows []firmwareRow, asJSON bool) {
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if rows == nil {
			rows = []firmwareRow{}
		}
		_ = enc.Encode(rows)
		return
	}
	if len(rows) == 0 {
		fmt.Println("(no firmware captured yet)")
		return
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "INTERFACE\tTARGET\tMOD\tPART\tSERIAL\tIMAGE-A\tIMAGE-B\tBOOT\tRUNNING\tCOMMITTED\tNOTE")
	for _, r := range rows {
		note := ""
		if r.Uncommitted {
			note = "uncommitted: commit before the next update or run"
		}
		fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			r.Interface, r.Target, r.Module, dashCell(r.PartNumber), dashCell(r.Serial),
			dashCell(r.ImageA), dashCell(r.ImageB), dashCell(r.ImageBoot),
			dashCell(strings.ToUpper(r.Operational)), dashCell(strings.ToUpper(r.Administrative)), note)
	}
	_ = w.Flush()
}

// dashCell renders an empty string as "-" for table cells.
func dashCell(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// newInventoryCmd builds "inventory": the per-interface physical module identity
// view (form factor, vendor, part, serial, media), without the activity columns
// shown by `state`.
func newInventoryCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "inventory [interface|all]",
		Short: "show per-interface module identity (form, vendor, part, serial, media)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			iface, err := ifaceArg(args)
			if err != nil {
				return err
			}
			client, conn := dial()
			defer conn.Close()
			states, err := getLinkStates(client, common.timeout, filter{iface: iface})
			if err != nil {
				return fmt.Errorf("get link state: %w", err)
			}
			renderInventory(states, common.asJSON)
			return nil
		},
	}
	return cmd
}

// doSetMode issues a gNMI Set writing the operation_mode string for an
// interface (or comma-separated list) via the .../interface[name]/operation-mode
// path, returning the job id and interface count the server started.
func doSetMode(client gpb.GNMIClient, timeout time.Duration, iface, mode string) (int64, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	path := &gpb.Path{Origin: "credo", Elem: []*gpb.PathElem{
		{Name: "interfaces"},
		{Name: "interface", Key: map[string]string{"name": iface}},
		{Name: "operation-mode"},
	}}
	resp, err := client.Set(ctx, &gpb.SetRequest{
		Update: []*gpb.Update{{
			Path: path,
			Val:  &gpb.TypedValue{Value: &gpb.TypedValue_StringVal{StringVal: mode}},
		}},
	})
	if err != nil {
		return 0, 0, err
	}
	id, n := setRespJob(resp)
	return id, n, nil
}

// jobRow is one job as shown in the job view, decoded from a jobs Get.
type jobRow struct {
	ID         int64  `json:"id"`
	Kind       string `json:"kind"`
	Scope      string `json:"scope"`
	State      string `json:"state"`
	Disruptive bool   `json:"disruptive"` // may take links down or change how modules run
	// Origin is who started the job: operator, or automatic (a managed
	// server's onboarding). "" from servers that predate the leaf.
	Origin    string `json:"origin,omitempty"`
	Total     int    `json:"total"`
	Active    int    `json:"active"`
	Succeeded int    `json:"succeeded"`
	Failed    int    `json:"failed"`
	Blocked   int    `json:"blocked"`
	Canceled  int    `json:"canceled"`
	Detail    string `json:"detail,omitempty"`
	Stdout    string `json:"stdout,omitempty"`
	Started   string `json:"started,omitempty"`
	Updated   string `json:"updated,omitempty"`
	// Interfaces is the per-interface breakdown. The server sends it only for a
	// single-job read (jobs --id), never for the job list.
	Interfaces []jobIfaceRow `json:"interfaces,omitempty"`
}

// jobIfaceRow is one interface's share of a job's results.
type jobIfaceRow struct {
	Interface  string `json:"interface"`
	Planned    int    `json:"planned"`
	Succeeded  int    `json:"succeeded"`
	Failed     int    `json:"failed"`
	Blocked    int    `json:"blocked"`
	Canceled   int    `json:"canceled"`
	LastReason string `json:"last_reason,omitempty"`
}

// problem reports whether the interface had any non-success outcome.
func (r jobIfaceRow) problem() bool {
	return r.Failed > 0 || r.Blocked > 0 || r.Canceled > 0
}

// links reports the total number of links the job touched across all results.
func (j jobRow) links() int {
	return j.Active + j.Succeeded + j.Failed + j.Blocked + j.Canceled
}

// done reports how many planned units have reached a terminal result.
func (j jobRow) done() int {
	return j.Succeeded + j.Failed + j.Blocked + j.Canceled
}

// newJobsCmd builds "jobs" (list/show) and its "cancel" subcommand.
func newJobsCmd() *cobra.Command {
	var (
		id         int64
		interfaces bool
	)
	cmd := &cobra.Command{
		Use:   "jobs",
		Short: "show operator jobs (active and recent)",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			if interfaces && id == 0 {
				return fmt.Errorf("--interfaces requires --id")
			}
			client, conn := dial()
			defer conn.Close()
			if id != 0 {
				job, err := getJob(client, common.timeout, id)
				if err != nil {
					return fmt.Errorf("get job: %w", err)
				}
				if job == nil {
					return fmt.Errorf("job #%d not found", id)
				}
				renderJob(*job, common.asJSON, interfaces)
				return nil
			}
			jobs, err := getJobs(client, common.timeout)
			if err != nil {
				return fmt.Errorf("get jobs: %w", err)
			}
			renderJobs(jobs, common.asJSON)
			return nil
		},
	}
	f := cmd.Flags()
	f.Int64Var(&id, "id", 0, "show a single job by id, including its stdout log (0 = all)")
	f.BoolVar(&interfaces, "interfaces", false, "with --id: show the job's per-interface results table")
	cmd.AddCommand(newJobsCancelCmd())
	return cmd
}

// newJobsCancelCmd builds "jobs cancel <id>".
func newJobsCancelCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cancel <id>",
		Short: "cancel a running job by id",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			id, err := strconv.ParseInt(args[0], 10, 64)
			if err != nil {
				return fmt.Errorf("invalid job id %q: %w", args[0], err)
			}
			client, conn := dial()
			defer conn.Close()
			if err := cancelJob(client, common.timeout, id); err != nil {
				return fmt.Errorf("cancel job: %w", err)
			}
			fmt.Printf("requested cancel of job #%d\n", id)
			// Cancellation lands at the job's next per-link boundary; follow it
			// through to its terminal (canceled) state so the operator sees it land.
			if err := streamJob(client, common.timeout, id, common.asJSON); err != nil {
				return fmt.Errorf("track job: %w", err)
			}
			return nil
		},
	}
	return cmd
}

// cancelJob issues a gNMI Set requesting cancellation of a running job via the
// jobs/job[id]/cancel path. The server rejects an unknown or finished job.
func cancelJob(client gpb.GNMIClient, timeout time.Duration, id int64) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	path := &gpb.Path{Origin: "credo", Elem: []*gpb.PathElem{
		{Name: "jobs"},
		{Name: "job", Key: map[string]string{"id": strconv.FormatInt(id, 10)}},
		{Name: "cancel"},
	}}
	_, err := client.Set(ctx, &gpb.SetRequest{
		Update: []*gpb.Update{{
			Path: path,
			Val:  &gpb.TypedValue{Value: &gpb.TypedValue_StringVal{StringVal: "cancel"}},
		}},
	})
	return err
}

// getJobs fetches and decodes the job view.
func getJobs(client gpb.GNMIClient, timeout time.Duration) ([]jobRow, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	resp, err := client.Get(ctx, &gpb.GetRequest{
		Encoding: gpb.Encoding_PROTO,
		Path:     []*gpb.Path{{Origin: "credo", Elem: []*gpb.PathElem{{Name: "jobs"}}}},
	})
	if err != nil {
		return nil, err
	}
	return parseJobs(resp.GetNotification()), nil
}

// getJob fetches a single job by id, returning nil when it is not found.
func getJob(client gpb.GNMIClient, timeout time.Duration, id int64) (*jobRow, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	resp, err := client.Get(ctx, &gpb.GetRequest{
		Encoding: gpb.Encoding_PROTO,
		Path: []*gpb.Path{{Origin: "credo", Elem: []*gpb.PathElem{
			{Name: "jobs"},
			{Name: "job", Key: map[string]string{"id": strconv.FormatInt(id, 10)}},
		}}},
	})
	if err != nil {
		return nil, err
	}
	jobs := parseJobs(resp.GetNotification())
	if len(jobs) == 0 {
		return nil, nil
	}
	return &jobs[0], nil
}

// parseJobs decodes job notifications into rows, most recently updated first.
func parseJobs(notifs []*gpb.Notification) []jobRow {
	var out []jobRow
	for _, n := range notifs {
		var j jobRow
		for _, e := range n.GetPrefix().GetElem() {
			if e.Name == "job" {
				j.ID, _ = strconv.ParseInt(e.Key["id"], 10, 64)
			}
		}
		ifaces := map[string]*jobIfaceRow{}
		for _, u := range n.GetUpdate() {
			v := u.GetVal()
			if name, ok := jobIfaceKey(u.GetPath()); ok {
				r := ifaces[name]
				if r == nil {
					r = &jobIfaceRow{Interface: name}
					ifaces[name] = r
				}
				setJobIfaceLeaf(r, leafName(u.GetPath()), v)
				continue
			}
			switch leafName(u.GetPath()) {
			case "kind":
				j.Kind = v.GetStringVal()
			case "scope":
				j.Scope = v.GetStringVal()
			case "state":
				j.State = v.GetStringVal()
			case "disruptive":
				j.Disruptive = v.GetBoolVal()
			case "origin":
				j.Origin = v.GetStringVal()
			case "total":
				j.Total = int(v.GetIntVal())
			case "active":
				j.Active = int(v.GetIntVal())
			case "succeeded":
				j.Succeeded = int(v.GetIntVal())
			case "failed":
				j.Failed = int(v.GetIntVal())
			case "blocked":
				j.Blocked = int(v.GetIntVal())
			case "canceled":
				j.Canceled = int(v.GetIntVal())
			case "detail":
				j.Detail = v.GetStringVal()
			case "stdout":
				j.Stdout = v.GetStringVal()
			case "started":
				j.Started = v.GetStringVal()
			case "updated":
				j.Updated = v.GetStringVal()
			}
		}
		for _, r := range ifaces {
			j.Interfaces = append(j.Interfaces, *r)
		}
		sort.Slice(j.Interfaces, func(a, b int) bool {
			return lessInterface(j.Interfaces[a].Interface, j.Interfaces[b].Interface)
		})
		out = append(out, j)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ID < out[j].ID
	})
	return out
}

// jobIfaceKey returns the interface name when p addresses a per-interface job
// result (interfaces/interface[name=...]/<leaf>).
func jobIfaceKey(p *gpb.Path) (string, bool) {
	for _, e := range p.GetElem() {
		if e.Name == "interface" {
			name, ok := e.Key["name"]
			return name, ok
		}
	}
	return "", false
}

func setJobIfaceLeaf(r *jobIfaceRow, leaf string, v *gpb.TypedValue) {
	switch leaf {
	case "planned":
		r.Planned = int(v.GetIntVal())
	case "succeeded":
		r.Succeeded = int(v.GetIntVal())
	case "failed":
		r.Failed = int(v.GetIntVal())
	case "blocked":
		r.Blocked = int(v.GetIntVal())
	case "canceled":
		r.Canceled = int(v.GetIntVal())
	case "last-reason":
		r.LastReason = v.GetStringVal()
	}
}

// renderJobs prints the job view table (or JSON).
func renderJobs(jobs []jobRow, asJSON bool) {
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if jobs == nil {
			jobs = []jobRow{}
		}
		_ = enc.Encode(jobs)
		return
	}
	if len(jobs) == 0 {
		fmt.Println("(no jobs yet — operator actions and the server's onboarding are recorded here)")
		return
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tKIND\tORIGIN\tSCOPE\tSTATE\tPROGRESS\tRESULTS\tSTARTED\tDURATION\tDETAIL")
	for _, j := range jobs {
		detail := j.Detail
		if detail == "" {
			detail = "-"
		}
		scope := wrapScope(j.Scope, scopeWidth)
		kind := j.Kind
		if j.Disruptive {
			kind += " (disruptive)"
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			j.ID, kind, jobOrigin(j), scope[0], j.State, jobProgress(j), jobResults(j),
			shortTime(j.Started), jobDuration(j), detail)
		// A long interface list continues on its own lines under SCOPE.
		for _, more := range scope[1:] {
			fmt.Fprintf(w, "\t\t\t%s\t\t\t\t\t\t\n", more)
		}
	}
	_ = w.Flush()
}

// jobOrigin is a job's ORIGIN cell: operator or automatic, "-" from a server
// that predates the leaf.
func jobOrigin(j jobRow) string {
	if j.Origin == "" {
		return "-"
	}
	return j.Origin
}

// scopeWidth is the widest a SCOPE cell grows before its interface list wraps.
const scopeWidth = 40

// wrapScope splits a comma-separated scope into lines of at most width
// characters, breaking only at commas (a single over-long item stays whole).
// It always returns at least one line.
func wrapScope(scope string, width int) []string {
	if len(scope) <= width || !strings.Contains(scope, ",") {
		return []string{scope}
	}
	var lines []string
	var cur strings.Builder
	for _, item := range strings.Split(scope, ",") {
		if cur.Len() > 0 && cur.Len()+1+len(item) > width {
			lines = append(lines, cur.String()+",")
			cur.Reset()
		}
		if cur.Len() > 0 {
			cur.WriteByte(',')
		}
		cur.WriteString(item)
	}
	return append(lines, cur.String())
}

// jobProgress renders how many planned units are done as done/total.
func jobProgress(j jobRow) string {
	if j.Total <= 0 {
		return fmt.Sprintf("%d/-", j.done())
	}
	return fmt.Sprintf("%d/%d", j.done(), j.Total)
}

// jobDuration reports how long a job took (finished) or has run so far.
func jobDuration(j jobRow) string {
	start, err := time.Parse(time.RFC3339Nano, j.Started)
	if err != nil {
		return "-"
	}
	end := time.Now()
	if jobTerminal(j.State) {
		if u, err := time.Parse(time.RFC3339Nano, j.Updated); err == nil {
			end = u
		}
	}
	d := end.Sub(start)
	if d < 0 {
		d = 0
	}
	return d.Round(time.Millisecond).String()
}

// jobResults renders a job's per-result counts as a compact summary.
func jobResults(j jobRow) string {
	s := fmt.Sprintf("%dok/%dfail/%dblk", j.Succeeded, j.Failed, j.Blocked)
	if j.Canceled > 0 {
		s += fmt.Sprintf("/%dcancel", j.Canceled)
	}
	return s
}

// scheduleRow is one collection schedule's runtime control state, decoded from a
// schedules Get.
type scheduleRow struct {
	Name     string `json:"name"`
	Interval string `json:"interval"`
	Enabled  bool   `json:"enabled"`
}

// newSchedulesCmd builds "schedules" (show) and its "enable"/"disable"
// subcommands.
func newSchedulesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "schedules",
		Short: "show and control the collector's periodic schedules",
		Long: "schedules — show and control the collector's periodic schedules\n\n" +
			"With no subcommand it prints every schedule (table by default, or --json).\n" +
			"Module identity and firmware are kept current by each module's worker on\n" +
			"its own, so there is no probe schedule. Enable or disable a schedule by\n" +
			"name:\n" +
			"  zfctl schedules enable  <name>\n" +
			"  zfctl schedules disable <name>",
		Args: cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			client, conn := dial()
			defer conn.Close()
			schedules, err := getSchedules(client, common.timeout)
			if err != nil {
				return fmt.Errorf("get schedules: %w", err)
			}
			renderSchedules(schedules, common.asJSON)
			return nil
		},
	}
	cmd.AddCommand(newScheduleSetCmd("enable", true), newScheduleSetCmd("disable", false))
	return cmd
}

// newScheduleSetCmd builds "schedules enable|disable <name>".
func newScheduleSetCmd(verb string, enabled bool) *cobra.Command {
	return &cobra.Command{
		Use:   verb + " <name>",
		Short: verb + " a collection schedule by name",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			name := args[0]
			client, conn := dial()
			defer conn.Close()
			if err := setSchedule(client, common.timeout, name, enabled); err != nil {
				return fmt.Errorf("%s schedule: %w", verb, err)
			}
			fmt.Printf("%sd schedule %q\n", verb, name)
			return nil
		},
	}
}

// getSchedules fetches and decodes the schedule view.
func getSchedules(client gpb.GNMIClient, timeout time.Duration) ([]scheduleRow, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	resp, err := client.Get(ctx, &gpb.GetRequest{
		Encoding: gpb.Encoding_PROTO,
		Path:     []*gpb.Path{{Origin: "credo", Elem: []*gpb.PathElem{{Name: "schedules"}}}},
	})
	if err != nil {
		return nil, err
	}
	return parseSchedules(resp.GetNotification()), nil
}

// parseSchedules decodes schedule notifications into rows, ordered by name.
func parseSchedules(notifs []*gpb.Notification) []scheduleRow {
	var out []scheduleRow
	for _, n := range notifs {
		var s scheduleRow
		for _, e := range n.GetPrefix().GetElem() {
			if e.Name == "schedule" {
				s.Name = e.Key["name"]
			}
		}
		for _, u := range n.GetUpdate() {
			v := u.GetVal()
			switch leafName(u.GetPath()) {
			case "name":
				s.Name = v.GetStringVal()
			case "interval":
				s.Interval = v.GetStringVal()
			case "enabled":
				s.Enabled = v.GetBoolVal()
			}
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// renderSchedules prints the schedule view table (or JSON).
func renderSchedules(schedules []scheduleRow, asJSON bool) {
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if schedules == nil {
			schedules = []scheduleRow{}
		}
		_ = enc.Encode(schedules)
		return
	}
	if len(schedules) == 0 {
		fmt.Println("(no schedules)")
		return
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tINTERVAL\tENABLED")
	for _, s := range schedules {
		fmt.Fprintf(w, "%s\t%s\t%t\n", s.Name, s.Interval, s.Enabled)
	}
	_ = w.Flush()
}

// setSchedule issues a gNMI Set enabling or disabling a schedule via the
// schedules/schedule[name]/enabled path. The server rejects an unknown name.
func setSchedule(client gpb.GNMIClient, timeout time.Duration, name string, enabled bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	path := &gpb.Path{Origin: "credo", Elem: []*gpb.PathElem{
		{Name: "schedules"},
		{Name: "schedule", Key: map[string]string{"name": name}},
		{Name: "enabled"},
	}}
	_, err := client.Set(ctx, &gpb.SetRequest{
		Update: []*gpb.Update{{
			Path: path,
			Val:  &gpb.TypedValue{Value: &gpb.TypedValue_BoolVal{BoolVal: enabled}},
		}},
	})
	return err
}

// renderJob prints a single job's detail and its stdout log (or JSON). With
// showIfaces it adds the per-interface results table; otherwise it summarizes
// the interfaces that had problems on one line.
func renderJob(j jobRow, asJSON, showIfaces bool) {
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(j)
		return
	}
	fmt.Printf("job #%d  %s  origin=%s  scope=%s\n", j.ID, j.Kind, jobOrigin(j), strings.Join(wrapScope(j.Scope, 80), "\n  "))
	fmt.Printf("state=%s  progress=%s  links=%d (active %d, ok %d, failed %d, blocked %d, canceled %d)\n",
		j.State, jobProgress(j), j.links(), j.Active, j.Succeeded, j.Failed, j.Blocked, j.Canceled)
	if j.Detail != "" {
		fmt.Printf("detail: %s\n", j.Detail)
	}
	fmt.Printf("started=%s  updated=%s  duration=%s\n", shortTime(j.Started), shortTime(j.Updated), jobDuration(j))
	if showIfaces {
		renderJobInterfaces(j.Interfaces)
	} else if s := jobProblemSummary(j.Interfaces); s != "" {
		fmt.Printf("interfaces with problems: %s (see --interfaces)\n", s)
	}
	if lines := stdoutLines(j.Stdout); len(lines) > 0 {
		fmt.Println("stdout:")
		for _, line := range lines {
			fmt.Printf("  %s\n", line)
		}
	}
}

// renderJobInterfaces prints the per-interface results table.
func renderJobInterfaces(rows []jobIfaceRow) {
	if len(rows) == 0 {
		fmt.Println("interfaces: none recorded")
		return
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "INTERFACE\tPLANNED\tOK\tFAILED\tBLOCKED\tCANCELED\tLAST REASON")
	for _, r := range rows {
		reason := r.LastReason
		if reason == "" {
			reason = "-"
		}
		fmt.Fprintf(w, "%s\t%d\t%d\t%d\t%d\t%d\t%s\n",
			r.Interface, r.Planned, r.Succeeded, r.Failed, r.Blocked, r.Canceled, reason)
	}
	_ = w.Flush()
}

// jobProblemSummary lists each interface with a non-success outcome, e.g.
// "swp4 (failed 2), swp7 (blocked 8)", or "" when there are none.
func jobProblemSummary(rows []jobIfaceRow) string {
	var parts []string
	for _, r := range rows {
		if !r.problem() {
			continue
		}
		var bits []string
		for _, b := range []struct {
			name string
			n    int
		}{{"failed", r.Failed}, {"blocked", r.Blocked}, {"canceled", r.Canceled}} {
			if b.n > 0 {
				bits = append(bits, fmt.Sprintf("%s %d", b.name, b.n))
			}
		}
		parts = append(parts, fmt.Sprintf("%s (%s)", r.Interface, strings.Join(bits, ", ")))
	}
	return strings.Join(parts, ", ")
}

// shortTime renders an RFC3339 timestamp as HH:MM:SS, falling back to the raw
// string when it cannot be parsed.
func shortTime(s string) string {
	if s == "" {
		return "-"
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.Local().Format("15:04:05")
	}
	return s
}

// renderLinks prints the per-link state table (or JSON).
func renderLinks(states []linkState, asJSON bool) {
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if states == nil {
			states = []linkState{}
		}
		_ = enc.Encode(states)
		return
	}
	if len(states) == 0 {
		fmt.Println("(no interfaces known yet — the collector lists them as it starts)")
		return
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "INTERFACE\tPORT\tMODE\tMODULE\tONBOARD\tSTATE\tOPERATION\tAT")
	for _, l := range states {
		op := l.Operation
		if op == "" {
			op = "-"
		}
		mode := l.Mode
		if mode == "" {
			mode = "-"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			l.Interface, portColumn(l), mode, moduleColumn(l), onboardColumn(l), l.State, op, linkPosition(l))
	}
	_ = w.Flush()
}

// onboardColumn is an interface's ONBOARD cell: its onboarding state, with the
// reason for a failed or skipped one; "-" when the server is not managed or
// has not seen a ready module there.
func onboardColumn(l linkState) string {
	o := l.Onboarding
	if o == nil || o.State == "" {
		return "-"
	}
	if o.Reason != "" && (o.State == "failed" || o.State == "skipped") {
		return o.State + " (" + o.Reason + ")"
	}
	return o.State
}

// renderInventory prints the per-interface physical module identity table (or
// JSON): form factor, vendor, part, serial and media interface (speed/reach). It
// omits the operational activity columns that `state` shows.
func renderInventory(states []linkState, asJSON bool) {
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if states == nil {
			states = []linkState{}
		}
		_ = enc.Encode(states)
		return
	}
	if len(states) == 0 {
		fmt.Println("(no interfaces known yet — the collector lists them as it starts)")
		return
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "INTERFACE\tPORT\tFORM\tVENDOR\tPART\tSERIAL\tMEDIA\tREMOTES\tTELEMETRY")
	for _, l := range states {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			l.Interface, portColumn(l), inventoryForm(l), dash(l.Vendor), dash(l.Part), dash(l.Serial), dash(l.Media),
			inventoryRemotes(l), inventoryTelemetry(l))
	}
	_ = w.Flush()
}

// portColumn renders the PORT cell: the interface's port_id, or "-" from a
// server that does not report one.
func portColumn(l linkState) string {
	if l.PortID == nil {
		return "-"
	}
	return strconv.Itoa(*l.PortID)
}

// inventoryTelemetry renders the telemetry-version cell: the version the server
// names ("0.9", "1.0", or "unknown (N)" for one it has no dialect for), and "-"
// when unknown or not a ZeroFlap module.
func inventoryTelemetry(l linkState) string {
	if l.TelemetryVer == nil {
		return "-"
	}
	return *l.TelemetryVer
}

// inventoryRemotes renders the far-end fan-out cell: the number of remote modules
// the cable reaches, shown as a "BO 1-N" breakout descriptor when the cable fans
// out to several far ends. "-" when unknown or not a ZeroFlap module.
func inventoryRemotes(l linkState) string {
	if l.Remotes <= 0 {
		return "-"
	}
	if l.Remotes > 1 {
		return fmt.Sprintf("BO 1-%d", l.Remotes)
	}
	return "1"
}

// inventoryForm renders the form-factor cell: the form factor for a present
// module, "absent" for an empty cage, or "-" before the first probe has run.
func inventoryForm(l linkState) string {
	if l.Present == nil {
		return "-"
	}
	if !*l.Present {
		return "absent"
	}
	return dash(l.Form)
}

// dash returns s, or "-" when s is empty, for table cells.
func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// moduleColumn renders the probed physical module characterization for the panel:
// the power state for a ZeroFlap module or the vendor for a non-Credo module, or "-"
// before the first probe has run.
func moduleColumn(l linkState) string {
	if l.Present == nil {
		return "-" // not probed yet
	}
	if !*l.Present {
		return "absent"
	}
	if l.Credo != nil && !*l.Credo {
		if l.Vendor != "" {
			return "non-credo " + l.Vendor
		}
		return "non-credo"
	}
	state := l.Module
	if state == "" {
		state = "present"
	}
	if l.FaultCause != nil {
		if *l.FaultCause == faultCauseAutoShutdown {
			return state + " (auto-shutdown)"
		}
		return fmt.Sprintf("%s (cause 0x%02x)", state, *l.FaultCause)
	}
	return state
}

// linkPosition renders where a busy interface's operation currently is, or "-"
// when there is no current position.
func linkPosition(l linkState) string {
	if l.Dport < 0 && l.Target == "" && l.Side == "" {
		return "-"
	}
	parts := make([]string, 0, 3)
	if l.Dport >= 0 {
		parts = append(parts, fmt.Sprintf("dport%d", l.Dport))
	}
	if l.Target != "" {
		parts = append(parts, l.Target)
	}
	if l.Side != "" {
		parts = append(parts, l.Side)
	}
	return strings.Join(parts, " ")
}

// isEventNotification reports whether a notification carries an event-log entry
// (its prefix contains an "event-log" element) rather than telemetry.
func isEventNotification(n *gpb.Notification) bool {
	for _, e := range n.GetPrefix().GetElem() {
		if e.Name == "event-log" {
			return true
		}
	}
	return false
}

// isFirmwareNotification reports whether a notification carries a firmware
// reading (its prefix contains a "firmware" element) rather than telemetry.
func isFirmwareNotification(n *gpb.Notification) bool {
	for _, e := range n.GetPrefix().GetElem() {
		if e.Name == "firmware" {
			return true
		}
	}
	return false
}

func decodeValue(v *gpb.TypedValue) interface{} {
	switch t := v.GetValue().(type) {
	case *gpb.TypedValue_IntVal:
		return t.IntVal
	case *gpb.TypedValue_UintVal:
		return t.UintVal
	case *gpb.TypedValue_BoolVal:
		return t.BoolVal
	case *gpb.TypedValue_StringVal:
		return t.StringVal
	case *gpb.TypedValue_DoubleVal:
		return t.DoubleVal
	default:
		return nil
	}
}

func denseInts(m map[int]int64) []int64 {
	if len(m) == 0 {
		return nil
	}
	max := -1
	for i := range m {
		if i > max {
			max = i
		}
	}
	out := make([]int64, max+1)
	for i, v := range m {
		out[i] = v
	}
	return out
}

func link(v interface{}) string {
	if b, ok := v.(bool); ok {
		if b {
			return "up"
		}
		return "down"
	}
	return "-"
}

func num(v interface{}) string {
	switch n := v.(type) {
	case nil:
		return "-"
	case int64:
		return strconv.FormatInt(n, 10)
	case uint64:
		return strconv.FormatUint(n, 10)
	case float64:
		return strconv.FormatFloat(n, 'f', 2, 64)
	case bool:
		return strconv.FormatBool(n)
	case string:
		return n
	default:
		return fmt.Sprint(n)
	}
}

func sci(v interface{}) string {
	if f, ok := v.(float64); ok {
		return strconv.FormatFloat(f, 'e', 2, 64)
	}
	return num(v)
}

func toInt64(v interface{}) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case uint64:
		return int64(n)
	case float64:
		return int64(n)
	default:
		return 0
	}
}

// tsFmt renders a collection time as RFC3339 UTC, or "-" when unset.
func tsFmt(v interface{}) string {
	t, ok := v.(time.Time)
	if !ok || t.IsZero() {
		return "-"
	}
	return t.UTC().Format("2006-01-02T15:04:05Z")
}

// ageFmt renders how long ago a collection time was, e.g. "4s" or "2m10s".
func ageFmt(v interface{}) string {
	t, ok := v.(time.Time)
	if !ok || t.IsZero() {
		return "-"
	}
	return time.Since(t).Truncate(time.Second).String()
}

// upFmt renders link-up-time seconds as up to three 2-digit units starting at
// the highest non-zero one, e.g. 01d02h49m, 02h02m30s, 02m30s.
func upFmt(v interface{}) string {
	secs := toInt64(v)
	if v == nil || secs <= 0 {
		return "-"
	}
	d := time.Duration(secs) * time.Second
	units := []struct {
		val    int
		suffix byte
	}{
		{int(d / (24 * time.Hour)), 'd'},
		{int(d % (24 * time.Hour) / time.Hour), 'h'},
		{int(d % time.Hour / time.Minute), 'm'},
		{int(d % time.Minute / time.Second), 's'},
	}
	start := 0
	for start < len(units)-1 && units[start].val == 0 {
		start++
	}
	end := start + 3
	if end > len(units) {
		end = len(units)
	}
	var b strings.Builder
	for _, u := range units[start:end] {
		fmt.Fprintf(&b, "%02d%c", u.val, u.suffix)
	}
	return b.String()
}

// fecFmt renders a FEC bin count, leaving bins past the populated range blank.
func fecFmt(v interface{}) string {
	if v == nil {
		return ""
	}
	return num(v)
}

// flagBit maps a status-register bit to its short display code.
type flagBit struct {
	mask int64
	code string
}

// Bit layouts (registers 162/163/164), bit 0 up, match the collector's flag
// decode, so a code here names the same bit as the daemon's leaf. Codes:
// T/V = temp/vcc, TX/RX = optical tx/rx; HA/LA = high/low alarm, HW/LW =
// high/low warning.
var (
	moduleFlagBits = []flagBit{
		{0x01, "THA"}, {0x02, "TLA"}, {0x04, "THW"}, {0x08, "TLW"},
		{0x10, "VHA"}, {0x20, "VLA"}, {0x40, "VHW"}, {0x80, "VLW"},
	}
	opticalPowerFlagBits = []flagBit{
		{0x01, "TXHA"}, {0x02, "TXLA"}, {0x04, "TXHW"}, {0x08, "TXLW"},
		{0x10, "RXHA"}, {0x20, "RXLA"}, {0x40, "RXHW"}, {0x80, "RXLW"},
	}
	laserBiasFlagBits = []flagBit{
		{0x01, "HA"}, {0x02, "LA"}, {0x04, "HW"}, {0x08, "LW"},
	}
)

// flagFmt decodes a status-register value into comma-separated codes; "-" when
// absent, "ok" when clear, "0x.." when unknown bits are set.
func flagFmt(v interface{}, bits []flagBit) string {
	if v == nil {
		return "-"
	}
	n := toInt64(v)
	if n == 0 {
		return "ok"
	}
	var codes []string
	for _, b := range bits {
		if n&b.mask != 0 {
			codes = append(codes, b.code)
		}
	}
	if len(codes) == 0 {
		return fmt.Sprintf("0x%x", n)
	}
	return strings.Join(codes, ",")
}

func modFlagFmt(v interface{}) string  { return flagFmt(v, moduleFlagBits) }
func optFlagFmt(v interface{}) string  { return flagFmt(v, opticalPowerFlagBits) }
func biasFlagFmt(v interface{}) string { return flagFmt(v, laserBiasFlagBits) }

// eyeFmt joins eye-height openings, each space-padded to 3 wide so they align.
func eyeFmt(v interface{}) string {
	xs, ok := v.([]int64)
	if !ok || len(xs) == 0 {
		return "-"
	}
	parts := make([]string, len(xs))
	for i, x := range xs {
		parts[i] = fmt.Sprintf("%3d", x)
	}
	return strings.Join(parts, "/")
}

// strFmt renders a value as text, showing "-" for nil/empty.
func strFmt(v interface{}) string {
	if v == nil {
		return "-"
	}
	s := strings.TrimSpace(fmt.Sprint(v))
	if s == "" {
		return "-"
	}
	return s
}

// toFloat coerces a metric value to float64 for numeric sorting.
func toFloat(v interface{}) float64 {
	switch n := v.(type) {
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case uint64:
		return float64(n)
	case float64:
		return n
	case time.Time:
		if n.IsZero() {
			return 0
		}
		return float64(n.UnixNano())
	case bool:
		if n {
			return 1
		}
	}
	return 0
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func fatalf(format string, args ...interface{}) {
	slog.Error(fmt.Sprintf(format, args...))
	os.Exit(1)
}
