// Command start runs a program with its waits patched from the start. JUMP=N jumps N hours every EVERY.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"

	"github.com/bkaznowski/epochd/pkg/inject"
)

func main() {
	c := exec.Command(os.Args[1], os.Args[2:]...)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	c.SysProcAttr = &syscall.SysProcAttr{Ptrace: true}
	w, err := inject.StartPatched(c)
	if err != nil {
		fmt.Fprintln(os.Stderr, "start:", err)
		os.Exit(99)
	}
	if os.Getenv("Q") == "" {
		fmt.Fprintln(os.Stderr, "patched at start:", w.Sites, "waits")
	}
	if n, _ := strconv.Atoi(os.Getenv("JUMP")); n > 0 {
		h, err := inject.InjectAtTime(c.Process.Pid, time.Now())
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
		} else {
			func() {
				d, _ := time.ParseDuration(os.Getenv("AFTER"))
				time.Sleep(d)
				h.SetTime(time.Now().Add(time.Duration(n) * time.Hour))
				if err := w.Jump(h, int64(n)*3600, int64(n)*3600); err != nil {
					fmt.Fprintln(os.Stderr, "jump:", err)
				}
			}()
		}
	}
	c.Wait()
	fmt.Fprintln(os.Stderr, c.ProcessState)
	os.Exit(c.ProcessState.ExitCode())
}
