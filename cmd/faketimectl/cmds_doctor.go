package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"time"

	"github.com/bkaznowski/epochd/pkg/diag"
)

// cmdDoctor checks whether this machine can run the fake clock and prints what it
// found. It exits with status 1 if a check failed, so a script or a CI job can use it.
func cmdDoctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "print the report as JSON")
	noProbe := fs.Bool("no-probe", false, "do not start a program under each mode; only read what the system exposes")
	dir := fs.String("preload-dir", "", "check this directory for the preload library instead of the temporary directory (as faketime.WithPreloadDir)")
	timeout := fs.Duration("timeout", 10*time.Second, "how long each probe may take")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("doctor: unexpected argument %q", fs.Arg(0))
	}

	rep := diag.Run(diag.Options{NoProbe: *noProbe, TmpDir: *dir, Timeout: *timeout})
	if *asJSON {
		out, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			return fmt.Errorf("doctor: %v", err)
		}
		fmt.Fprintln(stdout, string(out))
	} else {
		fmt.Fprint(stdout, rep.String())
	}
	if rep.Failed() {
		exitFunc(1)
	}
	return nil
}
