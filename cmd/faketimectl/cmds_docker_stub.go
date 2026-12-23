//go:build !linux

package main

import "fmt"

func cmdDocker(_ []string) error {
	return fmt.Errorf("docker: only supported on Linux (requires ptrace)")
}
