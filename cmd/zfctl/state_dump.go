package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"text/tabwriter"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/spf13/cobra"
)

// stateStoreView is the daemon's on-disk state store, decoded from a
// state-store Get.
type stateStoreView struct {
	Path         string      `json:"path"`
	Cursors      []cursorRow `json:"cursors"`
	Modes        []modeRow   `json:"modes"`
	AutoShutdown []asdRow    `json:"auto_shutdown"`
}

// asdRow is one persisted desired auto-shutdown setting.
type asdRow struct {
	Interface string `json:"interface"`
	Desired   string `json:"desired"`
}

type cursorRow struct {
	Interface    string `json:"interface"`
	Target       string `json:"target"`
	Module       int    `json:"module"`
	UID          int64  `json:"uid"`
	Serial       string `json:"serial"`
	RemoteSerial string `json:"remote_serial,omitempty"`
}

type modeRow struct {
	Interface string `json:"interface"`
	Mode      string `json:"mode"`
}

// newStateDumpCmd builds the hidden "state dump": what the daemon has persisted
// in zf-gnmi-data/state.db (event-log cursors and interface modes). It is a
// diagnostics view for developers, not an operator command, so it is not
// listed in help.
func newStateDumpCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "dump",
		Short:  "show the daemon's persisted state (event-log cursors, interface modes)",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			client, conn := dial()
			defer conn.Close()
			v, err := getStateStore(client, common.timeout)
			if err != nil {
				return fmt.Errorf("state dump: %w", err)
			}
			renderStateStore(v, common.asJSON)
			return nil
		},
	}
}

func getStateStore(client gpb.GNMIClient, timeout time.Duration) (stateStoreView, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	resp, err := client.Get(ctx, &gpb.GetRequest{
		Encoding: gpb.Encoding_PROTO,
		Path:     []*gpb.Path{{Origin: "credo", Elem: []*gpb.PathElem{{Name: "state-store"}}}},
	})
	if err != nil {
		return stateStoreView{}, err
	}
	return parseStateStore(resp.GetNotification()), nil
}

// parseStateStore decodes state-store notifications, keeping the server's order.
func parseStateStore(notifs []*gpb.Notification) stateStoreView {
	v := stateStoreView{Cursors: []cursorRow{}, Modes: []modeRow{}, AutoShutdown: []asdRow{}}
	for _, n := range notifs {
		var cursor *cursorRow
		var mode *modeRow
		var asd *asdRow
		for _, e := range n.GetPrefix().GetElem() {
			switch e.Name {
			case "cursor":
				module, _ := strconv.Atoi(e.Key["module"])
				cursor = &cursorRow{Interface: e.Key["interface"], Target: e.Key["target"], Module: module}
			case "mode":
				mode = &modeRow{Interface: e.Key["interface"]}
			case "auto-shutdown":
				asd = &asdRow{Interface: e.Key["interface"]}
			}
		}
		for _, u := range n.GetUpdate() {
			val := u.GetVal()
			switch name := leafName(u.GetPath()); {
			case cursor != nil && name == "uid":
				cursor.UID = val.GetIntVal()
			case cursor != nil && name == "serial":
				cursor.Serial = val.GetStringVal()
			case cursor != nil && name == "remote-serial":
				cursor.RemoteSerial = val.GetStringVal()
			case mode != nil && name == "mode":
				mode.Mode = val.GetStringVal()
			case asd != nil && name == "desired":
				asd.Desired = val.GetStringVal()
			case name == "path":
				v.Path = val.GetStringVal()
			}
		}
		if cursor != nil {
			v.Cursors = append(v.Cursors, *cursor)
		}
		if mode != nil {
			v.Modes = append(v.Modes, *mode)
		}
		if asd != nil {
			v.AutoShutdown = append(v.AutoShutdown, *asd)
		}
	}
	return v
}

func renderStateStore(v stateStoreView, asJSON bool) {
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(v)
		return
	}
	if v.Path == "" {
		fmt.Println("state store: disabled (the daemon is running memory-only)")
		return
	}
	fmt.Println("state store:", v.Path)
	fmt.Printf("\nInterface modes (%d):\n", len(v.Modes))
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "INTERFACE\tMODE")
	for _, m := range v.Modes {
		fmt.Fprintf(w, "%s\t%s\n", m.Interface, m.Mode)
	}
	_ = w.Flush()
	fmt.Printf("\nAuto-shutdown, operator-set (%d; others get the configured default):\n", len(v.AutoShutdown))
	w = tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "INTERFACE\tDESIRED")
	for _, a := range v.AutoShutdown {
		fmt.Fprintf(w, "%s\t%s\n", a.Interface, a.Desired)
	}
	_ = w.Flush()
	fmt.Printf("\nEvent-log cursors (%d):\n", len(v.Cursors))
	w = tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "INTERFACE\tTARGET\tMOD\tLAST-UID\tSERIAL\tREMOTE-SERIAL")
	for _, c := range v.Cursors {
		fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%s\t%s\n", c.Interface, c.Target, c.Module, c.UID, dash(c.Serial), dash(c.RemoteSerial))
	}
	_ = w.Flush()
}
