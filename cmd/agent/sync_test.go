//go:build linux

package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/internal/agentpb"
	"github.com/bkaznowski/epochd/internal/inject"
)

func TestSyncPutsNewProcessesOnTheHandlesClock(t *testing.T) {
	for _, freeze := range []bool{false, true} {
		inj := newFakeInjector()
		inj.setContainer(testContainer, 100)
		c, svc := startServerWith(t, inj)
		injectContainer(t, c, freeze)
		want, _ := inj.hook(100).lastTime()

		inj.setContainer(testContainer, 100, 200)
		svc.syncAll(context.Background())

		h := inj.hook(200)
		if h == nil {
			t.Fatalf("freeze=%v: the new process was not hooked", freeze)
		}
		got, frozen := h.lastTime()
		if frozen != freeze {
			t.Errorf("freeze=%v: new process has frozen=%v", freeze, frozen)
		}
		// A frozen clock is the same instant; an advancing one has run on a little.
		if d := got.Sub(want); d < 0 || d > 5*time.Second || (freeze && d != 0) {
			t.Errorf("freeze=%v: new process is %v from the handle's clock", freeze, d)
		}

		before := len(inj.injections)
		svc.syncAll(context.Background())
		if len(inj.injections) != before {
			t.Errorf("a second pass injected again: %v", inj.injections[before:])
		}
	}
}

func TestSyncReinjectsAProcessThatExecd(t *testing.T) {
	inj := newFakeInjector()
	inj.setContainer(testContainer, 100, 101)
	c, svc := startServerWith(t, inj)
	injectContainer(t, c, false)

	old := inj.hook(101)
	old.verifyErr = inject.ErrHooksLost
	svc.syncAll(context.Background())

	if inj.hook(101) == old {
		t.Error("the process that exec'd was not hooked again")
	}
}

func TestSyncGivesUpOnAProcessItCannotHook(t *testing.T) {
	inj := newFakeInjector()
	inj.setContainer(testContainer, 100)
	c, svc := startServerWith(t, inj)
	injectContainer(t, c, false)

	inj.injectErr[200] = errors.New("refused")
	inj.setContainer(testContainer, 100, 200)
	before := len(inj.injections)
	for range 10 {
		svc.syncAll(context.Background())
	}
	if n := len(inj.injections) - before; n != maxHookAttempts {
		t.Errorf("tried %d times, want %d", n, maxHookAttempts)
	}
}

// After Reset only processes that still carry a copy of the hooks matter.
func TestSyncAfterResetDoesNotHookCleanProcesses(t *testing.T) {
	inj := newFakeInjector()
	inj.setContainer(testContainer, 100)
	c, svc := startServerWith(t, inj)
	id := injectContainer(t, c, false)
	if _, err := c.Reset(context.Background(), &agentpb.ResetRequest{HandleId: id}); err != nil {
		t.Fatal(err)
	}

	inj.setContainer(testContainer, 100, 200)
	before := len(inj.injections)
	svc.syncAll(context.Background())
	if len(inj.injections) != before || inj.hook(200) != nil {
		t.Error("a clean process was hooked after Reset")
	}
}

func TestSyncLeavesAReleasedOrSupersededHandleAlone(t *testing.T) {
	inj := newFakeInjector()
	inj.setContainer(testContainer, 100)
	c, svc := startServerWith(t, inj)

	released := injectContainer(t, c, false)
	entry, err := svc.lookupHandle(released)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Release(context.Background(), &agentpb.ReleaseRequest{HandleId: released}); err != nil {
		t.Fatal(err)
	}
	inj.setContainer(testContainer, 100, 200)
	before := len(inj.injections)
	svc.sync(entry, inj.pids) // as a pass that had already listed the handle would
	if len(inj.injections) != before {
		t.Error("a released handle hooked a process")
	}

	first, err := svc.lookupHandle(injectContainer(t, c, false))
	if err != nil {
		t.Fatal(err)
	}
	injectContainer(t, c, true)
	if !first.stopped {
		t.Error("the older handle of the container still syncs")
	}
}
