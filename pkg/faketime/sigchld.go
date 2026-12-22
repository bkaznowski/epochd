//go:build linux && (amd64 || arm64)

package faketime

import (
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

// How a tracker waits for something to happen.
//
// The kernel sends the tracer a SIGCHLD whenever one of its tracees stops (a ptrace
// stop: a fork, exec, signal or exit) and whenever a child changes state. A tracker
// used to find out by polling every tracked pid every 5 ms, which cost about 1% of a
// CPU per idle tracked process (40 of them used half a core doing nothing) and made
// each stop wait up to 5 ms to be noticed: three stops per fork and exec made a
// tracked fork+exec about 18 ms, against 0.1 ms untracked.
//
// Now the loop sleeps until SIGCHLD arrives (or the next stray sweep is due, or it is
// asked to stop), then polls exactly as before. It still polls each pid by itself
// rather than waiting on -1, for the reason given in watchLoop: a wildcard wait would
// take events belonging to another tracker's tracee. The signal is only a doorbell.
//
// A standard signal that arrives while one is already pending is merged with it, so a
// doorbell can stand for several events; the loop drains every pid after each one,
// which makes that harmless. The tick below bounds the damage if a doorbell is ever
// lost.

// fallbackTick is the longest a tracker sleeps without a doorbell.
const fallbackTick = 100 * time.Millisecond

// pollInterval is how often a tracker polls when SIGCHLD cannot be relied on.
const pollInterval = 5 * time.Millisecond

// chldHub turns the process's SIGCHLD into a wake-up for every subscribed tracker.
// os/signal delivers to any number of channels, but one subscription per tracker would
// mean a signal.Notify per tracker; this keeps it to one.
type chldHub struct {
	mu   sync.Mutex
	subs map[chan struct{}]struct{}
	sig  chan os.Signal
}

var hub chldHub

// subscribe returns a channel that receives a value (never blocking the sender;
// values merge) each time the process gets SIGCHLD, and a function that ends the
// subscription. reliable is false if SIGCHLD is ignored in this process, in which
// case no doorbell will ever ring and the caller must poll.
func (h *chldHub) subscribe() (wake <-chan struct{}, cancel func(), reliable bool) {
	if signal.Ignored(syscall.SIGCHLD) {
		return nil, func() {}, false
	}
	ch := make(chan struct{}, 1)

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.subs == nil {
		h.subs = make(map[chan struct{}]struct{})
	}
	if len(h.subs) == 0 {
		h.sig = make(chan os.Signal, 16)
		signal.Notify(h.sig, syscall.SIGCHLD)
		go h.dispatch(h.sig)
	}
	h.subs[ch] = struct{}{}

	return ch, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.subs, ch)
		if len(h.subs) == 0 {
			signal.Stop(h.sig) // after this nothing sends on it, so closing is safe
			close(h.sig)
		}
	}, true
}

func (h *chldHub) dispatch(sig chan os.Signal) {
	for range sig {
		h.mu.Lock()
		for ch := range h.subs {
			select {
			case ch <- struct{}{}:
			default: // one is already waiting to be read
			}
		}
		h.mu.Unlock()
	}
}

// idle sleeps until there is likely something to do: a doorbell, the stray sweep
// being due, shutdown, or (without doorbells) the poll interval.
func (c *ChildTracker) idle(wake <-chan struct{}, reliable bool, nextSweep time.Time) {
	d := pollInterval
	if reliable {
		d = time.Until(nextSweep)
		if d > fallbackTick {
			d = fallbackTick
		}
	}
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-wake:
	case <-c.done:
	case <-t.C:
	}
}
