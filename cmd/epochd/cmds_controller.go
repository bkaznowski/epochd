package main

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/bkaznowski/epochd/pkg/api"
	"github.com/bkaznowski/epochd/pkg/sdk"
)

// ---------------------------------------------------------------------------
// Shared helpers
// ---------------------------------------------------------------------------

func addURLFlag(fs *flag.FlagSet) *string {
	return fs.String("url", "", "controller URL (overrides EPOCHD_URL env var)")
}

func clientFromURL(url string) (*sdk.Client, error) {
	if url == "" {
		url = os.Getenv("EPOCHD_URL")
	}
	if url == "" {
		return nil, fmt.Errorf("controller URL required: set EPOCHD_URL or pass --url")
	}
	client := sdk.NewClient(url)
	token, err := tokenFromEnv()
	if err != nil {
		return nil, err
	}
	if token != "" {
		client = client.WithToken(token)
	}
	return client, nil
}

// tokenFromEnv returns the bearer token the controller requires, taken from
// EPOCHD_TOKEN or, if that is unset, read from the file named by
// EPOCHD_TOKEN_FILE. It is not a flag so the secret stays out of the process
// list and shell history. No token set means none is sent.
func tokenFromEnv() (string, error) {
	if t := strings.TrimSpace(os.Getenv("EPOCHD_TOKEN")); t != "" {
		return t, nil
	}
	if f := os.Getenv("EPOCHD_TOKEN_FILE"); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return "", fmt.Errorf("reading EPOCHD_TOKEN_FILE: %w", err)
		}
		t := strings.TrimSpace(string(b))
		if t == "" {
			return "", fmt.Errorf("EPOCHD_TOKEN_FILE %s is empty", f)
		}
		return t, nil
	}
	return "", nil
}

// parseMixed parses args, in which flags may stand before, between and after the other
// arguments, and returns those. The flag package stops at the first one.
func parseMixed(fs *flag.FlagSet, args []string) (others []string, err error) {
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return others, nil
		}
		others = append(others, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

// parseFlags parses the arguments of a command that takes only flags. Anything else is
// refused, as the flags after it would be ignored.
func parseFlags(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("%s: unexpected argument %q", fs.Name(), fs.Arg(0))
	}
	return nil
}

// parseTime reads the --time value of command.
func parseTime(command, value string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return t, fmt.Errorf("%s: --time: %q is not a date and time in RFC 3339, such as 2030-01-31T12:00:00Z", command, value)
	}
	return t, nil
}

// parseRef parses the arguments of a command that takes one timeshift ID or name,
// and returns that. Flags may stand before or after it.
func parseRef(fs *flag.FlagSet, args []string) (string, error) {
	refs, err := parseMixed(fs, args)
	if err != nil {
		return "", err
	}
	if len(refs) == 0 {
		return "", fmt.Errorf("%s: timeshift ID or name required", fs.Name())
	}
	if len(refs) > 1 {
		return "", fmt.Errorf("%s: unexpected argument %q", fs.Name(), refs[1])
	}
	return refs[0], nil
}

func newTabWriter() *tabwriter.Writer {
	return tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
}

// printTimeshift prints a single timeshift in multi-line key-value format.
// prefix is "created", "updated", "advanced", or "" (for get).
func printTimeshift(prefix string, ts *sdk.Timeshift) {
	if prefix != "" {
		fmt.Fprintf(stdout, "%s timeshift %s\n", prefix, ts.ID)
	} else {
		fmt.Fprintf(stdout, "timeshift %s\n", ts.ID)
	}
	if ts.Name != "" {
		fmt.Fprintf(stdout, "  name:       %s\n", ts.Name)
	}
	fmt.Fprintf(stdout, "  namespace:  %s\n", ts.Namespace)
	if ts.LabelSelector != "" {
		fmt.Fprintf(stdout, "  selector:   %s\n", ts.LabelSelector)
	}
	fmt.Fprintf(stdout, "  time:       %s\n", ts.Time.Format(time.RFC3339Nano))
	if ts.Frozen {
		fmt.Fprintf(stdout, "  frozen:     yes\n")
	}
	if !ts.CreatedAt.IsZero() {
		fmt.Fprintf(stdout, "  created at: %s\n", ts.CreatedAt.Format(time.RFC3339))
	}
	if !ts.ExpiresAt.IsZero() {
		fmt.Fprintf(stdout, "  expires at: %s\n", ts.ExpiresAt.Format(time.RFC3339))
	}
	applied := strings.Join(ts.AppliedTo, ", ")
	if applied == "" {
		applied = "-"
	}
	fmt.Fprintf(stdout, "  applied to: %s\n", applied)
	for _, w := range ts.Warnings {
		fmt.Fprintf(stderr, "warning: not applied to %s\n", w)
	}
}

// ---------------------------------------------------------------------------
// create
// ---------------------------------------------------------------------------

func cmdCreate(args []string) error {
	fs := flag.NewFlagSet("create", flag.ContinueOnError)
	fs.SetOutput(stderr)
	url := addURLFlag(fs)
	name := fs.String("name", "", "what the timeshift is for, e.g. year-end; works in place of the ID (optional)")
	ns := fs.String("namespace", "", "Kubernetes namespace (required)")
	sel := fs.String("selector", "", "label selector, e.g. app=web (required)")
	timeStr := fs.String("time", "", "fake time in RFC3339, e.g. 2030-01-01T00:00:00Z (required)")
	ttlStr := fs.String("ttl", "", "expiry duration, e.g. 1h (optional; omit for no expiry)")
	freeze := fs.Bool("freeze", false, "freeze clock at --time (clock does not advance past target)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *ns == "" {
		return fmt.Errorf("create: --namespace is required")
	}
	if *sel == "" {
		return fmt.Errorf("create: --selector is required")
	}
	if *timeStr == "" {
		return fmt.Errorf("create: --time is required")
	}
	target, err := parseTime("create", *timeStr)
	if err != nil {
		return err
	}
	var ttl time.Duration
	if *ttlStr != "" {
		ttl, err = time.ParseDuration(*ttlStr)
		if err != nil || ttl <= 0 {
			return fmt.Errorf("create: --ttl must be a positive Go duration (e.g. 1h)")
		}
	}
	client, err := clientFromURL(*url)
	if err != nil {
		return err
	}
	ts, err := client.Create(context.Background(), sdk.CreateOptions{
		Name: *name, Namespace: *ns, LabelSelector: *sel, Time: target, TTL: ttl, Freeze: *freeze,
	})
	if err != nil {
		if sdk.IsConflict(err) {
			return fmt.Errorf("create: %v (use 'delete' to remove the existing timeshift first)", err)
		}
		return fmt.Errorf("create: %v", err)
	}
	if ts.Name != *name {
		fmt.Fprintln(stderr, "warning: this controller is too old for names, so the timeshift has none; use its ID")
	}
	printTimeshift("created", ts)
	return nil
}

// ---------------------------------------------------------------------------
// list
// ---------------------------------------------------------------------------

func cmdList(args []string) error {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	url := addURLFlag(fs)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	client, err := clientFromURL(*url)
	if err != nil {
		return err
	}
	timeshifts, err := client.ListTimeshifts(context.Background())
	if err != nil {
		return fmt.Errorf("list: %v", err)
	}
	if len(timeshifts) == 0 {
		fmt.Fprintln(stdout, "no active timeshifts")
		return nil
	}
	w := newTabWriter()
	fmt.Fprintln(w, "ID\tNAME\tNAMESPACE\tSELECTOR\tTARGET TIME\tMODE\tCREATED AT\tEXPIRES AT\tAPPLIED TO")
	for _, ts := range timeshifts {
		mode := "advancing"
		if ts.Frozen {
			mode = "frozen"
		}
		created, exp := "-", "-"
		if !ts.CreatedAt.IsZero() {
			created = ts.CreatedAt.Format(time.RFC3339)
		}
		if !ts.ExpiresAt.IsZero() {
			exp = ts.ExpiresAt.Format(time.RFC3339)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			ts.ID, cmp.Or(ts.Name, "-"), ts.Namespace, cmp.Or(ts.LabelSelector, "-"),
			ts.Time.Format(time.RFC3339), mode, created, exp,
			cmp.Or(strings.Join(ts.AppliedTo, ", "), "-"))
	}
	w.Flush()
	return nil
}

// ---------------------------------------------------------------------------
// get
// ---------------------------------------------------------------------------

func cmdGet(args []string) error {
	fs := flag.NewFlagSet("get", flag.ContinueOnError)
	fs.SetOutput(stderr)
	url := addURLFlag(fs)
	ref, err := parseRef(fs, args)
	if err != nil {
		return err
	}
	client, err := clientFromURL(*url)
	if err != nil {
		return err
	}
	ts, err := client.GetTimeshift(context.Background(), ref)
	if err != nil {
		if sdk.IsNotFound(err) {
			return fmt.Errorf("get: timeshift %q not found", ref)
		}
		return fmt.Errorf("get: %v", err)
	}
	printTimeshift("", ts)
	return nil
}

// ---------------------------------------------------------------------------
// update
// ---------------------------------------------------------------------------

func cmdUpdate(args []string) error {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	fs.SetOutput(stderr)
	url := addURLFlag(fs)
	timeStr := fs.String("time", "", "new fake time in RFC3339 (required)")
	freeze := fs.Bool("freeze", false, "freeze clock at --time (pass false to thaw and advance)")
	ref, err := parseRef(fs, args)
	if err != nil {
		return err
	}
	if *timeStr == "" {
		return fmt.Errorf("update: --time is required")
	}
	target, err := parseTime("update", *timeStr)
	if err != nil {
		return err
	}
	client, err := clientFromURL(*url)
	if err != nil {
		return err
	}
	var ts *sdk.Timeshift
	if *freeze {
		ts, err = client.FreezeTimeshift(context.Background(), ref, target)
	} else {
		ts, err = client.UpdateTimeshift(context.Background(), ref, target)
	}
	if err != nil {
		if sdk.IsNotFound(err) {
			return fmt.Errorf("update: timeshift %q not found", ref)
		}
		return fmt.Errorf("update: %v", err)
	}
	printTimeshift("updated", ts)
	return nil
}

// ---------------------------------------------------------------------------
// advance
// ---------------------------------------------------------------------------

func cmdAdvance(args []string) error {
	fs := flag.NewFlagSet("advance", flag.ContinueOnError)
	fs.SetOutput(stderr)
	url := addURLFlag(fs)
	byStr := fs.String("by", "", "duration to advance by, e.g. 24h or -1h (required)")
	ref, err := parseRef(fs, args)
	if err != nil {
		return err
	}
	if *byStr == "" {
		return fmt.Errorf("advance: --by is required")
	}
	delta, err := time.ParseDuration(*byStr)
	if err != nil {
		return fmt.Errorf("advance: --by: %v", err)
	}
	client, err := clientFromURL(*url)
	if err != nil {
		return err
	}
	ts, err := client.AdvanceTimeshift(context.Background(), ref, delta)
	if err != nil {
		if sdk.IsNotFound(err) {
			return fmt.Errorf("advance: timeshift %q not found", ref)
		}
		return fmt.Errorf("advance: %v", err)
	}
	printTimeshift("advanced", ts)
	return nil
}

// ---------------------------------------------------------------------------
// delete
// ---------------------------------------------------------------------------

func cmdDelete(args []string) error {
	fs := flag.NewFlagSet("delete", flag.ContinueOnError)
	fs.SetOutput(stderr)
	url := addURLFlag(fs)
	ref, err := parseRef(fs, args)
	if err != nil {
		return err
	}
	client, err := clientFromURL(*url)
	if err != nil {
		return err
	}
	if err := client.DeleteTimeshift(context.Background(), ref); err != nil {
		if sdk.IsNotFound(err) {
			return fmt.Errorf("delete: timeshift %q not found", ref)
		}
		return fmt.Errorf("delete: %v", err)
	}
	fmt.Fprintf(stdout, "deleted timeshift %s\n", ref)
	return nil
}

// ---------------------------------------------------------------------------
// status
// ---------------------------------------------------------------------------

func cmdStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	url := addURLFlag(fs)
	ref, err := parseRef(fs, args)
	if err != nil {
		return err
	}
	client, err := clientFromURL(*url)
	if err != nil {
		return err
	}
	resp, err := client.TimeshiftStatus(context.Background(), ref)
	if err != nil {
		if sdk.IsNotFound(err) {
			return fmt.Errorf("status: timeshift %q not found", ref)
		}
		return fmt.Errorf("status: %v", err)
	}
	printStatus(resp)
	return nil
}

func printStatus(resp *api.TimeshiftStatusResponse) {
	if resp.Name != "" {
		fmt.Fprintf(stdout, "timeshift %s  name: %s  namespace: %s\n\n", resp.ID, resp.Name, resp.Namespace)
	} else {
		fmt.Fprintf(stdout, "timeshift %s  namespace: %s\n\n", resp.ID, resp.Namespace)
	}
	w := newTabWriter()
	fmt.Fprintln(w, "POD\tCONTAINER\tGENERATION\tTARGET TIME\tPID\tERROR")
	for _, c := range resp.Containers {
		if c.Status != nil {
			fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%d\t%s\n",
				c.Pod, c.Container,
				c.Status.Generation, c.Status.LastTarget,
				c.Status.PID, c.Error)
		} else {
			fmt.Fprintf(w, "%s\t%s\t-\t-\t-\t%s\n",
				c.Pod, c.Container, c.Error)
		}
	}
	w.Flush()
}

// ---------------------------------------------------------------------------
// resolve
// ---------------------------------------------------------------------------

func cmdResolve(args []string) error {
	fs := flag.NewFlagSet("resolve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	url := addURLFlag(fs)
	ns := fs.String("namespace", "", "Kubernetes namespace (required)")
	sel := fs.String("selector", "", "label selector (required)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *ns == "" {
		return fmt.Errorf("resolve: --namespace is required")
	}
	if *sel == "" {
		return fmt.Errorf("resolve: --selector is required")
	}
	client, err := clientFromURL(*url)
	if err != nil {
		return err
	}
	pods, err := client.Resolve(context.Background(), *ns, *sel)
	if err != nil {
		return fmt.Errorf("resolve: %v", err)
	}
	if len(pods) == 0 {
		fmt.Fprintln(stdout, "no matching pods")
		return nil
	}
	w := newTabWriter()
	fmt.Fprintln(w, "POD\tNAMESPACE\tNODE IP\tCONTAINERS")
	for _, p := range pods {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n",
			p.Name, p.Namespace, p.NodeIP, strings.Join(p.Containers, ", "))
	}
	w.Flush()
	return nil
}
