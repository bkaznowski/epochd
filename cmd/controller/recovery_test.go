package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	applog "github.com/bkaznowski/epochd/internal/log"

	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// Tests for the states between "active" and "gone", and for what the controller does
// when it cannot know, or cannot record, what happened to a container.

// fakedAgents makes pool keep track of which containers are on a fake clock. Handles
// are container IDs, and a clock within a minute of now counts as real.
type fakedAgents struct {
	mu     sync.Mutex
	shifts map[string]time.Duration
}

func trackClocks(pool *mockAgentPool) *fakedAgents {
	f := &fakedAgents{shifts: map[string]time.Duration{}}
	pool.injectFn = func(_ context.Context, _, id string, target time.Time, _ bool) (string, error) {
		f.set(id, time.Until(target))
		return id, nil
	}
	pool.setTimeFn = func(_ context.Context, _, id string, target time.Time, _ bool) error {
		f.set(id, time.Until(target))
		return nil
	}
	pool.resetFn = func(_ context.Context, _, id string) error { f.set(id, 0); return nil }
	return f
}

func (f *fakedAgents) set(id string, shift time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.shifts[id] = shift
}

func (f *fakedAgents) shift(id string) time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.shifts[id]
}

func (f *fakedAgents) faked(id string) bool { return f.shift(id).Abs() > time.Minute }

const (
	idA = "containerd://aaaaaaaaaaaa"
	idB = "containerd://bbbbbbbbbbbb"
	idC = "containerd://cccccccccccc"
)

func withStore(ctrl *controller, k8s *fake.Clientset) { ctrl.store = newStore(k8s, "epochd") }

// One container that cannot be reset keeps the timeshift registered. The others are on
// real time, and must stay there although they match its selector.
func TestATimeshiftThatIsEndingTakesNoContainerBack(t *testing.T) {
	for _, how := range []string{"delete", "expiry"} {
		t.Run(how, func(t *testing.T) {
			a, b := podOf("a", "web", "main="+idA), podOf("b", "web", "main="+idB)
			ctrl, pool, k8s := newestController(t, a, b)
			withStore(ctrl, k8s)
			clocks := trackClocks(pool)
			reset := pool.resetFn
			pool.resetFn = func(ctx context.Context, node, id string) error {
				if id == idB {
					return errors.New("node down")
				}
				return reset(ctx, node, id)
			}
			s := mustCreate(t, ctrl, "app=web", false)

			if how == "delete" {
				var re *releaseError
				if err := ctrl.deleteTimeshift(t.Context(), s.id); !errors.As(err, &re) {
					t.Fatalf("deleteTimeshift = %v, want a releaseError", err)
				}
			} else {
				ctrl.mu.Lock()
				ctrl.timeshifts[s.id].expiresAt = time.Now().Add(-time.Second)
				ctrl.mu.Unlock()
				ctrl.sweepExpired(t.Context())
			}
			if clocks.faked(idA) {
				t.Fatal("container a was not reset")
			}

			ctrl.handlePodEvent(t.Context(), &a)
			if clocks.faked(idA) {
				t.Error("a pod event put container a back on the fake clock")
			}

			// The same after a restart of the controller.
			again := newController(k8s, pool, newStore(k8s, "epochd"), applog.Discard())
			if err := again.restore(t.Context()); err != nil {
				t.Fatal(err)
			}
			again.handlePodEvent(t.Context(), &a)
			if clocks.faked(idA) {
				t.Error("after a restart, a pod event put container a back on the fake clock")
			}

			rec := do(t, ctrl, http.MethodPatch, "/timeshifts/"+s.id, `{"duration":"1h"}`)
			if rec.Code != http.StatusConflict {
				t.Errorf("PATCH of a timeshift that is being removed = %d, want 409: %s", rec.Code, rec.Body)
			}
		})
	}
}

// A timeshift is over when its TTL passes, not when the sweeper gets to it.
func TestAnExpiredTimeshiftTakesNoNewPod(t *testing.T) {
	ctrl, pool, _ := newestController(t, podOf("a", "web", "main="+idA))
	clocks := trackClocks(pool)
	s := mustCreate(t, ctrl, "app=web", false)
	reg, _ := ctrl.lookup(s.id)
	b := podOf("b", "web", "main="+idB)
	matched := ctrl.matchingTimeshifts(&b)
	if len(matched) != 1 {
		t.Fatalf("%d timeshifts match, want 1", len(matched))
	}

	ctrl.mu.Lock()
	reg.expiresAt = time.Now().Add(-time.Second)
	ctrl.mu.Unlock()
	if got := ctrl.matchingTimeshifts(&b); len(got) != 0 {
		t.Error("an expired timeshift still matches new pods")
	}
	// It can also expire between the match and its turn.
	ctrl.adoptPod(t.Context(), matched[0], &b)
	if clocks.faked(idB) {
		t.Error("an expired timeshift took a new pod")
	}
}

// ---------------------------------------------------------------------------
// The saved state
// ---------------------------------------------------------------------------

// failConfigMaps makes the next n requests of the given kind for a ConfigMap fail.
func failConfigMaps(k8s *fake.Clientset, verb string, n int32) {
	var left atomic.Int32
	left.Store(n)
	k8s.PrependReactor(verb, "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		if left.Add(-1) >= 0 {
			return true, nil, errors.New("connection refused")
		}
		return false, nil, nil
	})
}

func savedState(t *testing.T, k8s *fake.Clientset) string {
	t.Helper()
	cm, err := k8s.CoreV1().ConfigMaps("epochd").Get(context.Background(), storeConfigMapName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return cm.Data[storeDataKey]
}

// Carrying on with no timeshifts after a failed read let the next create overwrite
// the saved ones.
func TestAFailedReadOfTheSavedStateIsRetried(t *testing.T) {
	first, pool, k8s := newestController(t, podOf("a", "web", "main="+idA), podOf("b", "db", "main="+idB))
	withStore(first, k8s)
	old := mustCreate(t, first, "app=web", false)

	failConfigMaps(k8s, "get", 1)
	second := newController(k8s, pool, newStore(k8s, "epochd"), applog.Discard())
	if err := second.restoreWithRetry(t.Context(), 2, time.Millisecond); err != nil {
		t.Fatalf("restoreWithRetry = %v, want the second try to succeed", err)
	}
	mustCreate(t, second, "app=db", false)
	if !strings.Contains(savedState(t, k8s), old.id) {
		t.Error("a create after a failed read erased the saved timeshift")
	}
}

func TestStateThatCannotBeReadIsAnError(t *testing.T) {
	for name, prepare := range map[string]func(*fake.Clientset){
		"unreachable": func(k8s *fake.Clientset) { failConfigMaps(k8s, "get", 100) },
		"garbled": func(k8s *fake.Clientset) {
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: storeConfigMapName, Namespace: "epochd"},
				Data: map[string]string{storeDataKey: "{"}}
			k8s.CoreV1().ConfigMaps("epochd").Create(context.Background(), cm, metav1.CreateOptions{})
		},
	} {
		ctrl, _, k8s := newestController(t)
		withStore(ctrl, k8s)
		prepare(k8s)
		if err := ctrl.restoreWithRetry(t.Context(), 2, time.Millisecond); err == nil {
			t.Errorf("%s: the controller would start without its saved state", name)
		}
	}
}

// What v0.29 saved, which has no "ending".
func TestStateOfAnEarlierVersionLoads(t *testing.T) {
	ctrl, pool, k8s := newestController(t)
	withStore(ctrl, k8s)
	clocks := trackClocks(pool)
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: storeConfigMapName, Namespace: "epochd"},
		Data: map[string]string{storeDataKey: `[{"id":"0123456789abcdef0123456789abcdef","name":"old","namespace":"default",` +
			`"labelSelector":"app=web","offset":3600000000000,"frozenAt":"0001-01-01T00:00:00Z","ttl":0,` +
			`"expiresAt":"0001-01-01T00:00:00Z","createdAt":"2026-01-01T00:00:00Z","handles":[]}]`}}
	if _, err := k8s.CoreV1().ConfigMaps("epochd").Create(t.Context(), cm, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := ctrl.restore(t.Context()); err != nil {
		t.Fatal(err)
	}
	a := podOf("a", "web", "main="+idA)
	ctrl.handlePodEvent(t.Context(), &a)
	if got := clocks.shift(idA).Round(time.Minute); got != time.Hour {
		t.Errorf("the restored timeshift gave a new pod a shift of %v, want 1h", got)
	}
}

func TestTheSweeperRetriesAFailedSave(t *testing.T) {
	ctrl, _, k8s := newestController(t, podOf("a", "web", "main="+idA))
	withStore(ctrl, k8s)
	failConfigMaps(k8s, "create", 1)
	s := mustCreate(t, ctrl, "app=web", false)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctrl.startSweeper(ctx, 5*time.Millisecond)
	eventually(t, "saving the timeshift after a failed attempt", func() bool {
		cm, err := k8s.CoreV1().ConfigMaps("epochd").Get(ctx, storeConfigMapName, metav1.GetOptions{})
		return err == nil && strings.Contains(cm.Data[storeDataKey], s.id)
	})
}

// ---------------------------------------------------------------------------
// Shutdown
// ---------------------------------------------------------------------------

func TestShutdownWaitsForRequestsAndBackgroundWork(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started, finish := make(chan struct{}), make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-finish
		io.WriteString(w, "done")
	})}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var background atomic.Bool
	listenEnded, exited := make(chan struct{}), make(chan error, 1)
	go func() {
		exited <- serveUntil(ctx, srv, func() error {
			defer close(listenEnded)
			return srv.Serve(ln)
		}, func(context.Context) { background.Store(true) }, applog.Discard())
	}()
	answer := make(chan string, 1)
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String())
		if err != nil {
			answer <- err.Error()
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		answer <- string(b)
	}()

	<-started
	cancel()
	<-listenEnded
	select {
	case <-exited:
		close(finish)
		t.Fatal("the server stopped with a request in progress")
	case <-time.After(100 * time.Millisecond):
	}
	close(finish)
	if got := <-answer; got != "done" {
		t.Errorf("the request in progress got %q", got)
	}
	if err := <-exited; err != nil || !background.Load() {
		t.Errorf("serveUntil = %v, waited for background work: %v", err, background.Load())
	}
}

func TestServeUntilReportsAFailureToListen(t *testing.T) {
	want := errors.New("address already in use")
	err := serveUntil(t.Context(), &http.Server{}, func() error { return want }, func(context.Context) {}, applog.Discard())
	if !errors.Is(err, want) {
		t.Errorf("serveUntil = %v, want %v", err, want)
	}
}

// A stop in the middle of an expiry must not cut the reset off.
func TestTheSweeperFinishesWhatItBegan(t *testing.T) {
	ctrl, pool, _ := newestController(t, podOf("a", "web", "main="+idA))
	inReset, finish := make(chan struct{}), make(chan struct{})
	pool.resetFn = func(ctx context.Context, _, _ string) error {
		close(inReset)
		<-finish
		return ctx.Err()
	}
	s, err := ctrl.createTimeshift(t.Context(), "", "default", "app=web", time.Now().Add(time.Hour), time.Millisecond, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	ctrl.startSweeper(ctx, time.Millisecond)
	<-inReset
	cancel()
	waited := make(chan struct{})
	go func() { ctrl.waitBackground(t.Context()); close(waited) }()
	select {
	case <-waited:
		t.Error("the controller did not wait for the sweeper")
	case <-time.After(50 * time.Millisecond):
	}
	close(finish)
	<-waited
	if _, err := ctrl.getTimeshift(s.id); !isNotFound(err) {
		t.Errorf("the reset was cut off: getTimeshift = %v, want not found", err)
	}
}

// ---------------------------------------------------------------------------
// Injections that fail, or that nobody heard back from
// ---------------------------------------------------------------------------

func TestACreateThatFailsSaysWhy(t *testing.T) {
	ctrl, pool, _ := newestController(t, podOf("a", "web", "main="+idA), podOf("b", "web", "main="+idB))
	pool.injectFn = func(context.Context, string, string, time.Time, bool) (string, error) {
		return "", grpcstatus.Error(codes.Unauthenticated, "missing or invalid bearer token")
	}
	rec := do(t, ctrl, "POST", "/timeshifts", `{"namespace":"default","labelSelector":"app=web","time":"2030-01-01T00:00:00Z"}`)
	body := rec.Body.String()
	for _, want := range []string{"a/main", "b/main", "bearer token"} {
		if !strings.Contains(body, want) {
			t.Errorf("the answer does not mention %q: %s", want, body)
		}
	}
	if strings.Contains(body, "no running containers") {
		t.Errorf("the answer blames the pods: %s", body)
	}
}

// loseReply makes the first injection of each container in ids take effect with its
// reply lost.
func loseReply(pool *mockAgentPool, clocks *fakedAgents, reply error, ids ...string) {
	inject := pool.injectFn
	pending := map[string]bool{}
	for _, id := range ids {
		pending[id] = true
	}
	pool.injectFn = func(ctx context.Context, node, id string, target time.Time, freeze bool) (string, error) {
		clocks.mu.Lock()
		lost := pending[id]
		delete(pending, id)
		clocks.mu.Unlock()
		if !lost {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return inject(ctx, node, id, target, freeze)
		}
		inject(ctx, node, id, target, freeze)
		return "", reply
	}
}

func TestAnInjectionWhoseReplyIsLostIsUndone(t *testing.T) {
	for name, reply := range map[string]error{
		"timed out":   grpcstatus.Error(codes.DeadlineExceeded, "deadline exceeded"),
		"unavailable": grpcstatus.Error(codes.Unavailable, "connection reset"),
	} {
		t.Run(name+", nothing injected", func(t *testing.T) {
			ctrl, pool, _ := newestController(t, podOf("a", "web", "main="+idA))
			clocks := trackClocks(pool)
			loseReply(pool, clocks, reply, idA)
			var released []string
			pool.releaseFn = func(_ context.Context, _, id string) error { released = append(released, id); return nil }

			_, err := ctrl.createTimeshift(t.Context(), "", "default", "app=web", time.Now().Add(time.Hour), 0, false)
			if err == nil {
				t.Fatal("the create succeeded with no container")
			}
			if clocks.faked(idA) {
				t.Error("the container is on a fake clock that no timeshift tracks")
			}
			if len(released) != 1 {
				t.Errorf("released %v, want the hook taken out", released)
			}
		})
		t.Run(name+", then deleted", func(t *testing.T) {
			ctrl, pool, _ := newestController(t, podOf("a", "web", "main="+idA), podOf("b", "web", "main="+idB))
			clocks := trackClocks(pool)
			loseReply(pool, clocks, reply, idB)
			s := mustCreate(t, ctrl, "app=web", false)
			if len(s.handles) != 1 {
				t.Fatalf("%d handles, want just a", len(s.handles))
			}
			if err := ctrl.deleteTimeshift(t.Context(), s.id); err != nil {
				t.Fatal(err)
			}
			if clocks.faked(idA) || clocks.faked(idB) {
				t.Errorf("still faked after the delete: a %v, b %v", clocks.faked(idA), clocks.faked(idB))
			}
		})
	}
	t.Run("the caller gave up", func(t *testing.T) {
		ctrl, pool, _ := newestController(t, podOf("a", "web", "main="+idA))
		clocks := trackClocks(pool)
		ctx, cancel := context.WithCancel(t.Context())
		inject := pool.injectFn
		pool.injectFn = func(c context.Context, node, id string, target time.Time, freeze bool) (string, error) {
			cancel()
			return inject(c, node, id, target, freeze)
		}
		loseReply(pool, clocks, context.Canceled, idA)
		if _, err := ctrl.createTimeshift(ctx, "", "default", "app=web", time.Now().Add(time.Hour), 0, false); !errors.Is(err, context.Canceled) {
			t.Fatalf("createTimeshift = %v, want context.Canceled", err)
		}
		if clocks.faked(idA) {
			t.Error("the container is on a fake clock that no timeshift tracks")
		}
	})
}

// Once the watcher has injected the container after all, its handle is what the
// delete resets, and nothing is left to undo.
func TestALostInjectionThatTheWatcherMadeGoodIsNotUndone(t *testing.T) {
	b := podOf("b", "web", "main="+idB)
	ctrl, pool, _ := newestController(t, podOf("a", "web", "main="+idA), b)
	clocks := trackClocks(pool)
	loseReply(pool, clocks, grpcstatus.Error(codes.DeadlineExceeded, "deadline exceeded"), idB)
	s := mustCreate(t, ctrl, "app=web", false)
	ctrl.handlePodEvent(t.Context(), &b)
	if got, _ := ctrl.getTimeshift(s.id); len(got.handles) != 2 {
		t.Fatalf("%d handles after the pod event, want 2", len(got.handles))
	}
	pool.injectFn = func(context.Context, string, string, time.Time, bool) (string, error) {
		t.Error("the delete injected a container it had a handle for")
		return "", errors.New("unexpected")
	}
	if err := ctrl.deleteTimeshift(t.Context(), s.id); err != nil {
		t.Fatal(err)
	}
}

// ---------------------------------------------------------------------------
// The offset
// ---------------------------------------------------------------------------

// Each agent works out the offset when it is called. A slow one must not put the
// registry, or the containers that wait for their turn, behind.
func TestASlowAgentDoesNotSkewTheOffset(t *testing.T) {
	const slow, rounding = 200 * time.Millisecond, 10 * time.Millisecond
	ctrl, pool, _ := newestController(t, podOf("a", "web", "main="+idA), podOf("b", "web", "main="+idB), podOf("c", "web", "main="+idC))

	// Calls are made one at a time, so the target of each was worked out between the
	// end of the last call and the start of this one, however busy the machine is.
	type bounds struct{ min, max time.Duration }
	offsets := map[string]bounds{}
	var last time.Time
	call := func(id string, target time.Time) {
		offsets[id] = bounds{time.Until(target), target.Sub(last)}
		time.Sleep(slow)
		last = time.Now()
	}
	pool.injectFn = func(_ context.Context, _, id string, target time.Time, _ bool) (string, error) {
		call(id, target)
		return id, nil
	}
	pool.setTimeFn = func(_ context.Context, _, id string, target time.Time, _ bool) error {
		call(id, target)
		return nil
	}
	check := func(what string, s *timeshift) {
		t.Helper()
		if len(offsets) != 3 {
			t.Fatalf("%s: %d containers called, want 3", what, len(offsets))
		}
		for id, o := range offsets {
			if s.offset < o.min-rounding || s.offset > o.max+rounding {
				t.Errorf("%s: the registry has the offset %v, but %s got one from %v to %v", what, s.offset, id, o.min, o.max)
			}
		}
		clear(offsets)
		last = time.Now()
	}

	last = time.Now()
	s := mustCreate(t, ctrl, "app=web", false)
	check("create", s)
	s, err := ctrl.updateTimeshift(t.Context(), s.id, time.Now().Add(100*time.Hour), false)
	if err != nil {
		t.Fatal(err)
	}
	check("update", s)
	before := s.offset
	if s, err = ctrl.advanceTimeshift(t.Context(), s.id, time.Hour, false); err != nil {
		t.Fatal(err)
	}
	check("advance", s)
	if s.offset-before != time.Hour {
		t.Errorf("advancing by 1h changed the offset by %v", s.offset-before)
	}
}

func TestAdvancingOutOfRangeIsRefused(t *testing.T) {
	ctrl, _, _ := newestController(t, podOf("a", "web", "main="+idA))
	s := mustCreate(t, ctrl, "app=web", false)
	patch := func(want int, body string) {
		t.Helper()
		if rec := do(t, ctrl, http.MethodPatch, "/timeshifts/"+s.id, body); rec.Code != want {
			t.Errorf("PATCH %s = %d, want %d: %s", body, rec.Code, want, rec.Body)
		}
	}
	const years200 = "1752000h"
	patch(http.StatusOK, `{"duration":"`+years200+`"}`)
	patch(http.StatusBadRequest, `{"duration":"`+years200+`"}`)
	patch(http.StatusOK, `{"duration":"-`+years200+`"}`) // it kept its old time

	patch(http.StatusOK, `{"time":"9999-12-31T00:00:00Z","freeze":true}`)
	patch(http.StatusOK, `{"duration":"1h"}`)
	patch(http.StatusBadRequest, `{"duration":"48h"}`)
	patch(http.StatusOK, `{"time":"0000-01-01T00:00:00Z","freeze":true}`)
	patch(http.StatusBadRequest, `{"duration":"-48h"}`)
	if _, err := (&store{}).encode(ctrl.timeshifts); err != nil {
		t.Errorf("the registry can no longer be saved: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Pods that several timeshifts select
// ---------------------------------------------------------------------------

// bothLabels is a pod that app=web and tier=front both select.
func bothLabels(name, id string) corev1.Pod {
	p := podOf(name, "web", "main="+id)
	p.Labels["tier"] = "front"
	return p
}

func TestANewPodGoesToOneTimeshiftOnly(t *testing.T) {
	y := podOf("y", "other", "main="+idB)
	y.Labels["tier"] = "front"
	ctrl, pool, _ := newestController(t, podOf("x", "web", "main="+idA), y)
	web := mustCreate(t, ctrl, "app=web", false)
	front := mustCreate(t, ctrl, "tier=front", false)
	var injections atomic.Int32
	pool.injectFn = func(context.Context, string, string, time.Time, bool) (string, error) {
		injections.Add(1)
		return "h", nil
	}
	applied := func(want string) {
		t.Helper()
		a, _ := ctrl.getTimeshift(web.id)
		b, _ := ctrl.getTimeshift(front.id)
		if got := strings.Join(a.appliedTo(), ",") + " | " + strings.Join(b.appliedTo(), ","); got != want {
			t.Errorf("applied to %s, want %s", got, want)
		}
	}

	z := bothLabels("z", idC)
	for range 2 { // a repeated event changes nothing
		ctrl.handlePodEvent(t.Context(), &z)
	}
	applied("x/main,z/main | y/main") // the oldest timeshift has it
	if n := injections.Load(); n != 1 {
		t.Errorf("%d injections, want 1", n)
	}

	// The container restarts: it is still for the timeshift that had it.
	reg, _ := ctrl.lookup(front.id)
	z = bothLabels("z", "containerd://dddddddddddd")
	reg.op.Lock()
	ctrl.adoptPod(t.Context(), reg, &z)
	reg.op.Unlock()
	applied("x/main,z/main | y/main")

	// Once that one is gone the pod is free for the other.
	if err := ctrl.deleteTimeshift(t.Context(), web.id); err != nil {
		t.Fatal(err)
	}
	ctrl.handlePodEvent(t.Context(), &z)
	if b, _ := ctrl.getTimeshift(front.id); strings.Join(b.appliedTo(), ",") != "y/main,z/main" {
		t.Errorf("the other timeshift has %v, want y and z", b.appliedTo())
	}
	if len(ctrl.reserved) != 0 {
		t.Errorf("claims left behind: %v", ctrl.reserved)
	}
}

func TestTheWatcherLeavesAContainerToACreateInProgress(t *testing.T) {
	y := podOf("y", "other", "main="+idB)
	y.Labels["tier"] = "front"
	z := bothLabels("z", idC)
	ctrl, pool, k8s := newestController(t, y)
	front := mustCreate(t, ctrl, "tier=front", false)
	if _, err := k8s.CoreV1().Pods("default").Create(t.Context(), &z, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	pool.injectFn = func(context.Context, string, string, time.Time, bool) (string, error) {
		pool.injectFn = nil
		ctrl.handlePodEvent(t.Context(), &z) // arrives while the create is injecting
		return "h", nil
	}
	mustCreate(t, ctrl, "app=web", false)
	if got, _ := ctrl.getTimeshift(front.id); len(got.handles) != 1 {
		t.Errorf("the older timeshift took %v, which a create had claimed", got.appliedTo())
	}
}

// ---------------------------------------------------------------------------

func TestAMalformedSelectorIsABadRequest(t *testing.T) {
	ctrl, _, _ := newestController(t)
	for _, req := range []*http.Request{
		httptest.NewRequest("POST", "/timeshifts", strings.NewReader(`{"namespace":"default","labelSelector":"=web","time":"2030-01-01T00:00:00Z"}`)),
		httptest.NewRequest("POST", "/timeshifts", strings.NewReader(`{"namespace":"default","labelSelector":"app in (","time":"2030-01-01T00:00:00Z"}`)),
		httptest.NewRequest("GET", "/resolve?namespace=default&selector=app+in+(", nil),
	} {
		rec := httptest.NewRecorder()
		ctrl.routes().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400: %s", req.Method, rec.Code, rec.Body)
		}
	}
}

// ---------------------------------------------------------------------------
// Lost injections when their timeshift ends
// ---------------------------------------------------------------------------

var errDown = grpcstatus.Error(codes.Unavailable, "connection refused")

func TestADeleteLeavesAContainerThatAnotherTimeshiftTook(t *testing.T) {
	b := bothLabels("b", idB)
	ctrl, pool, _ := newestController(t, podOf("a", "web", "main="+idA), b)
	clocks := trackClocks(pool)
	loseReply(pool, clocks, errDown, idB)
	first := mustCreate(t, ctrl, "app=web", false)
	second := mustCreate(t, ctrl, "tier=front", false)
	if got := second.appliedTo(); !slices.Equal(got, []string{"b/main"}) {
		t.Fatalf("the second timeshift has %v, want b", got)
	}
	if err := ctrl.deleteTimeshift(t.Context(), first.id); err != nil {
		t.Fatal(err)
	}
	if !clocks.faked(idB) {
		t.Error("deleting one timeshift reset a container of another")
	}
}

// Nor may another timeshift take the container while the injection is being undone.
func TestAContainerIsClaimedWhileItsInjectionIsUndone(t *testing.T) {
	b := bothLabels("b", idB)
	ctrl, pool, _ := newestController(t, podOf("a", "web", "main="+idA), b)
	clocks := trackClocks(pool)
	loseReply(pool, clocks, errDown, idB)
	first := mustCreate(t, ctrl, "app=web", false)

	inject := pool.injectFn
	var tried bool
	pool.injectFn = func(ctx context.Context, node, id string, target time.Time, freeze bool) (string, error) {
		if !tried {
			tried = true
			var ce *conflictError
			_, err := ctrl.createTimeshift(ctx, "", "default", "tier=front", time.Now().Add(time.Hour), 0, false)
			if !errors.As(err, &ce) {
				t.Errorf("createTimeshift during the undo = %v, want a conflict", err)
			}
		}
		return inject(ctx, node, id, target, freeze)
	}
	if err := ctrl.deleteTimeshift(t.Context(), first.id); err != nil {
		t.Fatal(err)
	}
	if !tried {
		t.Error("the lost injection was not undone")
	}
	if len(ctrl.reserved) != 0 {
		t.Errorf("claims left behind: %v", ctrl.reserved)
	}
	mustCreate(t, ctrl, "tier=front", false)
}

func TestALostInjectionIsRememberedWhenADeleteFails(t *testing.T) {
	ctrl, pool, _ := newestController(t, podOf("a", "web", "main="+idA), podOf("b", "web", "main="+idB))
	clocks := trackClocks(pool)
	loseReply(pool, clocks, errDown, idB)
	s := mustCreate(t, ctrl, "app=web", false)

	inject, reset := pool.injectFn, pool.resetFn
	pool.injectFn = func(context.Context, string, string, time.Time, bool) (string, error) { return "", errDown }
	pool.resetFn = func(context.Context, string, string) error { return errDown }
	if err := ctrl.deleteTimeshift(t.Context(), s.id); err == nil {
		t.Fatal("the delete succeeded with the node down")
	}
	pool.injectFn, pool.resetFn = inject, reset
	if err := ctrl.deleteTimeshift(t.Context(), s.id); err != nil {
		t.Fatal(err)
	}
	if clocks.faked(idA) || clocks.faked(idB) {
		t.Errorf("still faked with the timeshift gone: a %v, b %v", clocks.faked(idA), clocks.faked(idB))
	}
}

func TestALostInjectionIsForgottenWithItsPod(t *testing.T) {
	ctrl, pool, _ := newestController(t, podOf("a", "web", "main="+idA), podOf("b", "web", "main="+idB))
	loseReply(pool, trackClocks(pool), errDown, idB)
	s := mustCreate(t, ctrl, "app=web", false)
	reg, _ := ctrl.lookup(s.id)
	if len(reg.lost) != 1 {
		t.Fatalf("%d lost injections, want 1", len(reg.lost))
	}
	ctrl.handlePodDeleted(t.Context(), "default", "b")
	if len(reg.lost) != 0 || len(reg.handles) != 1 {
		t.Errorf("after b is deleted: %d lost, %d handles, want 0 and 1", len(reg.lost), len(reg.handles))
	}
}

// ---------------------------------------------------------------------------

func TestAPodDeletedWhileTheControllerWasDownIsDropped(t *testing.T) {
	first, pool, k8s := newestController(t, podOf("a", "web", "main="+idA), podOf("b", "web", "main="+idB))
	withStore(first, k8s)
	s := mustCreate(t, first, "app=web", false)
	if err := k8s.CoreV1().Pods("default").Delete(t.Context(), "b", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}

	again := newController(k8s, pool, newStore(k8s, "epochd"), applog.Discard())
	if err := again.restore(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	again.startPodWatcher(ctx)
	eventually(t, "dropping the pod that is gone", func() bool {
		got, err := again.getTimeshift(s.id)
		return err == nil && slices.Equal(got.appliedTo(), []string{"a/main"})
	})
}
