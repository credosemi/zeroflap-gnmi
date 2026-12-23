package main

// zfctl esd: the module's ESD (electrostatic discharge) self-check. Each
// interface's local module queries the ESD status its DSP detected (about 2 s)
// and reports a status byte and a result code for each host and media lane.
// The check restarts the link, so zf-gnmi runs it only on an interface in
// debug. One gNMI Get on interface[name]/esd-diagnostic per interface; several
// interfaces run at once.
//
// The restart takes the host input away while the check runs, so a module on
// a working link reports input-signal-err on its host lanes and a fail status.
// zfctl therefore judges the lanes, not the status byte: a module passes when
// every media lane reports success and every host lane success or
// input-signal-err (hostLaneOK, mediaLaneOK).

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/spf13/cobra"
	"google.golang.org/grpc/status"

	"github.com/credosemi/zf-gnmi/internal/model"
)

// esdParallel bounds how many ESD checks zfctl asks for at once. The server
// serializes each module's own work and bounds bus use itself; this only keeps
// a run over a full switch from opening dozens of RPCs.
const esdParallel = 8

// Lane result codes the pass rule uses.
const (
	esdLaneSuccess     = 0x01
	esdLaneInputSignal = 0x10 // expected on host lanes: the check restarts the link
)

// hostLaneOK and mediaLaneOK are the pass rule per lane.
func hostLaneOK(code int) bool  { return code == esdLaneSuccess || code == esdLaneInputSignal }
func mediaLaneOK(code int) bool { return code == esdLaneSuccess }

// esdLaneCodes names a lane's result code (Credo telemetry 0.9 and 1.0; VDD
// and PLL timeout are 1.0 only).
var esdLaneCodes = map[byte]string{
	0x00: "uninit",
	0x01: "success",
	0x02: "vdd-err",
	0x04: "vss-err",
	0x08: "chk-err",
	0x10: "input-signal-err",
	0x20: "pll-err",
	0x40: "pll-timeout",
}

// esdLane is one lane's result.
type esdLane struct {
	Lane   int    `json:"lane"`
	Code   int    `json:"code"`
	Result string `json:"result"`
	// DSP is the lane's DSP slice and lane (1.0 only): slice in the top 3 bits,
	// lane in the low 5, 0xff unused.
	DSP *int `json:"dsp,omitempty"`
}

// esdResult is one interface's ESD check. Pass is zfctl's verdict from the
// lanes; Status is the module's own status byte (1 pass, 0 fail), shown as it
// came but not used for the verdict.
type esdResult struct {
	Interface        string    `json:"interface"`
	TelemetryVersion string    `json:"telemetry_version,omitempty"`
	Pass             *bool     `json:"pass,omitempty"`
	Status           *int      `json:"status,omitempty"`
	Host             []esdLane `json:"host,omitempty"`
	Media            []esdLane `json:"media,omitempty"`
	Error            string    `json:"error,omitempty"`
}

// ok reports a check that ran and passed.
func (r esdResult) ok() bool {
	return r.Error == "" && r.Pass != nil && *r.Pass
}

func newESDCmd() *cobra.Command {
	var lanes bool
	cmd := &cobra.Command{
		Use:   "esd <interface|all>",
		Short: "run the modules' ESD self-check and show the result per lane",
		Long: "Runs the ESD (electrostatic discharge) self-check on each interface's local module: the module\n" +
			"queries the ESD status its DSP detected (about 2 s) and reports a result code for each host and media\n" +
			"lane. A module passes when every media lane reports success and every host lane success or\n" +
			"input-signal-err (expected: the check restarts the link, which drops for some seconds). It runs only\n" +
			"on interfaces in debug mode (zfctl state set-mode <ifs> debug). \"all\" checks every interface in debug\n" +
			"with a ready Credo module. Exits non-zero when any module fails the check or can't run it.",
		Args: ifaceArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, conn := dial()
			defer conn.Close()
			ifaces, err := resolveESDIfaces(client, firstArg(args))
			if err != nil {
				return fmt.Errorf("esd: %w", err)
			}
			results := runESD(client, actionTimeout(cmd), ifaces)
			if common.asJSON {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				if err := enc.Encode(results); err != nil {
					return err
				}
			} else if lanes {
				renderESDLanes(results)
			} else {
				renderESD(results)
			}
			var bad int
			for _, r := range results {
				if !r.ok() {
					bad++
				}
			}
			if bad > 0 {
				return fmt.Errorf("%d of %d interfaces did not pass the ESD check", bad, len(results))
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&lanes, "lanes", "l", false, "show every lane's result code (and DSP slice/lane on 1.0)")
	return cmd
}

// resolveESDIfaces expands the interface argument (and --port-id) to names.
// "all" is every interface esdApplies to; an interface the check can't run on
// would only add a row of errors.
func resolveESDIfaces(client gpb.GNMIClient, arg string) ([]string, error) {
	names, err := scopeIface(arg)
	if err != nil {
		return nil, err
	}
	if names != "" {
		return splitList(names), nil
	}
	states, err := getLinkStates(client, common.timeout, filter{})
	if err != nil {
		return nil, fmt.Errorf("get link state: %w", err)
	}
	var out []string
	for _, s := range states {
		if esdApplies(s) {
			out = append(out, s.Interface)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no interface in debug mode has a ready Credo module (the check restarts the link, so it runs only in debug)")
	}
	return out, nil
}

// esdApplies reports whether "all" includes an interface: a present, ready
// Credo module on an interface in debug, the only mode the server runs the
// check in (it restarts the link).
func esdApplies(l linkState) bool {
	return l.Mode == "debug" && l.Present != nil && *l.Present && l.Credo != nil && *l.Credo && l.Module == "ready"
}

// runESD checks each interface, esdParallel at a time, and returns the results
// in the order asked.
func runESD(client gpb.GNMIClient, timeout time.Duration, ifaces []string) []esdResult {
	results := make([]esdResult, len(ifaces))
	sem := make(chan struct{}, esdParallel)
	var wg sync.WaitGroup
	for i, iface := range ifaces {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[i] = getESD(client, timeout, iface)
		}()
	}
	wg.Wait()
	return results
}

// getESD runs one interface's check through a Get on
// interfaces/interface[name]/esd-diagnostic.
func getESD(client gpb.GNMIClient, timeout time.Duration, iface string) esdResult {
	res := esdResult{Interface: iface}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	resp, err := client.Get(ctx, &gpb.GetRequest{
		Encoding: gpb.Encoding_PROTO,
		Path: []*gpb.Path{{Origin: "credo", Elem: []*gpb.PathElem{
			{Name: "interfaces"},
			{Name: "interface", Key: map[string]string{"name": iface}},
			{Name: "esd-diagnostic"},
		}}},
	})
	if err != nil {
		res.Error = grpcMessage(err)
		return res
	}
	if err := res.decode(resp.GetNotification()); err != nil {
		res.Error = err.Error()
	}
	return res
}

// decode fills r from the esd-diagnostic notification's leaves.
func (r *esdResult) decode(notifs []*gpb.Notification) error {
	var host, media, hostRx, mediaRx []byte
	seen := false
	for _, n := range notifs {
		for _, u := range n.GetUpdate() {
			elems := u.GetPath().GetElem()
			if len(elems) == 0 {
				continue
			}
			seen = true
			v := u.GetVal()
			switch elems[len(elems)-1].GetName() {
			case "telemetry-version":
				r.TelemetryVersion = v.GetStringVal()
				if r.TelemetryVersion == "" { // an older server sends the raw register value
					r.TelemetryVersion = model.TelemetryVersionName(int(v.GetIntVal()))
				}
			case "status":
				st := int(v.GetIntVal())
				r.Status = &st
			case "host", "media", "host-rx", "media-rx":
				b, err := hex.DecodeString(v.GetStringVal())
				if err != nil {
					return fmt.Errorf("bad %s value %q", elems[len(elems)-1].GetName(), v.GetStringVal())
				}
				switch elems[len(elems)-1].GetName() {
				case "host":
					host = b
				case "media":
					media = b
				case "host-rx":
					hostRx = b
				default:
					mediaRx = b
				}
			}
		}
	}
	if !seen || r.Status == nil {
		return fmt.Errorf("the server returned no ESD result")
	}
	r.Host, r.Media = esdLanes(host, hostRx), esdLanes(media, mediaRx)
	pass := len(r.Host) > 0 && len(r.Media) > 0 &&
		len(failedLanes(r.Host, hostLaneOK)) == 0 && len(failedLanes(r.Media, mediaLaneOK)) == 0
	r.Pass = &pass
	return nil
}

// esdLanes pairs each lane's result code with its DSP slice/lane, if known.
func esdLanes(codes, dsp []byte) []esdLane {
	out := make([]esdLane, len(codes))
	for i, c := range codes {
		out[i] = esdLane{Lane: i, Code: int(c), Result: esdCodeName(c)}
		if i < len(dsp) {
			d := int(dsp[i])
			out[i].DSP = &d
		}
	}
	return out
}

// grpcMessage is a gRPC error's message without the "rpc error: code = …"
// wrapping, for a table cell.
func grpcMessage(err error) string {
	if s, ok := status.FromError(err); ok {
		return s.Message()
	}
	return err.Error()
}

func esdCodeName(c byte) string {
	if s, ok := esdLaneCodes[c]; ok {
		return s
	}
	return fmt.Sprintf("0x%02x", c)
}

// failedLanes lists the lanes whose code laneOK rejects.
func failedLanes(lanes []esdLane, laneOK func(int) bool) []esdLane {
	var out []esdLane
	for _, l := range lanes {
		if !laneOK(l.Code) {
			out = append(out, l)
		}
	}
	return out
}

// laneSummary is "ok", or each lane laneOK rejects as lane:result.
func laneSummary(lanes []esdLane, laneOK func(int) bool) string {
	if len(lanes) == 0 {
		return "-"
	}
	bad := failedLanes(lanes, laneOK)
	if len(bad) == 0 {
		return "ok"
	}
	parts := make([]string, len(bad))
	for i, l := range bad {
		parts[i] = fmt.Sprintf("%d:%s", l.Lane, l.Result)
	}
	return strings.Join(parts, " ")
}

// verdict is the RESULT column: pass, fail, or error.
func (r esdResult) verdict() string {
	switch {
	case r.Error != "":
		return "error"
	case r.ok():
		return "pass"
	default:
		return "FAIL"
	}
}

func renderESD(results []esdResult) {
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "INTERFACE\tTELEMETRY\tRESULT\tMODULE STATUS\tHOST LANES\tMEDIA LANES\tNOTE")
	for _, r := range results {
		tlm, st := "-", "-"
		if r.TelemetryVersion != "" {
			tlm = r.TelemetryVersion
		}
		if r.Status != nil {
			st = fmt.Sprintf("0x%02x", *r.Status)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.Interface, tlm, r.verdict(), st,
			laneSummary(r.Host, hostLaneOK), laneSummary(r.Media, mediaLaneOK), r.Error)
	}
	tw.Flush()
}

func renderESDLanes(results []esdResult) {
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "INTERFACE\tSIDE\tLANE\tCODE\tRESULT\tDSP")
	for _, r := range results {
		if r.Error != "" {
			fmt.Fprintf(tw, "%s\t-\t-\t-\terror: %s\t-\n", r.Interface, r.Error)
			continue
		}
		for _, side := range []struct {
			name  string
			lanes []esdLane
		}{{"host", r.Host}, {"media", r.Media}} {
			for _, l := range side.lanes {
				dsp := "-"
				if l.DSP != nil {
					dsp = fmt.Sprintf("0x%02x", *l.DSP)
				}
				fmt.Fprintf(tw, "%s\t%s\t%d\t0x%02x\t%s\t%s\n", r.Interface, side.name, l.Lane, l.Code, l.Result, dsp)
			}
		}
	}
	tw.Flush()
}
