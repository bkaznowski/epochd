//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/internal/agentpb"
	"github.com/bkaznowski/epochd/internal/inject"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// What happens when a process, a caller or a whole container disappears between two steps.

// ---------------------------------------------------------------------------
// A pid that now belongs to someone else
// ---------------------------------------------------------------------------

// Once a container has exited, its pids go to processes that have nothing to do with it.
// They carry no hooks, which looks just like a process of the container that exec'd.
func TestAReusedPidIsNeverHooked(t *testing.T) {
	calls := map[string]func(c agentpb.AgentServiceClient, id string) error{
		"SetTime": func(c agentpb.AgentServiceClient, id string) error {
			_, err := c.SetTime(context.Background(), &agentpb.SetTimeRequest{HandleId: id, TargetTime: timestamppb.New(time.Unix(3_000_000_000, 0))})
			return err
		},
		"Reset": func(c agentpb.AgentServiceClient, id string) error {
			_, err := c.Reset(context.Background(), &agentpb.ResetRequest{HandleId: id})
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			inj := newFakeInjector()
			inj.setContainer(testContainer, 100)
			c, _ := startServerWith(t, inj)
			id := injectContainer(t, c, true)

			inj.removeContainer(testContainer)
			inj.hook(100).setErr = inject.ErrHooksLost
			before := len(inj.injections)

			// NOT_FOUND is what tells the controller that the container is gone.
			wantCode(t, name+" on a container that is gone", call(c, id), codes.NotFound)
			if got := inj.injections[before:]; len(got) != 0 {
				t.Errorf("hooked %v, which are not the container's", got)
			}
		})
	}
}

// The rest of the container is still there, and only one of its pids was reused.
func TestAReusedPidIsDroppedAndTheRestUpdated(t *testing.T) {
	inj := newFakeInjector()
	inj.setContainer(testContainer, 100, 101)
	c, _ := startServerWith(t, inj)
	id := injectContainer(t, c, true)

	inj.setContainer(testContainer, 100)
	inj.hook(101).setErr = inject.ErrHooksLost
	before := len(inj.injections)
	at := time.Unix(3_000_000_000, 0)
	if err := setTime(t, c, id, at, true); err != nil {
		t.Fatal(err)
	}
	if got := inj.injections[before:]; len(got) != 0 {
		t.Errorf("hooked %v, which are not the container's", got)
	}
	if got, _ := inj.hook(100).lastTime(); !got.Equal(at) {
		t.Errorf("pid 100 reads %v, want %v", got, at)
	}
	st, err := c.Status(context.Background(), &agentpb.StatusRequest{HandleId: id})
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Pids) != 1 || st.Pids[0] != 100 {
		t.Errorf("pids = %v, want just 100", st.Pids)
	}
}

// A process can exit, and its pid be reused, after the container's processes were listed.
func TestInjectChecksAPidAgainJustBeforeHookingIt(t *testing.T) {
	inj := newFakeInjector()
	inj.setContainer(testContainer, 100, 101)
	inj.onInject = func(int) { inj.setContainer(testContainer, 100) }
	c, _ := startServerWith(t, inj)
	injectContainer(t, c, true)
	if len(inj.injections) != 1 || inj.hook(101) != nil {
		t.Errorf("injected %v, want only 100: 101 left the container in the meantime", inj.injections)
	}
}

func TestSyncForgetsTheProcessesOfAContainerThatIsGone(t *testing.T) {
	inj := newFakeInjector()
	inj.setContainer(testContainer, 100, 101)
	c, svc := startServerWith(t, inj)
	entry, err := svc.lookupHandle(injectContainer(t, c, true))
	if err != nil {
		t.Fatal(err)
	}
	inj.removeContainer(testContainer)
	inj.hook(100).verifyErr = inject.ErrHooksLost // reused
	inj.hook(101).verifyErr = unix.ESRCH          // not yet
	svc.syncAll(context.Background())
	if len(entry.procs) != 0 {
		t.Errorf("the handle still holds %v", pidList(entry.procs))
	}
}

// ---------------------------------------------------------------------------
// A caller that gave up
// ---------------------------------------------------------------------------

func injectRequest(at time.Time) *agentpb.InjectRequest {
	return &agentpb.InjectRequest{ContainerId: testContainer, TargetTime: timestamppb.New(at), Freeze: true}
}

// Nobody learns the handle of an Inject whose caller timed out, so it must not leave
// anything behind.
func TestInjectIsTakenBackWhenTheCallerGaveUp(t *testing.T) {
	for _, last := range []int{100, 102} { // part of the way, and with everything hooked
		t.Run(fmt.Sprint("after ", last), func(t *testing.T) {
			inj := newFakeInjector()
			inj.setContainer(testContainer, 100, 101, 102)
			_, svc := startServerWith(t, inj)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var child *fakeHook
			inj.onInject = func(pid int) {
				if pid == last {
					child = inj.fork(testContainer, pid, 200)
					cancel()
				}
			}

			_, err := svc.Inject(ctx, injectRequest(time.Unix(2_000_000_000, 0)))
			wantCode(t, "Inject whose caller gave up", err, codes.Canceled)
			if n := len(svc.snapshot()); n != 0 {
				t.Errorf("%d handles were kept", n)
			}
			for _, pid := range inj.injections {
				if !inj.hook(pid).isUninstalled() {
					t.Errorf("pid %d kept its hooks", pid)
				}
			}
			if !child.isUninstalled() {
				t.Error("a process forked in the meantime kept its hooks")
			}
			if last == 100 && len(inj.injections) != 1 {
				t.Errorf("went on hooking after the caller gave up: %v", inj.injections)
			}

			before := len(inj.injections)
			inj.setContainer(testContainer, 100, 101, 102, 200, 201)
			svc.syncAll(context.Background())
			if got := inj.injections[before:]; len(got) != 0 {
				t.Errorf("sync hooked %v for an Inject that failed", got)
			}
		})
	}
}

// If the container was on a fake clock already, that is what it goes back to: the
// handle it has believes in it.
func TestInjectTakenBackLeavesTheEarlierHandlesClock(t *testing.T) {
	inj := newFakeInjector()
	inj.setContainer(testContainer, 100, 101)
	c, svc := startServerWith(t, inj)
	first, err := svc.lookupHandle(injectContainer(t, c, true))
	if err != nil {
		t.Fatal(err)
	}
	want, _ := inj.hook(100).lastTime()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inj.onInject = func(int) { cancel() }
	_, err = svc.Inject(ctx, injectRequest(time.Unix(3_000_000_000, 0)))
	wantCode(t, "Inject whose caller gave up", err, codes.Canceled)

	for _, pid := range []int{100, 101} {
		h := inj.hook(pid)
		if got, frozen := h.lastTime(); !got.Equal(want) || !frozen || h.isUninstalled() {
			t.Errorf("pid %d reads %v (frozen %v, uninstalled %v), want %v as before", pid, got, frozen, h.isUninstalled(), want)
		}
	}
	if first.stopped {
		t.Error("the earlier handle was superseded by an Inject that failed")
	}
}

// A caller that timed out tries again at once, while the first call is still at work.
// Taking that one back must not undo the second.
func TestInjectsOfOneContainerDoNotOverlap(t *testing.T) {
	inj := newFakeInjector()
	inj.setContainer(testContainer, 100)
	_, svc := startServerWith(t, inj)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started, goOn := make(chan struct{}), make(chan struct{})
	inj.onInject = func(int) {
		inj.onInject = nil // the second call is not held up
		close(started)
		<-goOn
	}
	firstErr, secondErr := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := svc.Inject(ctx, injectRequest(time.Unix(2_000_000_000, 0)))
		firstErr <- err
	}()
	<-started
	cancel()

	// One that gives up while it waits does not hold anything up.
	gaveUp, cancel2 := context.WithCancel(context.Background())
	cancel2()
	_, err := svc.Inject(gaveUp, injectRequest(time.Unix(2_000_000_000, 0)))
	wantCode(t, "Inject whose caller gave up waiting", err, codes.Canceled)

	at := time.Unix(3_000_000_000, 0)
	go func() {
		_, err := svc.Inject(context.Background(), injectRequest(at))
		secondErr <- err
	}()
	// Without the lock the second call finishes now, before the first is taken back.
	select {
	case err := <-secondErr:
		t.Errorf("the second Inject did not wait for the first (err %v)", err)
		secondErr <- err
	case <-time.After(100 * time.Millisecond):
	}
	close(goOn)
	wantCode(t, "the first Inject", <-firstErr, codes.Canceled)
	if err := <-secondErr; err != nil {
		t.Fatal(err)
	}
	h := inj.hook(100)
	if got, _ := h.lastTime(); !got.Equal(at) || h.isUninstalled() {
		t.Errorf("reads %v (uninstalled %v), want the second call's %v", got, h.isUninstalled(), at)
	}
}

// ---------------------------------------------------------------------------
// Shutdown
// ---------------------------------------------------------------------------

func wantRealTime(t *testing.T, what string, h *fakeHook) {
	t.Helper()
	if got, frozen := h.lastTime(); frozen || time.Since(got).Abs() > time.Hour {
		t.Errorf("%s reads %v (frozen %v), want the real time", what, got.UTC(), frozen)
	}
}

// A fork has its own copy of the fake time, whether it was made before the shutdown or
// in the middle of it.
func TestDrainResetsProcessesForkedSinceTheLastPass(t *testing.T) {
	inj := newFakeInjector()
	inj.setContainer(testContainer, 100, 101)
	c, svc := startServerWith(t, inj)
	injectContainer(t, c, true)

	early := inj.fork(testContainer, 100, 200)
	var late, later *fakeHook
	inj.hook(100).onSet = func() {
		inj.hook(100).onSet = nil
		late = inj.fork(testContainer, 101, 201) // 101 is still on the fake time
	}
	early.onSet = func() {
		early.onSet = nil
		later = inj.fork(testContainer, 201, 202) // and so is 201, which is next
	}
	svc.drain(context.Background())

	wantRealTime(t, "the parent", inj.hook(100))
	wantRealTime(t, "a process forked before", early)
	wantRealTime(t, "a process forked during the shutdown", late)
	wantRealTime(t, "a process forked by a fork", later)
}

// ---------------------------------------------------------------------------
// Release
// ---------------------------------------------------------------------------

// A process that exec'd or exited since the last pass has no hooks to take out. If that
// counted as a failure the handle would stay, and every retry fail in the same way.
func TestReleaseCopesWithAProcessThatLostItsHooks(t *testing.T) {
	lost := map[string]error{
		"exec'd": inject.ErrHooksLost,
		"exited": fmt.Errorf("process_vm_readv: %w", unix.ESRCH),
	}
	for name, gone := range lost {
		t.Run(name+" before", func(t *testing.T) {
			testReleaseGone(t, func(h *fakeHook) {
				h.verifyErr = gone
				h.uninstallErr = errors.New("PTRACE_POKETEXT: input/output error")
			})
		})
		t.Run(name+" during", func(t *testing.T) {
			testReleaseGone(t, func(h *fakeHook) { h.uninstallErr = gone })
		})
	}
}

func testReleaseGone(t *testing.T, lose func(*fakeHook)) {
	inj := newFakeInjector()
	inj.setContainer(testContainer, 100, 101)
	c, svc := startServerWith(t, inj)
	id := injectContainer(t, c, false)
	lose(inj.hook(101))

	if _, err := c.Release(context.Background(), &agentpb.ReleaseRequest{HandleId: id}); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if !inj.hook(100).isUninstalled() {
		t.Error("the other process kept its hooks")
	}
	if n := len(svc.snapshot()); n != 0 {
		t.Errorf("%d handles are left", n)
	}
}

// ---------------------------------------------------------------------------
// Sync
// ---------------------------------------------------------------------------

// Listing the node's processes is the costly part of a pass, and does not depend on the
// container.
func TestSyncListsTheProcessesOnceForAllHandles(t *testing.T) {
	inj := newFakeInjector()
	c, svc := startServerWith(t, inj)
	const containers = 5
	for i := range containers {
		id := fmt.Sprintf("containerd://%020d", i)
		inj.setContainer(id, 100+i)
		if _, err := c.Inject(context.Background(), &agentpb.InjectRequest{ContainerId: id, TargetTime: timestamppb.New(time.Unix(2e9, 0))}); err != nil {
			t.Fatal(err)
		}
		inj.setContainer(id, 100+i, 200+i)
	}
	inj.listings = 0
	svc.syncAll(context.Background())
	if inj.listings != 1 {
		t.Errorf("a pass over %d handles listed the node's processes %d times, want once", containers, inj.listings)
	}
	for i := range containers {
		if inj.hook(200+i) == nil {
			t.Errorf("pid %d, new in container %d, was not hooked", 200+i, i)
		}
	}
}
