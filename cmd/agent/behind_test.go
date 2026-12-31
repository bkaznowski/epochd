//go:build linux

package main

import (
	"errors"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/internal/agentpb"
)

// A process that did not take a change of the clock gets it from a later sync pass.
func TestAProcessThatMissedAChangeIsTriedAgain(t *testing.T) {
	setup := func(t *testing.T) (agentpb.AgentServiceClient, *server, *fakeInjector, string) {
		inj := newFakeInjector()
		inj.setContainer(testContainer, 100, 101)
		c, svc := startServerWith(t, inj)
		return c, svc, inj, injectContainer(t, c, false)
	}
	failing := func(h *fakeHook, err error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.setErr = err
	}
	state := func(h *fakeHook) (time.Time, bool) {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.last, h.frozen
	}
	near := func(t *testing.T, h *fakeHook, want time.Time) {
		t.Helper()
		if got, _ := state(h); got.Sub(want).Abs() > 10*time.Second {
			t.Errorf("pid %d is at %v, want about %v", h.pid, got, want)
		}
	}
	first, second := time.Unix(2_000_000_000, 0), time.Unix(2_100_000_000, 0)
	broken := errors.New("not now")

	t.Run("one of two", func(t *testing.T) {
		c, svc, inj, id := setup(t)
		failing(inj.hook(101), broken)
		if err := setTime(t, c, id, second, false); err != nil {
			t.Fatal(err)
		}
		svc.syncAll(t.Context()) // it still fails, and must stay on the list
		near(t, inj.hook(101), first)
		failing(inj.hook(101), nil)
		svc.syncAll(t.Context())
		near(t, inj.hook(100), second)
		near(t, inj.hook(101), second)

		sets := 0
		inj.hook(101).onSet = func() { sets++ }
		svc.syncAll(t.Context())
		if sets != 0 {
			t.Error("the clock was set again once it was right")
		}
	})
	t.Run("frozen", func(t *testing.T) {
		c, svc, inj, id := setup(t)
		failing(inj.hook(101), broken)
		if err := setTime(t, c, id, second, true); err != nil {
			t.Fatal(err)
		}
		failing(inj.hook(101), nil)
		svc.syncAll(t.Context())
		if got, frozen := state(inj.hook(101)); !got.Equal(second) || !frozen {
			t.Errorf("the process is at %v (frozen %v), want it frozen at %v", got, frozen, second)
		}
	})
	t.Run("a reset", func(t *testing.T) {
		c, svc, inj, id := setup(t)
		failing(inj.hook(101), broken)
		if _, err := c.Reset(t.Context(), &agentpb.ResetRequest{HandleId: id}); err == nil {
			t.Error("Reset did not say that a process stayed on the fake clock")
		}
		failing(inj.hook(101), nil)
		svc.syncAll(t.Context())
		near(t, inj.hook(101), time.Now())
	})
}
