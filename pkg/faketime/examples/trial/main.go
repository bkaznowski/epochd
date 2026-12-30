// Command trial is a small service that gives each user a 14-day trial.
package main

import (
	"fmt"
	"log"
	"net"
	"net/http"
	"sync"
	"time"
)

func main() {
	var trials sync.Map
	http.HandleFunc("/start", func(w http.ResponseWriter, r *http.Request) {
		trials.Store(r.FormValue("user"), time.Now().UTC().Round(0).AddDate(0, 0, 14))
	})
	http.HandleFunc("/trial", func(w http.ResponseWriter, r *http.Request) {
		ends, _ := trials.Load(r.FormValue("user"))
		if now := time.Now(); ends != nil && now.Before(ends.(time.Time)) {
			fmt.Fprint(w, "active")
			return
		}
		fmt.Fprint(w, "expired")
	})
	http.HandleFunc("/date", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, time.Now().UTC().Format("2 January 2006"))
	})
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(l.Addr())
	log.Fatal(http.Serve(l, nil))
}
