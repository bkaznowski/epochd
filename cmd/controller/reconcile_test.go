package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/pkg/api"

	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/cache"
)

// agentsWithHandles is a pool that, like the real agents, gives each injection its own
// handle, forgets them all when restarted, and does not answer for a node that is down.
type agentsWithHandles struct {
	mockAgentPool
	mu      sync.Mutex
	handles map[string]string // the container of each handle
	clocks  map[string]setClock
	down    map[string]bool // by node
	next    int
	asked   []string // "node handle" of every GetStatus
	injects int
	onAsk   func() // called without mu
}

type setClock struct {
	shift  time.Duration // from now, rounded; zero is the real clock
	target time.Time
	freeze bool
}

func handlesFor(ctrl *controller) *agentsWithHandles {
	a := &agentsWithHandles{handles: map[string]string{}, clocks: map[string]setClock{}, down: map[string]bool{}}
	change := func(node, handle string, target time.Time, freeze, forget bool) error {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.down[node] {
			return errDown
		}
		id, ok := a.handles[handle]
		if !ok {
			return notFound("handle")
		}
		a.clocks[id] = setClock{time.Until(target).Round(time.Hour), target, freeze}
		if forget {
			delete(a.handles, handle)
		}
		return nil
	}
	a.injectFn = func(_ context.Context, node, id string, target time.Time, freeze bool) (string, error) {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.down[node] {
			return "", errDown
		}
		a.injects++
		a.next++
		handle := fmt.Sprintf("handle-%d", a.next)
		a.handles[handle] = id
		a.clocks[id] = setClock{time.Until(target).Round(time.Hour), target, freeze}
		return handle, nil
	}
	a.setTimeFn = func(_ context.Context, node, handle string, target time.Time, freeze bool) error {
		return change(node, handle, target, freeze, false)
	}
	a.resetFn = func(_ context.Context, node, handle string) error {
		return change(node, handle, time.Now(), false, false)
	}
	a.releaseFn = func(_ context.Context, node, handle string) error {
		return change(node, handle, time.Now(), false, true)
	}
	a.getStatusFn = func(_ context.Context, node, handle string) (*api.HandleStatus, error) {
		if a.onAsk != nil {
			a.onAsk()
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		a.asked = append(a.asked, node+" "+handle)
		switch {
		case a.down[node]:
			return nil, errDown
		case handle == "":
			return nil, grpcstatus.Error(codes.InvalidArgument, "handle_id is required")
		case a.handles[handle] == "":
			return nil, notFound("handle")
		}
		return &api.HandleStatus{}, nil
	}
	ctrl.agents = a
	return a
}

// restart is an agent that stops and starts again: it resets its containers and forgets
// their handles.
func (a *agentsWithHandles) restart() {
	a.mu.Lock()
	defer a.mu.Unlock()
	clear(a.handles)
	clear(a.clocks)
}

func (a *agentsWithHandles) clock(id string) setClock {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.clocks[id]
}

func (a *agentsWithHandles) faked(id string) bool { return a.clock(id).shift != 0 }

func (a *agentsWithHandles) setDown(node string, down bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.down[node] = down
}

// takeCounts returns the questions asked and injections made since the last call.
func (a *agentsWithHandles) takeCounts() (asked []string, injects int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	asked, injects = a.asked, a.injects
	a.asked, a.injects = nil, 0
	return asked, injects
}

// seePods stands in for the pod watcher's cache.
func seePods(t *testing.T, ctrl *controller, pods ...corev1.Pod) {
	t.Helper()
	ctrl.pods = cache.NewStore(cache.MetaNamespaceKeyFunc)
	for i := range pods {
		if err := ctrl.pods.Add(&pods[i]); err != nil {
			t.Fatal(err)
		}
	}
}

func onNode(p corev1.Pod, ip string) corev1.Pod {
	p.Status.HostIP = ip
	return p
}

func TestContainersAreFakedAgainAfterAnAgentRestart(t *testing.T) {
	for _, freeze := range []bool{false, true} {
		t.Run(fmt.Sprintf("freeze=%v", freeze), func(t *testing.T) {
			a, b := podOf("a", "web", "main="+idA), podOf("b", "web", "main="+idB)
			ctrl, _, k8s := newestController(t, a, b)
			withStore(ctrl, k8s)
			agents := handlesFor(ctrl)
			seePods(t, ctrl, a, b)
			s := mustCreate(t, ctrl, "app=web", freeze)
			before := agents.clock(idA)

			agents.takeCounts()
			ctrl.reconcile(t.Context())
			if asked, n := agents.takeCounts(); len(asked) != 2 || n != 0 {
				t.Fatalf("with nothing wrong: %d questions and %d injections, want 2 and 0", len(asked), n)
			}

			agents.restart()
			ctrl.reconcile(t.Context())
			for _, id := range []string{idA, idB} {
				got := agents.clock(id)
				if got.shift != 24*time.Hour || got.freeze != freeze || (freeze && !got.target.Equal(before.target)) {
					t.Errorf("%s has the clock %+v, want again %+v", id, got, before)
				}
			}
			got, err := ctrl.getTimeshift(s.id)
			if err != nil {
				t.Fatal(err)
			}
			saved := savedState(t, k8s)
			for _, h := range got.handles {
				if agents.handles[h.agentHandle] != h.containerID {
					t.Errorf("%s is listed with the handle %s, which its agent does not have", h.pod, h.agentHandle)
				}
				if !strings.Contains(saved, `"`+h.agentHandle+`"`) {
					t.Errorf("the new handle of %s was not saved", h.pod)
				}
			}
			agents.takeCounts()
			ctrl.reconcile(t.Context())
			if _, n := agents.takeCounts(); n != 0 {
				t.Errorf("the next pass injected %d containers again", n)
			}
		})
	}
}

func TestTheReconcilerRunsUntilItsContextEnds(t *testing.T) {
	ctrl, _, _ := newestController(t, podOf("a", "web", "main="+idA))
	agents := handlesFor(ctrl)
	mustCreate(t, ctrl, "app=web", false)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctrl.startPodWatcher(ctx)
	ctrl.startReconciler(ctx, 5*time.Millisecond)
	for range 2 {
		agents.restart()
		eventually(t, "putting the container back on its clock", func() bool { return agents.faked(idA) })
	}
	cancel()
	ctrl.waitBackground(t.Context())
}

// What happens to a timeshift between asking the agents and acting on the answer counts.
func TestReconcileActsOnTheStateOfNow(t *testing.T) {
	setup := func(t *testing.T) (*controller, *agentsWithHandles, *timeshift) {
		a := podOf("a", "web", "main="+idA)
		ctrl, _, _ := newestController(t, a)
		agents := handlesFor(ctrl)
		seePods(t, ctrl, a)
		s := mustCreate(t, ctrl, "app=web", false)
		agents.restart()
		return ctrl, agents, s
	}
	t.Run("deleted", func(t *testing.T) {
		ctrl, agents, s := setup(t)
		agents.onAsk = func() {
			if err := ctrl.deleteTimeshift(t.Context(), s.id); err != nil {
				t.Error(err)
			}
		}
		ctrl.reconcile(t.Context())
		if agents.faked(idA) {
			t.Error("a container of a deleted timeshift was put back on the fake clock")
		}
	})
	t.Run("updated", func(t *testing.T) {
		ctrl, agents, s := setup(t)
		agents.onAsk = func() {
			if _, err := ctrl.updateTimeshift(t.Context(), s.id, time.Now().Add(100*time.Hour), false); err != nil {
				t.Error(err)
			}
			agents.takeCounts()
		}
		ctrl.reconcile(t.Context())
		if got := agents.clock(idA).shift; got != 100*time.Hour {
			t.Errorf("the clock is %v ahead, want the 100h of the update", got)
		}
		if _, n := agents.takeCounts(); n != 0 {
			t.Error("a container that the update had injected was injected again")
		}
	})
	t.Run("expired", func(t *testing.T) {
		ctrl, agents, s := setup(t)
		agents.onAsk = func() {
			ctrl.mu.Lock()
			ctrl.timeshifts[s.id].expiresAt = time.Now().Add(-time.Second)
			ctrl.mu.Unlock()
		}
		ctrl.reconcile(t.Context())
		if agents.faked(idA) {
			t.Error("a container of an expired timeshift was put back on the fake clock")
		}
	})
	t.Run("busy", func(t *testing.T) {
		ctrl, agents, s := setup(t)
		reg, _ := ctrl.lookup(s.id)
		reg.op.Lock()
		ctrl.reconcile(t.Context()) // must not wait
		if agents.faked(idA) {
			t.Error("a timeshift that a request was working on was changed")
		}
		reg.op.Unlock()
		ctrl.reconcile(t.Context())
		if !agents.faked(idA) {
			t.Error("the container was not put back once the request was done")
		}
	})
}

// A node that is down costs one question for each pass, and does not hold up the others.
// Containers that have finished cost none.
func TestReconcileAsksLittleOfANodeThatIsDown(t *testing.T) {
	var pods []corev1.Pod
	for i := range 5 {
		pods = append(pods, onNode(podOf(fmt.Sprint("dead-", i), "web", fmt.Sprint("main=containerd://dead", i)), "10.0.0.1"))
	}
	up := onNode(podOf("up", "web", "main="+idA), "10.0.0.2")
	done := onNode(podOf("done", "web", "main="+idB), "10.0.0.2")
	pods = append(pods, up, done)
	ctrl, _, _ := newestController(t, pods...)
	agents := handlesFor(ctrl)
	mustCreate(t, ctrl, "app=web", false)
	done = *done.DeepCopy()
	done.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}
	pods[len(pods)-1] = done
	seePods(t, ctrl, pods...)

	agents.restart()
	agents.setDown("10.0.0.1", true)
	agents.takeCounts()
	ctrl.reconcile(t.Context())
	asked, injects := agents.takeCounts()
	perNode := map[string]int{}
	for _, q := range asked {
		node, _, _ := strings.Cut(q, " ")
		perNode[node]++
	}
	if perNode["10.0.0.1"] != 1 || perNode["10.0.0.2"] != 1 {
		t.Errorf("questions by node: %v, want 1 each", perNode)
	}
	if !agents.faked(idA) || injects != 1 {
		t.Errorf("the container on the other node: faked %v after %d injections, want true after 1", agents.faked(idA), injects)
	}
}

// An application pod and the agent often start together. The pod need not have another
// event once the agent is there.
func TestAPodThatTheAgentWasNotReadyForIsTriedAgain(t *testing.T) {
	a, b := onNode(podOf("a", "web", "main="+idA), "10.0.0.1"), onNode(podOf("b", "web", "main="+idB), "10.0.0.2")
	ctrl, _, _ := newestController(t, a)
	agents := handlesFor(ctrl)
	seePods(t, ctrl, a, b)
	s := mustCreate(t, ctrl, "app=web", false)
	agents.setDown("10.0.0.2", true)
	ctrl.handlePodEvent(t.Context(), &b)

	agents.takeCounts()
	ctrl.reconcile(t.Context())
	if asked, _ := agents.takeCounts(); len(asked) != 2 {
		t.Errorf("asked %v, want one question for each node", asked)
	}
	agents.setDown("10.0.0.2", false)
	ctrl.reconcile(t.Context())
	if got := agents.clock(idB).shift; got != 24*time.Hour {
		t.Errorf("the clock of the new pod is %v ahead, want 24h", got)
	}
	if got, _ := ctrl.getTimeshift(s.id); strings.Join(got.appliedTo(), ",") != "a/main,b/main" {
		t.Errorf("applied to %v, want a and b", got.appliedTo())
	}
}

func TestAFailedDeleteIsFinishedOnceTheNodeIsBack(t *testing.T) {
	setup := func(t *testing.T) (*controller, *agentsWithHandles, string) {
		a := podOf("a", "web", "main="+idA)
		ctrl, _, _ := newestController(t, a)
		agents := handlesFor(ctrl)
		seePods(t, ctrl, a)
		s := mustCreate(t, ctrl, "app=web", false)
		agents.setDown(a.Status.HostIP, true)
		var re *releaseError
		if err := ctrl.deleteTimeshift(t.Context(), s.id); !errors.As(err, &re) {
			t.Fatalf("deleteTimeshift = %v, want a releaseError", err)
		}
		ctrl.reconcile(t.Context())
		if got, err := ctrl.getTimeshift(s.id); err != nil || got.resetFailures != 1 {
			t.Fatalf("with the node still down: %v, %+v; want it kept, and not tried again", err, got)
		}
		return ctrl, agents, s.id
	}
	t.Run("node back", func(t *testing.T) {
		ctrl, agents, id := setup(t)
		agents.setDown(podOf("a", "web").Status.HostIP, false)
		ctrl.reconcile(t.Context())
		if agents.faked(idA) {
			t.Error("the container is still on the fake clock")
		}
		if _, err := ctrl.getTimeshift(id); !isNotFound(err) {
			t.Errorf("getTimeshift = %v, want not found", err)
		}
	})
	t.Run("pod deleted", func(t *testing.T) {
		ctrl, _, id := setup(t)
		ctrl.handlePodDeleted(t.Context(), "default", "a")
		ctrl.reconcile(t.Context())
		if _, err := ctrl.getTimeshift(id); !isNotFound(err) {
			t.Errorf("getTimeshift = %v, want a timeshift with nothing left to reset to be removed", err)
		}
	})
}

// A node that does not answer for a moment must not leave its containers on the old time.
func TestAContainerThatAnUpdateMissedIsTriedAgain(t *testing.T) {
	setup := func(t *testing.T, freeze bool) (*controller, *agentsWithHandles, *timeshift) {
		a := onNode(podOf("a", "web", "main="+idA), "10.0.0.1")
		b := onNode(podOf("b", "web", "main="+idB), "10.0.0.2")
		ctrl, _, _ := newestController(t, a, b)
		agents := handlesFor(ctrl)
		seePods(t, ctrl, a, b)
		return ctrl, agents, mustCreate(t, ctrl, "app=web", freeze)
	}
	want := func(t *testing.T, agents *agentsWithHandles, a, b time.Duration) {
		t.Helper()
		if gotA, gotB := agents.clock(idA).shift, agents.clock(idB).shift; gotA != a || gotB != b {
			t.Errorf("the clocks are %v and %v ahead, want %v and %v", gotA, gotB, a, b)
		}
	}
	const day = 24 * time.Hour

	t.Run("one of two", func(t *testing.T) {
		ctrl, agents, s := setup(t, false)
		agents.setDown("10.0.0.1", true)
		got, err := ctrl.updateTimeshift(t.Context(), s.id, time.Now().Add(4*day), false)
		if err != nil || len(got.warnings) != 1 {
			t.Fatalf("update: %v, warnings %q, want one warning", err, got.warnings)
		}
		ctrl.reconcile(t.Context())
		want(t, agents, day, 4*day)
		agents.setDown("10.0.0.1", false)
		ctrl.reconcile(t.Context())
		want(t, agents, 4*day, 4*day)

		calls := 0
		set := agents.setTimeFn
		agents.setTimeFn = func(ctx context.Context, node, handle string, at time.Time, freeze bool) error {
			calls++
			return set(ctx, node, handle, at, freeze)
		}
		ctrl.reconcile(t.Context())
		if calls != 0 {
			t.Errorf("a clock was set %d more times once all were right", calls)
		}
	})
	t.Run("frozen", func(t *testing.T) {
		ctrl, agents, s := setup(t, true)
		agents.setDown("10.0.0.1", true)
		at := time.Date(2031, 2, 3, 4, 5, 6, 7, time.UTC)
		if _, err := ctrl.updateTimeshift(t.Context(), s.id, at, true); err != nil {
			t.Fatal(err)
		}
		agents.setDown("10.0.0.1", false)
		ctrl.reconcile(t.Context())
		if got := agents.clock(idA); !got.target.Equal(at) || !got.freeze {
			t.Errorf("the clock is %v (frozen %v), want it frozen at %v", got.target, got.freeze, at)
		}
	})
	t.Run("the agents changed it but their answers were lost", func(t *testing.T) {
		ctrl, agents, s := setup(t, false)
		set := agents.setTimeFn
		agents.setTimeFn = func(ctx context.Context, node, handle string, at time.Time, freeze bool) error {
			if err := set(ctx, node, handle, at, freeze); err != nil {
				return err
			}
			return context.DeadlineExceeded
		}
		if _, err := ctrl.updateTimeshift(t.Context(), s.id, time.Now().Add(4*day), false); err == nil {
			t.Fatal("the update did not fail")
		}
		want(t, agents, 4*day, 4*day)
		agents.setTimeFn = set
		ctrl.reconcile(t.Context())
		want(t, agents, day, day) // as the timeshift says
	})
	t.Run("the next update reaches it", func(t *testing.T) {
		ctrl, agents, s := setup(t, false)
		agents.setDown("10.0.0.1", true)
		if _, err := ctrl.updateTimeshift(t.Context(), s.id, time.Now().Add(4*day), false); err != nil {
			t.Fatal(err)
		}
		agents.setDown("10.0.0.1", false)
		if _, err := ctrl.updateTimeshift(t.Context(), s.id, time.Now().Add(9*day), false); err != nil {
			t.Fatal(err)
		}
		if got, _ := ctrl.getTimeshift(s.id); got.handles[0].missed || got.handles[1].missed {
			t.Error("a container still counts as missed after an update that reached it")
		}
		want(t, agents, 9*day, 9*day)
	})
	t.Run("the controller restarts first", func(t *testing.T) {
		ctrl, agents, s := setup(t, false)
		agents.setDown("10.0.0.1", true)
		if _, err := ctrl.updateTimeshift(t.Context(), s.id, time.Now().Add(4*day), false); err != nil {
			t.Fatal(err)
		}
		st := newStore(ctrl.k8s, "epochd")
		if err := st.save(t.Context(), ctrl.timeshifts); err != nil {
			t.Fatal(err)
		}
		loaded, err := st.load(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		ctrl.timeshifts = loaded
		agents.setDown("10.0.0.1", false)
		ctrl.reconcile(t.Context())
		want(t, agents, 4*day, 4*day)
	})
}
