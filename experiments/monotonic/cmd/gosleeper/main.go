// Command gosleeper waits in every way a Go service does, for hours, and says what woke.
// With "busy" it also serves requests and makes garbage; with "idle" nothing else runs.
package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"sync/atomic"
	"time"
)

const H = time.Hour

func main() {
	t0 := time.Now()
	out := make(chan string, 100)
	done := func(n string, f func()) { go func() { f(); out <- n }() }
	done("Sleep(24h)", func() { time.Sleep(24 * H) })
	done("Timer(23h)", func() { <-time.NewTimer(23 * H).C })
	done("AfterFunc(22h)", func() { c := make(chan int); time.AfterFunc(22*H, func() { close(c) }); <-c })
	done("ctx(20h)", func() { c, f := context.WithTimeout(context.Background(), 20*H); defer f(); <-c.Done() })
	done("ticker(1h)", func() {
		t := time.NewTicker(H)
		<-t.C
		n := 1
		for {
			select {
			case <-t.C:
				n++
				continue
			case <-time.After(100 * time.Millisecond):
			}
			break
		}
		if n > 2 {
			panic(n)
		}
	})
	done("Sleep(26h)EARLY", func() { time.Sleep(26 * H) })
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	done("conn deadline(5h)", func() {
		c, _ := net.Dial("tcp", l.Addr().String())
		c.SetReadDeadline(time.Now().Add(5 * H))
		c.Read(make([]byte, 1))
	})
	go func() {
		for {
			c, e := l.Accept()
			if e != nil {
				return
			}
			_ = c
		}
	}()
	l2, _ := net.Listen("tcp", "127.0.0.1:0")
	go http.Serve(l2, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") }))
	var bad, reqs, back atomic.Int64
	if len(os.Args) > 1 && os.Args[1] == "busy" { // busy: garbage, requests, spinning
		for range 4 {
			go func() {
				var s [][]byte
				for {
					s = append(s, make([]byte, 1<<14))
					if len(s) > 2000 {
						s = nil
					}
					runtime.Gosched()
				}
			}()
		}
		go func() {
			cl := &http.Client{Timeout: 10 * time.Second}
			for {
				r, e := cl.Get("http://" + l2.Addr().String())
				if e != nil {
					bad.Add(1)
				} else {
					io.ReadAll(r.Body)
					r.Body.Close()
					reqs.Add(1)
				}
			}
		}()
	}
	for range 4 {
		if len(os.Args) > 1 && os.Args[1] == "idle" {
			break
		}
		go func() {
			p := time.Now()
			for {
				n := time.Now()
				if n.Sub(p) < 0 {
					back.Add(1)
				}
				p = n
				time.Sleep(50 * time.Microsecond)
			}
		}()
	}
	fmt.Println("ready", runtime.Version())
	n := 0
	for n < 6 { // all but the 26 h sleep, for a jump of 25 h
		s := <-out
		n++
		fmt.Println("WOKE", s)
	}
	// real speed again?
	r0 := time.Now()
	time.Sleep(200 * time.Millisecond)
	select {
	case s := <-out:
		fmt.Println("WOKE", s, "TOO EARLY")
	default:
	}
	fmt.Printf("DONE sleep200ms=%v elapsed=%v wall=%s back=%d reqs=%d failed=%d\n", time.Since(r0).Round(10*time.Millisecond), time.Since(t0).Round(H), time.Now().UTC().Format("2006-01-02"), back.Load(), reqs.Load(), bad.Load())
	time.Sleep(H)
}
