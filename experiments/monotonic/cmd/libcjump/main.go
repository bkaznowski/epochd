// Command libc patches the waits of the given pids, then jumps their clocks by the number
// of hours it reads from each line of standard input.
package main

import (
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/bkaznowski/epochd/pkg/inject"
)

type proc struct {
	h *inject.Handle
	w *inject.LibcWait
}

func main() {
	base := time.Now()
	if os.Getenv("NOW") == "" {
		base = time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	var ps []proc
	for _, a := range os.Args[1:] {
		pid, _ := strconv.Atoi(a)
		h, err := inject.InjectAtTime(pid, base)
		if err != nil {
			fmt.Println(pid, err)
			continue
		}
		t := time.Now()
		w, err := inject.PatchLibc(pid)
		if err != nil {
			fmt.Println(pid, "patch:", err)
			continue
		}
		fmt.Println("patched", pid, w.Sites, "waits,", w.Skipped, "skipped,", w.Moved, "threads moved, in", time.Since(t).Round(100*time.Microsecond))
		ps = append(ps, proc{h, w})
	}
	fmt.Println("READY")
	var total int64
	for {
		var x int64
		if n, _ := fmt.Scan(&x); n != 1 {
			return
		}
		total += x * 3600
		t := time.Now()
		for _, p := range ps {
			if err := p.h.SetTime(base.Add(time.Duration(total) * time.Second)); err != nil {
				fmt.Println("set:", err)
			}
			if err := p.w.Jump(p.h, total, x*3600); err != nil {
				fmt.Println("jump:", err)
			}
		}
		fmt.Println("JUMPED", x, "hours in", time.Since(t).Round(100*time.Microsecond))
	}
}
