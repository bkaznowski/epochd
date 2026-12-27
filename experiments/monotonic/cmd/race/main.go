// Command race patches many programs right after another stop, and counts threads left behind.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"

	"github.com/bkaznowski/epochd/pkg/inject"
)

func main() {
	n, _ := strconv.Atoi(os.Args[1])
	var mu sync.Mutex
	var wg sync.WaitGroup
	early, left, runs := 0, 0, 0
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < n; i++ {
				c := exec.Command("python3", "-c", "import threading,time\nfor _ in range(8): threading.Thread(target=lambda:threading.Event().wait(72000)).start()\ntime.sleep(72000)")
				if err := c.Start(); err != nil {
					panic(err)
				}
				time.Sleep(250 * time.Millisecond)
				_, err := inject.InjectAtTime(c.Process.Pid, time.Now())
				w, err2 := inject.PatchLibc(c.Process.Pid)
				if err != nil || err2 != nil {
					fmt.Println(err, err2)
				} else {
					mu.Lock()
					runs++
					early += w.Early
					left += 9 - w.Moved
					mu.Unlock()
				}
				c.Process.Kill()
				c.Wait()
			}
		}()
	}
	wg.Wait()
	fmt.Println("programs", runs, "threads left behind", left, "of", runs*9, "caught early", early)
}
