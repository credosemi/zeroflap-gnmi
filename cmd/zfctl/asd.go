package main

// zfctl asd: the modules' auto-shutdown (ASD) setting. zf-gnmi keeps a
// desired value per interface and re-applies it to the local module when it
// sees the module become ready and on the auto-shutdown schedule, since a
// module forgets it on every reset. These commands set the desired value and show
// desired against what each module last reported.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// faultCauseAutoShutdown is the CMIS Fault Cause a module reports after it
// shut itself down.
const faultCauseAutoShutdown = 0x26

// newASDCmd builds "asd [interface|all]" and its enable, disable and check
// subcommands.
func newASDCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "asd [interface|all]",
		Short: "show the modules' auto-shutdown setting: desired, and what each module reports",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			iface, err := ifaceArg(args)
			if err != nil {
				return err
			}
			client, conn := dial()
			defer conn.Close()
			return asdView{}.show(client, iface, common.asJSON)
		},
	}
	cmd.AddCommand(
		newASDSetCmd("enable", "enabled"),
		newASDSetCmd("disable", "disabled"),
		newRoutineRunCmd("auto-shutdown", "check",
			"read each module's auto-shutdown setting now and re-apply the desired one if it differs", asdView{}),
	)
	return cmd
}

// newASDSetCmd builds "asd enable|disable <interface|all>". The desired value
// is recorded by a job; the collector then writes it to each module in a
// collecting mode (debug, staging, production). The command waits for the
// modules to report it, up to --wait.
func newASDSetCmd(verb, value string) *cobra.Command {
	var noWait bool
	var wait time.Duration
	cmd := &cobra.Command{
		Use:   verb + " <interface|all>",
		Short: verb + " auto-shutdown on the interfaces' modules (kept across module resets)",
		Args:  ifaceArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			client, conn := dial()
			defer conn.Close()
			ifaces, err := resolveModeScope(client, common.timeout, firstArg(args))
			if err != nil {
				return fmt.Errorf("auto-shutdown %s: %w", verb, err)
			}
			var before map[string]string
			if !noWait {
				// Each interface's last check as of now, by the switch's clock,
				// so the wait can tell a check that ran after the set without
				// comparing the switch's time with ours.
				if before, err = asdLastChecks(client, common.timeout); err != nil {
					return fmt.Errorf("get link state: %w", err)
				}
			}
			id, n, err := doSetAutoShutdown(client, common.timeout, ifaces, value)
			if err != nil {
				return fmt.Errorf("auto-shutdown %s: %w", verb, err)
			}
			if !common.asJSON || noWait {
				fmt.Printf("auto-shutdown %s on %d interfaces (job #%d)\n", value, n, id)
			}
			if noWait {
				return nil
			}
			if _, err := followJob(client, common.timeout, id, common.asJSON); err != nil {
				return fmt.Errorf("poll job: %w", err)
			}
			states, err := waitASDSettled(client, common.timeout, splitList(ifaces), before, wait)
			if err != nil {
				return fmt.Errorf("get link state: %w", err)
			}
			if !common.asJSON {
				fmt.Println()
			}
			renderASD(states, common.asJSON)
			return nil
		},
	}
	cmd.Flags().BoolVarP(&noWait, "no-wait", "n", false, "record the setting and exit without waiting for the modules")
	cmd.Flags().DurationVar(&wait, "wait", 30*time.Second, "how long to wait for the modules to report the new setting")
	return cmd
}

// doSetAutoShutdown issues a gNMI Set writing the desired auto-shutdown value
// for an interface (or comma-separated list) via
// .../interface[name]/auto-shutdown/desired, returning the job id and
// interface count.
func doSetAutoShutdown(client gpb.GNMIClient, timeout time.Duration, iface, value string) (int64, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	path := &gpb.Path{Origin: "credo", Elem: []*gpb.PathElem{
		{Name: "interfaces"},
		{Name: "interface", Key: map[string]string{"name": iface}},
		{Name: "auto-shutdown"},
		{Name: "desired"},
	}}
	resp, err := client.Set(ctx, &gpb.SetRequest{
		Update: []*gpb.Update{{
			Path: path,
			Val:  &gpb.TypedValue{Value: &gpb.TypedValue_StringVal{StringVal: value}},
		}},
	})
	if err != nil {
		return 0, 0, err
	}
	id, n := setRespJob(resp)
	return id, n, nil
}

// asdLastChecks returns each interface's auto-shutdown-last-at as the switch
// reported it ("" for an interface never checked).
func asdLastChecks(client gpb.GNMIClient, timeout time.Duration) (map[string]string, error) {
	all, err := getLinkStates(client, timeout, filter{})
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(all))
	for _, l := range all {
		if r := l.AutoShutdown; r != nil {
			out[l.Interface] = r.LastAt
		} else {
			out[l.Interface] = ""
		}
	}
	return out, nil
}

// waitASDSettled polls link state until every named interface has settled:
// its module reports the desired value, the collector will not write it (a
// mode that does not collect, a module that is not ready), or a check has run
// since before (each interface's last-at before the set), whatever it found.
// It returns the last states it read for those interfaces.
func waitASDSettled(client gpb.GNMIClient, timeout time.Duration, ifaces []string, before map[string]string, wait time.Duration) ([]linkState, error) {
	want := map[string]bool{}
	for _, i := range ifaces {
		want[i] = true
	}
	deadline := time.Now().Add(wait)
	for {
		all, err := getLinkStates(client, timeout, filter{})
		if err != nil {
			return nil, err
		}
		var states []linkState
		settled := true
		for _, l := range all {
			if !want[l.Interface] {
				continue
			}
			states = append(states, l)
			if !asdSettled(l, before[l.Interface]) {
				settled = false
			}
		}
		if settled || time.Now().After(deadline) {
			return states, nil
		}
		time.Sleep(time.Second)
	}
}

// asdSettled reports whether there is nothing more to wait for on l, given
// its auto-shutdown-last-at from before the set. Both last-at values are the
// switch's own timestamps, compared as strings: a different value means a
// check ran since, so its result (a failure with its reason, or a module
// without the feature) is final. No local clock is involved.
func asdSettled(l linkState, lastAtBefore string) bool {
	if l.ASDActual == l.ASDDesired || !asdApplies(l) {
		return true
	}
	r := l.AutoShutdown
	return r != nil && r.LastAt != "" && r.LastAt != lastAtBefore
}

// asdApplies reports whether the collector writes the module's setting for
// this interface: a collecting mode and a ready Credo module.
func asdApplies(l linkState) bool {
	switch l.Mode {
	case "debug", "staging", "production":
	default:
		return false
	}
	return l.Present != nil && *l.Present && (l.Credo == nil || *l.Credo) && l.Module == "ready"
}

// asdView is the auto-shutdown table: the routineView for "asd check".
type asdView struct{}

func (asdView) bind(*pflag.FlagSet) {}

func (asdView) fetch(client gpb.GNMIClient, iface string) (any, error) {
	states, err := getLinkStates(client, common.timeout, filter{iface: iface})
	if err != nil {
		return nil, err
	}
	if states == nil {
		states = []linkState{}
	}
	return states, nil
}

func (v asdView) show(client gpb.GNMIClient, iface string, asJSON bool) error {
	states, err := getLinkStates(client, common.timeout, filter{iface: iface})
	if err != nil {
		return fmt.Errorf("get link state: %w", err)
	}
	renderASD(states, asJSON)
	return nil
}

// renderASD prints one row per interface: its mode and module, the desired
// and reported auto-shutdown setting, and when the setting was last checked
// with why it is not as desired.
func renderASD(states []linkState, asJSON bool) {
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
	fmt.Fprintln(w, "INTERFACE\tPORT\tMODE\tMODULE\tTELEMETRY\tDESIRED\tACTUAL\tCHECKED\tNOTE")
	for _, l := range states {
		checked := "-"
		if r := l.AutoShutdown; r != nil && r.LastAt != "" {
			if at, err := time.Parse(time.RFC3339Nano, r.LastAt); err == nil {
				checked = at.Local().Format("15:04:05")
			}
		}
		actual := l.ASDActual
		if actual == "" {
			actual = "unknown"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			l.Interface, portColumn(l), dash(l.Mode), moduleColumn(l), inventoryTelemetry(l),
			dash(l.ASDDesired), actual, checked, asdNote(l))
	}
	_ = w.Flush()
}

// asdNote explains a row whose module does not report the desired setting.
func asdNote(l linkState) string {
	if l.ASDActual == l.ASDDesired && l.ASDActual != "" {
		return ""
	}
	switch l.Mode {
	case "debug", "staging", "production":
	case "":
	default:
		return "not applied in " + l.Mode
	}
	if l.Present != nil && !*l.Present {
		return "no module"
	}
	if l.Module != "" && l.Module != "ready" {
		return "applied when the module is ready"
	}
	if r := l.AutoShutdown; r != nil && !r.OK && r.Reason != "" {
		return r.Reason
	}
	return ""
}

// splitList splits a comma-separated interface list.
func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
