//go:build !linux

package main

import "fmt"

func cmdScan(_ []string) error {
	return fmt.Errorf("scan: only supported on Linux (requires ptrace)")
}
