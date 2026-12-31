package main

import (
	"context"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
)

// askTimeout bounds each question reconcile asks an agent. One that does not answer in
// time is asked again on the next pass, so there is no reason to wait long.
const askTimeout = 5 * time.Second

// startReconciler calls reconcile every interval until ctx is cancelled. It has its own
// goroutine, so that agents that are slow to answer do not make the sweeper late.
// startPodWatcher must have been called before.
func (c *controller) startReconciler(ctx context.Context, interval time.Duration) {
	c.background.Go(func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				c.reconcile(ctx)
			}
		}
	})
}

// question is something reconcile asks an agent about.
type question struct {
	s      *timeshift
	h      containerHandle
	ending bool // s is being removed, but h could not be reset yet
	lost   bool // h is from s.lost: it has no agent handle
}

// reconcile compares the registry with what the agents hold, and puts right what
// requests and pod events do not:
//
//   - An agent that restarted has forgotten its handles, and may have reset its
//     containers when it stopped. They are injected again.
//   - A container that an update did not reach is given the clock again.
//   - A container whose injection got no answer is tried again.
//   - A delete that could not reset every container is finished.
//
// Agents are asked without holding any lock, one question at a time for each node. The
// rest of a node's questions are dropped when it does not answer, so a node that is down
// costs one timeout for each pass, and holds up no request.
func (c *controller) reconcile(ctx context.Context) {
	nodes, retry := c.questions()

	var mu sync.Mutex // guards retry and behind
	behind := make(map[*timeshift]map[string]bool)
	c.parallel(len(nodes), func(i int) {
		for _, q := range nodes[i] {
			askCtx, cancel := context.WithTimeout(ctx, askTimeout)
			_, err := c.agents.GetStatus(askCtx, q.h.nodeIP, q.h.agentHandle)
			cancel()
			if ctx.Err() != nil || (err != nil && outcomeUnknown(err)) {
				return
			}
			switch {
			case q.ending:
				mu.Lock()
				retry[q.s] = true
				mu.Unlock()
			case q.lost:
				// Any answer, even that there is no such handle, shows that the agent is there.
				if !c.retryLost(context.WithoutCancel(ctx), q) {
					return
				}
			case q.h.missed || err != nil && isAgentNotFound(err):
				mu.Lock()
				if behind[q.s] == nil {
					behind[q.s] = make(map[string]bool)
				}
				behind[q.s][q.h.agentHandle] = true
				mu.Unlock()
			}
		}
	})

	// Like the sweeper: once begun a timeshift is finished, even if the controller is
	// told to stop.
	for s, handles := range behind {
		if ctx.Err() != nil {
			return
		}
		c.putBack(context.WithoutCancel(ctx), s, handles)
	}
	for s := range retry {
		if ctx.Err() != nil {
			return
		}
		c.retryEnd(context.WithoutCancel(ctx), s)
	}
}

// questions lists what to ask, by node. retry holds the timeshifts that are being
// removed and need no question first, because a container of theirs is gone or none is
// left. Expired timeshifts are the sweeper's.
func (c *controller) questions() (nodes [][]question, retry map[*timeshift]bool) {
	retry = make(map[*timeshift]bool)
	byNode := make(map[string][]question)
	c.mu.RLock()
	defer c.mu.RUnlock()
	now := time.Now()
	for _, s := range c.timeshifts {
		if s.expired(now) {
			continue
		}
		if s.ending && len(s.handles) == 0 {
			retry[s] = true
			continue
		}
		for _, h := range s.handles {
			// A container that has finished stays in the registry until it restarts or
			// its pod is deleted. Its agent has nothing to say about it.
			if c.isRunning(s.namespace, h) {
				byNode[h.nodeIP] = append(byNode[h.nodeIP], question{s: s, h: h, ending: s.ending})
			} else if s.ending {
				retry[s] = true
			}
		}
	}
	for _, s := range c.timeshifts {
		if s.over() {
			continue
		}
		for _, h := range s.lost {
			if c.isRunning(s.namespace, h) && !c.ownedByOtherLocked(s, h) {
				byNode[h.nodeIP] = append(byNode[h.nodeIP], question{s: s, h: h, lost: true})
			}
		}
	}
	for _, qs := range byNode {
		nodes = append(nodes, qs)
	}
	return nodes, retry
}

// isRunning reports whether the pod watcher's cache has the container of h as running.
func (c *controller) isRunning(ns string, h containerHandle) bool {
	obj, _, _ := c.pods.GetByKey(ns + "/" + h.pod)
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return false
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == h.container {
			return cs.ContainerID == h.containerID && cs.State.Running != nil
		}
	}
	return false
}

// putBack puts the containers of s with these agent handles back on its clock. Their agent
// has forgotten the handle, or an update did not reach them.
func (c *controller) putBack(ctx context.Context, s *timeshift, behind map[string]bool) {
	// An update or delete is already working on it; the next pass will see it.
	if !s.op.TryLock() {
		return
	}
	defer s.op.Unlock()

	// Things may have changed since the agents were asked: look at the registry again.
	c.mu.RLock()
	if c.timeshifts[s.id] != s || s.over() {
		c.mu.RUnlock()
		return
	}
	clk := s.clock()
	var index []int // in s.handles, which does not change while s.op is held
	var handles []containerHandle
	for i, h := range s.handles {
		if behind[h.agentHandle] {
			index = append(index, i)
			handles = append(handles, h)
		}
	}
	c.mu.RUnlock()

	results := make([]updateResult, len(handles))
	c.parallel(len(handles), func(i int) {
		results[i] = c.updateHandle(ctx, handles[i], clk)
	})

	n := 0
	c.mu.Lock()
	for i, r := range results {
		if r.err != nil {
			continue
		}
		h := &s.handles[index[i]]
		if r.newHandle != "" {
			h.agentHandle = r.newHandle
		}
		if r.newHandle != "" || h.missed {
			h.missed = false
			n++
		}
	}
	c.mu.Unlock()
	if n > 0 {
		c.persist(ctx)
		c.log.Info("put containers back on their fake clock",
			"timeshift_id", shortID(s.id), "timeshift_name", s.name, "containers", n)
	}
}

// retryLost has the pod of a lost injection looked at again, as an event for it would.
// It reports false if that left the injection lost.
func (c *controller) retryLost(ctx context.Context, q question) bool {
	c.processPodKey(ctx, c.pods, q.s.namespace+"/"+q.h.pod)
	c.mu.RLock()
	defer c.mu.RUnlock()
	_, still := q.s.lost[q.h.pod+"/"+q.h.container]
	return !still
}

// retryEnd tries again to remove a timeshift whose delete could not reset every container.
func (c *controller) retryEnd(ctx context.Context, s *timeshift) {
	if !s.op.TryLock() {
		return
	}
	defer s.op.Unlock()
	if !c.registered(s) {
		return
	}
	if _, failed := c.end(ctx, s); len(failed) == 0 {
		c.log.Info("finished deleting a timeshift", "timeshift_id", shortID(s.id), "timeshift_name", s.name)
	}
}
