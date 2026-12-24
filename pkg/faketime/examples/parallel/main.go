// Command parallel is a small service that several tests share: it keeps free trials, and
// says whether one is still active.
package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"sync"
	"time"
)

func main() {
	var mu sync.Mutex
	ends := map[string]time.Time{}

	http.HandleFunc("POST /trials/{user}", func(w http.ResponseWriter, r *http.Request) {
		length, err := time.ParseDuration(r.FormValue("for"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		ends[r.PathValue("user")] = time.Now().Add(length).Round(0) // as if read from a database
	})
	http.HandleFunc("GET /trials/{user}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if time.Now().Before(ends[r.PathValue("user")]) {
			fmt.Fprint(w, "active")
		} else {
			fmt.Fprint(w, "expired")
		}
	})

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(l.Addr())
	fmt.Fprintln(os.Stderr, http.Serve(l, nil))
}
