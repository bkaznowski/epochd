// Command clockskew is a service that issues login tokens and checks them. Run two copies,
// one to issue and one to check, and it matters whether their clocks agree.
package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Both copies know the key. A real service would not have it in its source.
var key = []byte("an example key")

const lifetime = time.Hour

// issue makes a token that is valid from now on, for an hour.
func issue(now time.Time) string {
	from := strconv.FormatInt(now.Unix(), 10)
	return from + "." + sign(from)
}

// check says whether a token is valid now. leeway is how far the clock of the service that
// issued it may be from this one's.
func check(token string, now time.Time, leeway time.Duration) string {
	from, signature, _ := strings.Cut(token, ".")
	seconds, err := strconv.ParseInt(from, 10, 64)
	if err != nil || !hmac.Equal([]byte(signature), []byte(sign(from))) {
		return "not a token of ours"
	}
	start := time.Unix(seconds, 0)
	switch {
	case now.Add(leeway).Before(start):
		return "not valid yet"
	case now.Add(-leeway).After(start.Add(lifetime)):
		return "expired"
	}
	return "valid"
}

func sign(s string) string {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(s))
	return hex.EncodeToString(h.Sum(nil))
}

func main() {
	leeway := flag.Duration("leeway", 0, "how far apart the clocks of two services may be")
	flag.Parse()

	http.HandleFunc("GET /issue", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, issue(time.Now()))
	})
	http.HandleFunc("GET /check/{token}", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, check(r.PathValue("token"), time.Now(), *leeway))
	})

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(l.Addr())
	log.Fatal(http.Serve(l, nil))
}
