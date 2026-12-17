package main

import (
	"fmt"
	"runtime"

	"github.com/bkaznowski/epochd/pkg/diag"
)

// cmdVersion prints the build, for a bug report.
func cmdVersion(args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("version: unexpected argument %q", args[0])
	}
	fmt.Fprintf(stdout, "faketimectl %s (%s, %s/%s)\n", diag.Version(), runtime.Version(), runtime.GOOS, runtime.GOARCH)
	return nil
}
