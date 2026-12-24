// Command postgres is a small service that keeps free trials in PostgreSQL. It asks both
// its own clock and the database's whether a trial is still active, as real services
// often do without meaning to.
package main

import (
	"database/sql"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"time"

	_ "github.com/lib/pq"
)

func main() {
	db, err := sql.Open("postgres", os.Getenv("DATABASE"))
	if err != nil {
		log.Fatal(err)
	}
	if _, err := db.Exec(`create table if not exists trials (name text primary key, ends timestamptz not null)`); err != nil {
		log.Fatal(err)
	}

	http.HandleFunc("POST /trials/{name}", func(w http.ResponseWriter, r *http.Request) {
		length, err := time.ParseDuration(r.FormValue("for"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if _, err := db.Exec(`insert into trials values ($1, $2)`, r.PathValue("name"), time.Now().Add(length)); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})
	http.HandleFunc("GET /trials/{name}", func(w http.ResponseWriter, r *http.Request) {
		var ends time.Time
		var inDatabase bool
		row := db.QueryRow(`select ends, now() < ends from trials where name = $1`, r.PathValue("name"))
		if err := row.Scan(&ends, &inDatabase); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		fmt.Fprintf(w, "service: %s, database: %s", state(time.Now().Before(ends)), state(inDatabase))
	})

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(l.Addr())
	log.Fatal(http.Serve(l, nil))
}

func state(active bool) string {
	if active {
		return "active"
	}
	return "expired"
}
