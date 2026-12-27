// Command gojump starts a Go program and jumps its date and monotonic clock, then sends each
// thread SIGURG so that the runtime looks at its timers: gojump SIGNALS HOURS COMMAND...
package main

import (
	"bufio"
	"fmt"
	"github.com/bkaznowski/epochd/pkg/inject"
	"golang.org/x/sys/unix"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

func main() {
	nsig, _ := strconv.Atoi(os.Args[1])
	hrs, _ := strconv.Atoi(os.Args[2])
	c := exec.Command(os.Args[3], os.Args[4:]...)
	p, _ := c.StdoutPipe()
	c.Stderr = os.Stderr
	if e := c.Start(); e != nil {
		panic(e)
	}
	defer c.Process.Kill()
	sc := bufio.NewScanner(p)
	sc.Scan()
	ver := sc.Text()
	base := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	h, e := inject.InjectAtTime(c.Process.Pid, base)
	if e != nil {
		panic(e)
	}
	time.Sleep(100 * time.Millisecond)
	t := time.Now()
	d := time.Duration(hrs) * time.Hour
	if e := h.JumpMono(int64(hrs) * 3600); e != nil {
		panic(e)
	}
	if e := h.SetTime(base.Add(d)); e != nil {
		panic(e)
	}
	for i := range nsig {
		if i > 0 {
			time.Sleep(time.Duration(i) * time.Millisecond)
		}
		inject.SignalThreads(c.Process.Pid, unix.SIGURG)
	}
	got := make(chan string)
	go func() {
		for sc.Scan() {
			got <- sc.Text()
		}
		close(got)
	}()
	var woke []string
	last := time.Duration(0)
	to := time.After(4 * time.Second)
	for {
		select {
		case l, ok := <-got:
			if !ok {
				fmt.Println("DIED", ver, woke, c.Wait())
				return
			}
			if strings.HasPrefix(l, "WOKE") {
				last = time.Since(t)
				woke = append(woke, l[5:])
				continue
			}
			if strings.HasPrefix(l, "DONE") {
				fmt.Println("OK", ver, "all woke in", last.Round(100*time.Microsecond), l)
				if os.Getenv("V") != "" {
					fmt.Println("  ", woke)
				}
				return
			}
		case <-to:
			fmt.Println("STUCK", ver, len(woke), woke)
			return
		}
	}
}
