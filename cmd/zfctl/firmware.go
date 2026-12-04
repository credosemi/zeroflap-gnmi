package main

// zfctl firmware update / run / commit / abort / images.
//
// An update is one command for the operator: zfctl checks the image
// locally, uploads it (gNOI File.Put) unless the switch already has it, puts
// the interfaces in debug when the job will run or commit (the daemon never
// changes modes itself), starts one job, follows it, and puts every interface
// back in its own mode afterwards, also after a failure or Ctrl-C. Ctrl-C
// cancels the job (the daemon aborts any download in progress) and waits for it
// to stop before restoring modes; a second Ctrl-C leaves at once.

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/openconfig/gnoi/file"
	"github.com/openconfig/gnoi/types"
	"github.com/spf13/cobra"
	"google.golang.org/grpc"

	"github.com/credosemi/zf-gnmi/internal/fwimage"
)

// firmwareJobKinds are the job kinds `firmware abort` looks for.
var firmwareJobKinds = map[string]bool{"firmware-update": true, "firmware-run-image": true, "firmware-commit": true}

// fwActionFlags are the options every firmware action shares.
type fwActionFlags struct {
	remote    bool
	farModule int
	yes       bool
	noWait    bool
}

func (f *fwActionFlags) bind(cmd *cobra.Command) {
	fl := cmd.Flags()
	fl.BoolVar(&f.remote, "remote", false, "act on the far end(s) of the link instead of the local module")
	fl.IntVar(&f.farModule, "far-module", -1, "with --remote: only this far-end module (0..remotes-1)")
	fl.BoolVarP(&f.yes, "yes", "y", false, "do not ask for confirmation before a disruptive action")
	fl.BoolVarP(&f.noWait, "no-wait", "n", false, "start the job and exit without following it (modes are not restored)")
}

// addFirmwareActions attaches the firmware verbs to the firmware command.
func addFirmwareActions(cmd *cobra.Command) {
	cmd.AddCommand(newFirmwareUpdateCmd(), newFirmwareSimpleCmd("run", "run-image",
		"run the image in the inactive bank (resets the module: the link goes down briefly)"),
		newFirmwareSimpleCmd("commit", "commit", "make the running image the boot image"),
		newFirmwareAbortCmd(), newFirmwareImagesCmd())
}

func newFirmwareUpdateCmd() *cobra.Command {
	var (
		af                 fwActionFlags
		run, commit, force bool
	)
	cmd := &cobra.Command{
		Use:   "update <interface|all> <image-file>",
		Short: "download a firmware image into the inactive bank, optionally run and commit it",
		Long: "Download a firmware image to each module's inactive bank (the link stays up). With --run the\n" +
			"module resets onto it (the link goes down briefly) and with --commit it becomes the boot image.\n" +
			"--commit implies --run. Run and commit need the interface in debug mode: zfctl sets debug for\n" +
			"the job and puts every interface back in its own mode afterwards. A module already running and\n" +
			"committed at the image's version is skipped unless --force.",
		Args: ifaceArgs(2),
		RunE: func(c *cobra.Command, args []string) error {
			iface, rest := splitIfaceArg(args, 2)
			if commit {
				run = true
			}
			b, err := os.ReadFile(rest[0])
			if err != nil {
				return err
			}
			f, err := fwimage.Parse(b)
			if err != nil {
				return fmt.Errorf("%s: %w", rest[0], err)
			}
			sum := sha256.Sum256(b)
			sha := hex.EncodeToString(sum[:])
			for _, im := range f.Images {
				fmt.Printf("image %s: %s, product %s, version %s\n", filepath.Base(rest[0]), f.Format, im.ProductID, im.Version)
			}
			client, conn := dial()
			defer conn.Close()
			if err := ensureUploaded(client, conn, b, sha, filepath.Base(rest[0]), actionTimeout(c)); err != nil {
				return err
			}
			val := fmt.Sprintf(`{"image":%q,"run":%t,"commit":%t,"force":%t}`, sha, run, commit, force)
			what := "download"
			switch {
			case commit:
				what = "download, run and commit"
			case run:
				what = "download and run"
			}
			return runFirmwareAction(c, client, iface, "update", &gpb.TypedValue{Value: &gpb.TypedValue_JsonVal{JsonVal: []byte(val)}},
				run || commit, what, af)
		},
	}
	fl := cmd.Flags()
	fl.BoolVar(&run, "run", false, "run the new image after the download (resets the module)")
	fl.BoolVar(&commit, "commit", false, "run and commit the new image")
	fl.BoolVar(&force, "force", false, "download even if the module already runs and has committed this version")
	af.bind(cmd)
	return cmd
}

// newFirmwareSimpleCmd builds `firmware run` and `firmware commit`.
func newFirmwareSimpleCmd(verb, action, short string) *cobra.Command {
	var af fwActionFlags
	cmd := &cobra.Command{
		Use:   verb + " <interface|all>",
		Short: short,
		Args:  ifaceArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			client, conn := dial()
			defer conn.Close()
			return runFirmwareAction(c, client, firstArg(args), action,
				&gpb.TypedValue{Value: &gpb.TypedValue_BoolVal{BoolVal: true}}, true, verb, af)
		},
	}
	af.bind(cmd)
	return cmd
}

// runFirmwareAction resolves the interfaces, confirms and switches modes for a
// disruptive action, starts the job, follows it, and restores modes.
func runFirmwareAction(c *cobra.Command, client gpb.GNMIClient, ifaceArg, action string, val *gpb.TypedValue,
	disruptive bool, what string, af fwActionFlags) error {
	timeout := actionTimeout(c)
	ifaces, err := resolveModeScope(client, common.timeout, ifaceArg)
	if err != nil {
		return err
	}
	list := strings.Split(ifaces, ",")
	target := "local module"
	if af.remote {
		target = "far end(s)"
		if af.farModule >= 0 {
			target = fmt.Sprintf("far-end module %d", af.farModule)
		}
	}
	if disruptive && !af.yes {
		fmt.Printf("%s on the %s of %d interfaces: %s\n", what, target, len(list), strings.Join(list, " "))
		fmt.Println("This resets the modules: their links go down briefly.")
		if !confirm("Proceed?") {
			return errors.New("not confirmed (use --yes to skip the question)")
		}
	}
	restore := func() {}
	if disruptive {
		r, err := enterDebug(client, common.timeout, list)
		if err != nil {
			return err
		}
		restore = r
	}
	defer func() { restore() }() // --no-wait replaces restore with a no-op

	path := firmwarePath(ifaces, af, action)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	resp, err := client.Set(ctx, &gpb.SetRequest{Update: []*gpb.Update{{Path: path, Val: val}}})
	cancel()
	if err != nil {
		return fmt.Errorf("firmware %s: %w", action, err)
	}
	id, n := setRespJob(resp)
	fmt.Printf("firmware %s: %d modules (job #%d)\n", action, n, id)
	if af.noWait {
		if disruptive {
			fmt.Println("not following: interfaces stay in debug until you set their modes back")
			restore = func() {}
		}
		return nil
	}
	job, err := followFirmwareJob(client, common.timeout, id)
	if err != nil {
		return fmt.Errorf("follow job #%d: %w", id, err)
	}
	printJobSummary(*job)
	if job.State != "completed" {
		return fmt.Errorf("firmware %s %s: %s", action, job.State, job.Detail)
	}
	return nil
}

// firmwarePath is …/interface[name=list]/target[t]/[module[m]]/firmware/<action>.
func firmwarePath(ifaces string, af fwActionFlags, action string) *gpb.Path {
	elems := []*gpb.PathElem{
		{Name: "interfaces"},
		{Name: "interface", Key: map[string]string{"name": ifaces}},
	}
	target := "local"
	if af.remote {
		target = "remote"
	}
	elems = append(elems, &gpb.PathElem{Name: "target", Key: map[string]string{"target": target}})
	if af.remote && af.farModule >= 0 {
		elems = append(elems, &gpb.PathElem{Name: "module", Key: map[string]string{"module": fmt.Sprint(af.farModule)}})
	}
	elems = append(elems, &gpb.PathElem{Name: "firmware"}, &gpb.PathElem{Name: action})
	return &gpb.Path{Origin: "credo", Elem: elems}
}

// enterDebug sets debug on the interfaces not already in it and returns the
// function that puts each back in its own mode.
func enterDebug(client gpb.GNMIClient, timeout time.Duration, ifaces []string) (func(), error) {
	states, err := getLinkStates(client, timeout, filter{})
	if err != nil {
		return nil, fmt.Errorf("read interface modes: %w", err)
	}
	was := map[string]string{}
	for _, s := range states {
		was[s.Interface] = s.Mode
	}
	byMode := map[string][]string{}
	var toDebug []string
	for _, i := range ifaces {
		if m := was[i]; m != "" && m != "debug" {
			byMode[m] = append(byMode[m], i)
			toDebug = append(toDebug, i)
		}
	}
	if len(toDebug) == 0 {
		return func() {}, nil
	}
	if err := setModeAndWait(client, timeout, toDebug, "debug"); err != nil {
		return nil, fmt.Errorf("set debug mode: %w", err)
	}
	fmt.Printf("operation-mode debug on %s (restored afterwards)\n", strings.Join(toDebug, " "))
	return func() {
		modes := make([]string, 0, len(byMode))
		for m := range byMode {
			modes = append(modes, m)
		}
		sort.Strings(modes)
		for _, m := range modes {
			if err := setModeAndWait(client, timeout, byMode[m], m); err != nil {
				fmt.Fprintf(os.Stderr, "restore operation-mode %s on %s: %v\n", m, strings.Join(byMode[m], " "), err)
				continue
			}
			fmt.Printf("operation-mode %s restored on %s\n", m, strings.Join(byMode[m], " "))
		}
	}, nil
}

func setModeAndWait(client gpb.GNMIClient, timeout time.Duration, ifaces []string, mode string) error {
	id, _, err := doSetMode(client, timeout, strings.Join(ifaces, ","), mode)
	if err != nil {
		return err
	}
	job, err := followJob(client, timeout, id, true)
	if err != nil {
		return err
	}
	if job.State != "completed" {
		return fmt.Errorf("job #%d %s: %s", id, job.State, job.Detail)
	}
	return nil
}

// followFirmwareJob is followJob with Ctrl-C handling: the first interrupt
// cancels the job (the daemon aborts a download in progress) and keeps
// following until it stops; a second one leaves at once.
func followFirmwareJob(client gpb.GNMIClient, timeout time.Duration, id int64) (*jobRow, error) {
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sig)
	printed, canceled := 0, false
	for {
		select {
		case <-sig:
			if canceled {
				return nil, errors.New("interrupted")
			}
			canceled = true
			fmt.Printf("canceling job #%d (Ctrl-C again to stop waiting)\n", id)
			if err := cancelJob(client, timeout, id); err != nil {
				fmt.Fprintf(os.Stderr, "cancel job #%d: %v\n", id, err)
			}
		default:
		}
		job, err := getJob(client, timeout, id)
		if err != nil {
			return nil, err
		}
		if job != nil {
			lines := stdoutLines(job.Stdout)
			for ; printed < len(lines); printed++ {
				fmt.Printf("  %s\n", lines[printed])
			}
			if jobTerminal(job.State) {
				return job, nil
			}
		}
		select {
		case s := <-sig:
			sig <- s // handled at the top of the loop
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// confirm asks a yes/no question on the terminal. No answer (EOF) is no.
func confirm(q string) bool {
	fmt.Printf("%s [y/N] ", q)
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		fmt.Println()
		return false
	}
	a := strings.ToLower(strings.TrimSpace(line))
	return a == "y" || a == "yes"
}

func newFirmwareAbortCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "abort <interface|all>",
		Short: "cancel the firmware job running on the interfaces (a download in progress is aborted)",
		Args:  ifaceArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			client, conn := dial()
			defer conn.Close()
			ifaces, err := resolveModeScope(client, common.timeout, firstArg(args))
			if err != nil {
				return err
			}
			want := map[string]bool{}
			for _, i := range strings.Split(ifaces, ",") {
				want[i] = true
			}
			jobs, err := getJobs(client, common.timeout)
			if err != nil {
				return err
			}
			found := 0
			for _, j := range jobs {
				if !firmwareJobKinds[j.Kind] || jobTerminal(j.State) {
					continue
				}
				full, err := getJob(client, common.timeout, j.ID)
				if err != nil || full == nil {
					continue
				}
				var hit []string
				for _, r := range full.Interfaces {
					if want[r.Interface] {
						hit = append(hit, r.Interface)
					}
				}
				if len(hit) == 0 {
					continue
				}
				found++
				fmt.Printf("canceling job #%d (%s, %d interfaces: %s)\n", j.ID, j.Kind, len(full.Interfaces), j.Scope)
				if err := cancelJob(client, common.timeout, j.ID); err != nil {
					return err
				}
				if err := streamJob(client, common.timeout, j.ID, common.asJSON); err != nil {
					return err
				}
			}
			if found == 0 {
				fmt.Println("no firmware job is running on those interfaces")
			}
			return nil
		},
	}
}

// fwImage is one cached image as the firmware-images view reports it.
type fwImage struct {
	SHA256  string   `json:"sha256"`
	Size    int64    `json:"size"`
	Format  string   `json:"format"`
	Used    string   `json:"used"`
	Pinned  bool     `json:"pinned"`
	Entries []string `json:"entries"` // "product <p> version <v>"
}

func newFirmwareImagesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "images",
		Short: "list the firmware images cached on the switch",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			client, conn := dial()
			defer conn.Close()
			imgs, err := getFirmwareImages(client, common.timeout)
			if err != nil {
				return err
			}
			if common.asJSON {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				if imgs == nil {
					imgs = []fwImage{}
				}
				return enc.Encode(imgs)
			}
			if len(imgs) == 0 {
				fmt.Println("(no firmware images cached)")
				return nil
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "SHA256\tSIZE\tFORMAT\tCONTENTS\tLAST USED\tIN USE")
			for _, im := range imgs {
				inUse := ""
				if im.Pinned {
					inUse = "yes"
				}
				fmt.Fprintf(w, "%s\t%d\t%s\t%s\t%s\t%s\n", im.SHA256[:16], im.Size, im.Format,
					strings.Join(im.Entries, "; "), im.Used, inUse)
			}
			return w.Flush()
		},
	}
	add := &cobra.Command{
		Use:   "add <image-file>",
		Short: "upload a firmware image to the switch without updating any module",
		Args:  cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			b, err := os.ReadFile(args[0])
			if err != nil {
				return err
			}
			if _, err := fwimage.Parse(b); err != nil {
				return fmt.Errorf("%s: %w", args[0], err)
			}
			sum := sha256.Sum256(b)
			client, conn := dial()
			defer conn.Close()
			return ensureUploaded(client, conn, b, hex.EncodeToString(sum[:]), filepath.Base(args[0]), actionTimeout(c))
		},
	}
	rm := &cobra.Command{
		Use:   "rm <sha256-prefix>",
		Short: "delete a cached firmware image no job is using",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			client, conn := dial()
			defer conn.Close()
			imgs, err := getFirmwareImages(client, common.timeout)
			if err != nil {
				return err
			}
			var match []string
			for _, im := range imgs {
				if strings.HasPrefix(im.SHA256, strings.ToLower(args[0])) {
					match = append(match, im.SHA256)
				}
			}
			switch len(match) {
			case 0:
				return fmt.Errorf("no cached image starts with %s", args[0])
			case 1:
			default:
				return fmt.Errorf("%s matches %d images; give more of the SHA-256", args[0], len(match))
			}
			ctx, cancel := context.WithTimeout(context.Background(), common.timeout)
			defer cancel()
			if _, err := file.NewFileClient(conn).Remove(ctx, &file.RemoveRequest{RemoteFile: "firmware/" + match[0] + ".bin"}); err != nil {
				return err
			}
			fmt.Println("removed", match[0])
			return nil
		},
	}
	cmd.AddCommand(add, rm)
	return cmd
}

// getFirmwareImages reads credo:/firmware-images.
func getFirmwareImages(client gpb.GNMIClient, timeout time.Duration) ([]fwImage, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	resp, err := client.Get(ctx, &gpb.GetRequest{
		Path:     []*gpb.Path{{Origin: "credo", Elem: []*gpb.PathElem{{Name: "firmware-images"}}}},
		Encoding: gpb.Encoding_JSON,
	})
	if err != nil {
		return nil, err
	}
	var out []fwImage
	for _, n := range resp.GetNotification() {
		elems := n.GetPrefix().GetElem()
		if len(elems) < 2 {
			continue
		}
		im := fwImage{SHA256: elems[1].Key["sha256"]}
		entries := map[string][2]string{}
		for _, u := range n.GetUpdate() {
			e := u.GetPath().GetElem()
			if len(e) == 0 {
				continue
			}
			v := decodeValue(u.GetVal())
			switch name := e[len(e)-1].Name; {
			case len(e) == 2 && e[0].Name == "entry":
				idx := e[0].Key["index"]
				cur := entries[idx]
				switch name {
				case "product-id":
					cur[0], _ = v.(string)
				case "version":
					cur[1], _ = v.(string)
				}
				entries[idx] = cur
			case name == "size":
				im.Size = toInt64(v)
			case name == "format":
				im.Format, _ = v.(string)
			case name == "used":
				im.Used = time.Unix(0, toInt64(v)).Format("2006-01-02 15:04")
			case name == "pinned":
				im.Pinned, _ = v.(bool)
			}
		}
		keys := make([]string, 0, len(entries))
		for k := range entries {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			im.Entries = append(im.Entries, fmt.Sprintf("product %s version %s", entries[k][0], entries[k][1]))
		}
		out = append(out, im)
	}
	return out, nil
}

// ensureUploaded uploads b (SHA-256 sha) with gNOI File.Put unless the switch
// already caches it.
func ensureUploaded(client gpb.GNMIClient, conn *grpc.ClientConn, b []byte, sha, name string, timeout time.Duration) error {
	imgs, err := getFirmwareImages(client, common.timeout)
	if err != nil {
		return fmt.Errorf("list cached images: %w", err)
	}
	for _, im := range imgs {
		if im.SHA256 == sha {
			fmt.Printf("image already on the switch (%s)\n", sha[:16])
			return nil
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	start := time.Now()
	stream, err := file.NewFileClient(conn).Put(ctx)
	if err != nil {
		return fmt.Errorf("upload: %w", err)
	}
	send := func(r *file.PutRequest) error {
		if err := stream.Send(r); err != nil {
			_, rerr := stream.CloseAndRecv() // the server's reason, if it ended the stream
			if rerr != nil {
				return rerr
			}
			return err
		}
		return nil
	}
	if err := send(&file.PutRequest{Request: &file.PutRequest_Open{Open: &file.PutRequest_Details{
		RemoteFile: "firmware/" + name, Permissions: 0o644}}}); err != nil {
		return fmt.Errorf("upload: %w", err)
	}
	const chunk = 64 << 10
	for i := 0; i < len(b); i += chunk {
		if err := send(&file.PutRequest{Request: &file.PutRequest_Contents{Contents: b[i:min(i+chunk, len(b))]}}); err != nil {
			return fmt.Errorf("upload: %w", err)
		}
	}
	sum, _ := hex.DecodeString(sha)
	if err := send(&file.PutRequest{Request: &file.PutRequest_Hash{Hash: &types.HashType{
		Method: types.HashType_SHA256, Hash: sum}}}); err != nil {
		return fmt.Errorf("upload: %w", err)
	}
	if _, err := stream.CloseAndRecv(); err != nil {
		return fmt.Errorf("upload: %w", err)
	}
	fmt.Printf("uploaded %s (%d bytes, %s) in %s\n", name, len(b), sha[:16], time.Since(start).Round(time.Millisecond))
	return nil
}
