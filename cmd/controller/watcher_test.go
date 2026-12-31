package main

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// eventually calls cond until it holds, and fails the test if that takes too long.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen in time", what)
		}
	}
}

// The watcher has to notice, by itself, the pods that start, restart and go away.
func TestPodWatcherFollowsTheCluster(t *testing.T) {
	first := podOf("web-1", "web", "main=aaaaaaaa1111")
	ctrl, pool, k8s := newestController(t, first)
	var mu sync.Mutex
	var released []string
	pool.releaseFn = func(_ context.Context, _, handle string) error {
		mu.Lock()
		defer mu.Unlock()
		released = append(released, handle)
		return nil
	}
	s := mustCreate(t, ctrl, "app=web", false)
	containers := func() []string {
		got, err := ctrl.getTimeshift(s.id)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, h := range got.handles {
			ids = append(ids, h.pod+" "+h.containerID)
		}
		slices.Sort(ids)
		return ids
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctrl.startPodWatcher(ctx)
	pods := k8s.CoreV1().Pods("default")

	// A pod that was not there when the clock was changed.
	second := podOf("web-22", "web", "main=bbbbbbbb2222")
	if _, err := pods.Create(ctx, &second, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	other := podOf("db-1", "db", "main=dddddddd4444") // does not match the selector
	if _, err := pods.Create(ctx, &other, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "changing the clock of a new pod", func() bool {
		return slices.Equal(containers(), []string{"web-1 aaaaaaaa1111", "web-22 bbbbbbbb2222"})
	})

	// A container that restarts, and so has a new id.
	first.Status.ContainerStatuses[0].ContainerID = "cccccccc3333"
	if _, err := pods.Update(ctx, &first, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "changing the clock of a restarted container", func() bool {
		return slices.Equal(containers(), []string{"web-1 cccccccc3333", "web-22 bbbbbbbb2222"})
	})

	if err := pods.Delete(ctx, "web-1", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "forgetting a deleted pod", func() bool {
		return slices.Equal(containers(), []string{"web-22 bbbbbbbb2222"})
	})
	eventually(t, "releasing what the agents held for the old containers", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.Contains(released, "handle-aaaaaaaa") && slices.Contains(released, "handle-cccccccc")
	})
	mu.Lock()
	defer mu.Unlock()
	if slices.Contains(released, "handle-bbbbbbbb") {
		t.Error("the handle of a pod that is still running was released")
	}
}

// The sweeper has to remove what expires while it runs, and stop with its context.
func TestSweeperRunsUntilItsContextEnds(t *testing.T) {
	ctrl, _, _ := newestController(t, podOf("web-1", "web", "main=aaaaaaaa1111"))
	create := func(ttl time.Duration) string {
		t.Helper()
		s, err := ctrl.createTimeshift(context.Background(), "", "default", "app=web", time.Now().Add(time.Hour), ttl, false)
		if err != nil {
			t.Fatal(err)
		}
		return s.id
	}
	gone := func(id string) bool {
		_, err := ctrl.getTimeshift(id)
		return isNotFound(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctrl.startSweeper(ctx, 5*time.Millisecond)
	for range 2 { // more than once: the loop goes on after a sweep that found something
		id := create(20 * time.Millisecond)
		eventually(t, "removing an expired clock change", func() bool { return gone(id) })
	}

	cancel()
	time.Sleep(50 * time.Millisecond) // a sweep that had begun is over
	id := create(time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	if gone(id) {
		t.Error("the sweeper still runs after its context ended")
	}
}

// A pod can start while a create is injecting the ones it found. No timeshift wanted it when
// its event came, so the create has to see to it.
func TestCreateReachesAPodThatStartsMeanwhile(t *testing.T) {
	first := podOf("web-1", "web", "main=aaaaaaaa1111")
	ctrl, pool, k8s := newestController(t, first)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctrl.startPodWatcher(ctx)

	var once sync.Once
	pool.injectFn = func(_ context.Context, _, containerID string, _ time.Time, _ bool) (string, error) {
		once.Do(func() {
			late := podOf("web-2", "web", "main=bbbbbbbb2222")
			if _, err := k8s.CoreV1().Pods("default").Create(ctx, &late, metav1.CreateOptions{}); err != nil {
				t.Error(err)
			}
			eventually(t, "the watcher looking at the new pod", func() bool {
				_, seen, _ := ctrl.pods.GetByKey("default/web-2")
				ctrl.podQueue.mu.Lock()
				defer ctrl.podQueue.mu.Unlock()
				return seen && len(ctrl.podQueue.keys) == 0
			})
			time.Sleep(50 * time.Millisecond) // and finding that no timeshift wants it
		})
		return "handle-" + containerID[:8], nil
	}
	ts, err := ctrl.createTimeshift(ctx, "", "default", "app=web", time.Now().Add(time.Hour), 0, false)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "changing the clock of the pod that started meanwhile", func() bool {
		ctrl.mu.RLock()
		defer ctrl.mu.RUnlock()
		return len(ctrl.timeshifts[ts.id].handles) == 2
	})
}

// Kubernetes lists sidecars among the init containers, but they run as long as the pod.
func TestSidecarsGetTheFakeClock(t *testing.T) {
	withSidecar := func(name, id string) corev1.Pod {
		pod := podOf(name, "web", "main="+id+"1111")
		always := corev1.ContainerRestartPolicyAlways
		pod.Spec.InitContainers = []corev1.Container{{Name: "migrate"}, {Name: "proxy", RestartPolicy: &always}}
		running := corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
		pod.Status.InitContainerStatuses = []corev1.ContainerStatus{
			{Name: "migrate", ContainerID: id + "2222", State: running},
			{Name: "proxy", ContainerID: id + "3333", State: running},
		}
		return pod
	}
	ctrl, _, k8s := newestController(t, withSidecar("web-1", "aaaaaaaa"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctrl.startPodWatcher(ctx)
	ts, err := ctrl.createTimeshift(ctx, "", "default", "app=web", time.Now().Add(time.Hour), 0, false)
	if err != nil {
		t.Fatal(err)
	}
	containers := func() []string {
		ctrl.mu.RLock()
		defer ctrl.mu.RUnlock()
		var names []string
		for _, h := range ctrl.timeshifts[ts.id].handles {
			names = append(names, h.pod+"/"+h.container)
		}
		slices.Sort(names)
		return names
	}
	if got, want := containers(), []string{"web-1/main", "web-1/proxy"}; !slices.Equal(got, want) {
		t.Fatalf("on the fake clock: %q, want %q", got, want)
	}
	second := withSidecar("web-2", "bbbbbbbb")
	if _, err := k8s.CoreV1().Pods("default").Create(ctx, &second, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	want := []string{"web-1/main", "web-1/proxy", "web-2/main", "web-2/proxy"}
	eventually(t, "changing the clock of a new pod and its sidecar", func() bool { return slices.Equal(containers(), want) })

	// The periodic check must not take a sidecar for a container that has gone.
	ctrl.reconcile(ctx)
	if got := containers(); !slices.Equal(got, want) {
		t.Errorf("after the periodic check: %q, want %q", got, want)
	}
}
