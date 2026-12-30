package main

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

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
