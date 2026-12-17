//go:build !(linux && amd64)

package diag

import "runtime"

// Run reports that the checks only exist on Linux on x86-64.
func Run(Options) Report {
	var r Report
	r.add("platform", Fail, runtime.GOOS+"/"+runtime.GOARCH,
		"the fake clock works on Linux on x86-64 only; there is nothing to diagnose here")
	return r
}
