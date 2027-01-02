//go:build linux && (amd64 || arm64)

package faketime

import (
	"sync"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/internal/inject"
)

// Exec re-injection swaps a handle's backend while callers may be reading it.
// Run under -race: set and PID must take the same lock as the swap.
func TestHandleBackendSwapIsRaceFree(t *testing.T) {
	h := newHandle(&inject.Handle{PID: 1}, clockAt(time.Now(), false))

	var wg sync.WaitGroup
	stop := make(chan struct{})

	wg.Add(1)
	go func() { // what childTracker.handleExec does after an exec
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			h.mu.Lock()
			h.h = &inject.Handle{PID: 1}
			h.mu.Unlock()
		}
	}()

	for i := 0; i < 2000; i++ {
		// The writes target PID 1's address 0 and fail; only the access pattern matters.
		_ = h.set(clockAt(time.Now(), false))
		_ = h.set(clockAt(time.Now(), true))
		_ = h.PID()
	}
	close(stop)
	wg.Wait()
}
