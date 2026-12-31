// Package main implements the epochd controller: an HTTP+JSON service that
// resolves pods via the Kubernetes API and orchestrates clock injection via
// per-node gRPC agents.
package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bkaznowski/epochd/pkg/api"

	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
)

// AgentPool abstracts per-node gRPC connections to the epochd agent.
// agentclient.Pool satisfies this interface; tests use a mock.
type AgentPool interface {
	Inject(ctx context.Context, nodeIP, containerID string, target time.Time, freeze bool) (string, error)
	SetTime(ctx context.Context, nodeIP, handleID string, target time.Time, freeze bool) error
	Reset(ctx context.Context, nodeIP, handleID string) error
	// Release takes the clock hook out of the container and forgets the handle.
	Release(ctx context.Context, nodeIP, handleID string) error
	GetStatus(ctx context.Context, nodeIP, handleID string) (*api.HandleStatus, error)
}

// defaultConcurrency bounds how many agent calls one request makes at once.
const defaultConcurrency = 8

// maxResetFailureEvents caps the warning Events posted for one timeshift whose
// reset keeps failing, so a node that stays down does not flood the cluster.
const maxResetFailureEvents = 1

// containerHandle records the agent-issued handle for one injected container.
type containerHandle struct {
	pod         string // pod name (namespace lives on the parent timeshift)
	container   string
	nodeIP      string
	containerID string // CRI container ID — used to re-inject after an agent restart
	agentHandle string // opaque ID returned by the agent's Inject RPC

	// missed is set if the container may not be on its timeshift's clock, because the last
	// update of it failed. reconcile tries again.
	missed bool
}

// clock is the time a timeshift gives its containers.
type clock struct {
	// For advancing mode: fake_time = time.Now() + offset.
	// For frozen mode: fake_time = frozenAt (constant).
	offset   time.Duration
	frozenAt time.Time
	frozen   bool
}

// newClock returns a clock that shows target now. Each agent works out its offset
// when it is called, so take the clock once, before the first call, and send every
// agent the effectiveTime of that moment: otherwise a slow agent puts the others,
// and what the registry says, out of step.
func newClock(target time.Time, freeze bool) clock {
	if freeze {
		return clock{frozen: true, frozenAt: target}
	}
	return clock{offset: time.Until(target)}
}

// effectiveTime returns the fake time the targeted processes currently see.
// For advancing clocks this grows in real time; for frozen ones it is constant.
func (k clock) effectiveTime() time.Time {
	if k.frozen {
		return k.frozenAt
	}
	return time.Now().Add(k.offset)
}

// timeshift is one active time-timeshift entry in the registry.
//
// The registry owns the only mutable copy: callers outside the controller
// work on snapshots from clone, because the fields below change under c.mu while
// requests are being served.
type timeshift struct {
	id            string
	name          string // optional, unique among the registered timeshifts; never changes
	namespace     string
	labelSelector string
	// The clock its containers are on: see the type clock.
	offset    time.Duration
	frozenAt  time.Time
	frozen    bool
	ttl       time.Duration
	expiresAt time.Time
	createdAt time.Time
	handles   []containerHandle

	// ending is set once a delete or expiry has begun to reset the containers. If
	// some cannot be reset the timeshift stays, but only to retry those: no other
	// container may be put on its clock again.
	ending bool

	// lost holds, by pod and container, the injections whose outcome is unknown
	// because the agent's reply never came. reconcile tries them again, and what is
	// left is undone when the timeshift ends. Not stored: after a restart the pod
	// watcher looks at every pod again.
	lost map[string]containerHandle

	// resetFailures counts sweeps (or deletes) that could not reset every
	// container and left the timeshift in place to be retried.
	resetFailures int

	// warnings lists containers the create or update that produced this snapshot did
	// not reach. It exists only on snapshots returned by those two and is never stored.
	warnings []string

	// op serialises the operations that talk to agents on behalf of this
	// timeshift: update, delete, expiry and pod events. Without it a delete could
	// reset every container while an update was still re-faking one of them,
	// leaving a clock nobody recorded. Always taken before c.mu, never while
	// holding it. It is shared by every snapshot of the same timeshift.
	op *sync.Mutex
}

// newTimeshift returns a timeshift with its operation lock allocated.
func newTimeshift() *timeshift { return &timeshift{op: new(sync.Mutex)} }

// clone returns a snapshot that is safe to read without holding c.mu. The
// caller must hold c.mu (read is enough).
func (s *timeshift) clone() *timeshift {
	cp := *s
	cp.handles = append([]containerHandle(nil), s.handles...)
	cp.warnings = append([]string(nil), s.warnings...)
	return &cp
}

func (s *timeshift) clock() clock {
	return clock{offset: s.offset, frozenAt: s.frozenAt, frozen: s.frozen}
}

func (s *timeshift) setClock(k clock) {
	s.offset, s.frozenAt, s.frozen = k.offset, k.frozenAt, k.frozen
}

func (s *timeshift) effectiveTime() time.Time { return s.clock().effectiveTime() }

// expired reports whether the timeshift's TTL has passed.
func (s *timeshift) expired(now time.Time) bool {
	return !s.expiresAt.IsZero() && now.After(s.expiresAt)
}

// over reports whether the timeshift must not take on any more containers: it is
// being removed, or is due to be. The caller must hold c.mu.
func (s *timeshift) over() bool { return s.ending || s.expired(time.Now()) }

// recordInjections updates lost after an attempt to inject containers. The caller
// must hold c.mu.
func (s *timeshift) recordInjections(handles, lost []containerHandle) {
	for _, h := range handles {
		delete(s.lost, h.pod+"/"+h.container)
	}
	for _, h := range lost {
		if s.lost == nil {
			s.lost = make(map[string]containerHandle)
		}
		s.lost[h.pod+"/"+h.container] = h
	}
}

// describe names the timeshift for people: its name, if it has one, and its short ID.
func (s *timeshift) describe() string {
	if s.name == "" {
		return shortID(s.id)
	}
	return fmt.Sprintf("%s (%s)", s.name, shortID(s.id))
}

func (s *timeshift) appliedTo() []string {
	out := make([]string, len(s.handles))
	for i, h := range s.handles {
		out[i] = h.pod + "/" + h.container
	}
	sort.Strings(out)
	return out
}

func (s *timeshift) toResponse() api.TimeshiftResponse {
	// A running clock has moved on by the time anyone reads this, so whole seconds do.
	// A frozen one stands at exactly this time.
	layout := time.RFC3339
	if s.frozen {
		layout = time.RFC3339Nano
	}
	r := api.TimeshiftResponse{
		ID:            s.id,
		Name:          s.name,
		Namespace:     s.namespace,
		LabelSelector: s.labelSelector,
		Time:          s.effectiveTime().UTC().Format(layout),
		Frozen:        s.frozen,
		CreatedAt:     s.createdAt.UTC().Format(time.RFC3339Nano),
		AppliedTo:     s.appliedTo(),
		Warnings:      s.warnings,
	}
	if !s.expiresAt.IsZero() {
		r.ExpiresAt = s.expiresAt.UTC().Format(time.RFC3339Nano)
	}
	return r
}

// controller is the HTTP server's state.
type controller struct {
	k8s        kubernetes.Interface
	agents     AgentPool
	store      *store
	mu         sync.RWMutex
	timeshifts map[string]*timeshift
	// reserved holds containers a createTimeshift is in the middle of injecting, so
	// two concurrent creates cannot both claim the same one.
	reserved map[string]bool
	// reservedNames holds the names of those creates, for the same reason.
	reservedNames map[string]bool
	// persistMu serialises writes of the registry to the store. Without it two
	// concurrent persists can reach the ConfigMap out of order, and a stale
	// snapshot overwrites a newer one.
	persistMu sync.Mutex
	// unsaved is set when a persist failed, for the sweeper to try again.
	unsaved atomic.Bool
	// background counts the sweeper and the pod workers.
	background sync.WaitGroup
	// concurrency bounds simultaneous agent calls within one request (0 = default).
	concurrency int
	met         *metrics
	log         *slog.Logger
	recorder    record.EventRecorder // nil = no events posted
	pods        cache.Store          // the pod watcher's; set by startPodWatcher
	podQueue    *podQueue            // the same
}

func newController(k8s kubernetes.Interface, agents AgentPool, st *store, logger *slog.Logger) *controller {
	return &controller{
		k8s:           k8s,
		agents:        agents,
		store:         st,
		timeshifts:    make(map[string]*timeshift),
		reserved:      make(map[string]bool),
		reservedNames: make(map[string]bool),
		met:           newMetrics(),
		log:           logger.With("component", "controller"),
	}
}

// setRecorder sets the Kubernetes EventRecorder used to post TTL-expiry events
// on pods. Must be called before the sweeper starts.
func (c *controller) setRecorder(r record.EventRecorder) { c.recorder = r }

// parallel runs fn(0..n-1) with at most c.concurrency calls in flight and waits
// for all of them. Callers write results into their own slice index, so no
// locking is needed there.
func (c *controller) parallel(n int, fn func(i int)) {
	limit := c.concurrency
	if limit <= 0 {
		limit = defaultConcurrency
	}
	if limit > n {
		limit = n
	}
	if limit <= 1 {
		for i := 0; i < n; i++ {
			fn(i)
		}
		return
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, limit)
	for i := 0; i < n; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			fn(i)
		}(i)
	}
	wg.Wait()
}

// persist snapshots the current registry and writes it to the backing store.
// Encoding happens under a read lock (µs); the ConfigMap write happens outside.
// Errors are logged but not fatal — in-memory state is always authoritative — and
// the sweeper tries again.
//
// The write is detached from ctx: the change is already made in memory, and a
// client that hangs up must not leave the store behind it.
func (c *controller) persist(ctx context.Context) {
	if c.store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()

	// Held across both the encode and the flush, so whichever persist runs last
	// also encodes last and writes the newest state.
	c.persistMu.Lock()
	defer c.persistMu.Unlock()
	c.mu.RLock()
	data, err := c.store.encode(c.timeshifts)
	c.mu.RUnlock()
	if err != nil {
		c.unsaved.Store(true)
		c.log.Error("persist: encode", "err", err)
		return
	}
	if err := c.store.flush(ctx, data); err != nil {
		c.unsaved.Store(true)
		c.log.Error("persist", "err", err)
		return
	}
	c.unsaved.Store(false)
}

// restore loads the timeshift registry from the backing store and resets the
// Prometheus active gauge to match. A missing ConfigMap (first run) or a nil
// store are both treated as no-ops.
//
// If the state cannot be read the controller must not carry on without it: the
// next persist would overwrite it, and the containers it lists would stay on a fake
// clock that nothing tracks.
func (c *controller) restore(ctx context.Context) error {
	if c.store == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	timeshifts, err := c.store.load(ctx)
	if err != nil {
		return err
	}
	if len(timeshifts) == 0 {
		return nil
	}
	c.mu.Lock()
	c.timeshifts = timeshifts
	c.mu.Unlock()
	c.met.timeshiftsActive.Set(float64(len(timeshifts)))
	c.log.Info("restored timeshifts from store", "count", len(timeshifts))
	return nil
}

// restoreWithRetry calls restore until it succeeds, up to tries times, so that a
// short API server outage at startup does not stop the controller.
func (c *controller) restoreWithRetry(ctx context.Context, tries int, wait time.Duration) error {
	for i := 1; ; i++ {
		err := c.restore(ctx)
		if err == nil || i >= tries {
			return err
		}
		c.log.Warn("could not read the saved timeshifts; will retry", "err", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

// shortID returns the first 8 characters of an id for logs, or all of it if it
// is shorter (a malformed id must not crash a log line).
func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// injectTask is one running container to inject.
type injectTask struct {
	pod    *corev1.Pod
	status corev1.ContainerStatus
}

// containerStatuses returns the state of each container of pod that runs as long as the pod
// does. That includes its sidecars, which Kubernetes lists among the init containers. The
// other init containers are left out: they end before the pod starts.
func containerStatuses(pod *corev1.Pod) []corev1.ContainerStatus {
	sidecar := make(map[string]bool)
	for _, ic := range pod.Spec.InitContainers {
		if ic.RestartPolicy != nil && *ic.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			sidecar[ic.Name] = true
		}
	}
	all := slices.Clone(pod.Status.ContainerStatuses)
	for _, cs := range pod.Status.InitContainerStatuses {
		if sidecar[cs.Name] {
			all = append(all, cs)
		}
	}
	return all
}

// runningContainers lists the running containers of the pods, in order.
func runningContainers(pods []corev1.Pod) []injectTask {
	var out []injectTask
	for i := range pods {
		for _, cs := range containerStatuses(&pods[i]) {
			if cs.State.Running == nil || cs.ContainerID == "" {
				continue
			}
			out = append(out, injectTask{pod: &pods[i], status: cs})
		}
	}
	return out
}

// injectContainers puts each task's container on the clock, in parallel, and
// returns the resulting handles in task order. Per-container errors are logged
// but not fatal so that one bad container does not abort the rest. lost lists the
// containers among the failures that may have been injected all the same.
func (c *controller) injectContainers(ctx context.Context, tasks []injectTask, clk clock) (handles, lost []containerHandle, warnings []string) {
	results := make([]containerHandle, len(tasks))
	errs := make([]error, len(tasks))
	c.parallel(len(tasks), func(i int) {
		t := tasks[i]
		results[i] = containerHandle{
			pod:         t.pod.Name,
			container:   t.status.Name,
			nodeIP:      t.pod.Status.HostIP,
			containerID: t.status.ContainerID,
		}
		hid, err := c.agents.Inject(ctx, results[i].nodeIP, t.status.ContainerID, clk.effectiveTime(), clk.frozen)
		if err != nil {
			c.log.Warn("inject failed",
				"pod", t.pod.Namespace+"/"+t.pod.Name,
				"container", t.status.Name,
				"err", err)
			c.met.injectTotal.WithLabelValues("error").Inc()
			errs[i] = err
			return
		}
		c.met.injectTotal.WithLabelValues("success").Inc()
		results[i].agentHandle = hid
	})
	for i, h := range results {
		if errs[i] == nil {
			handles = append(handles, h)
			continue
		}
		warnings = append(warnings, fmt.Sprintf("%s/%s: %v", h.pod, h.container, errs[i]))
		if outcomeUnknown(errs[i]) {
			lost = append(lost, h)
		}
	}
	return handles, lost, warnings
}

// undoTimeout bounds undoLost, so that a node that is down does not hold up the
// answer to a request for long.
const undoTimeout = 5 * time.Second

// undoLost puts containers whose injection got no reply on the real clock, in case
// the agent did inject them. There is no handle to reset, so it injects "now", which
// takes over any hook that is there, and removes that. Best effort: a container it does
// not reach is logged, and returned. The caller must have claimed the containers, or this
// could undo the work of whoever injects one in the meantime.
func (c *controller) undoLost(ctx context.Context, lost []containerHandle) (left []containerHandle) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), undoTimeout)
	defer cancel()
	failed := make([]bool, len(lost))
	c.parallel(len(lost), func(i int) {
		h := lost[i]
		hid, err := c.agents.Inject(ctx, h.nodeIP, h.containerID, time.Now(), false)
		if err != nil {
			if !isAgentNotFound(err) {
				failed[i] = true
				c.log.Warn("the agent did not answer an injection and cannot be reached to undo it; the container may be on a fake clock",
					"pod", h.pod, "container", h.container, "err", err)
			}
			return
		}
		c.discard(ctx, containerHandle{nodeIP: h.nodeIP, agentHandle: hid})
	})
	for i, h := range lost {
		if failed[i] {
			left = append(left, h)
		}
	}
	return left
}

// injectFailedError is returned by createTimeshift when every injection failed.
type injectFailedError struct{ failures []string }

func (e *injectFailedError) Error() string {
	return "no container could be put on the fake clock: " + strings.Join(e.failures, "; ")
}

// createTimeshift lists pods matching ns+labelSel, injects target into each running
// container via the per-node agent, and registers the timeshift. name may be empty.
func (c *controller) createTimeshift(ctx context.Context, name, ns, labelSel string, target time.Time, ttl time.Duration, freeze bool) (*timeshift, error) {
	pods, err := c.k8s.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{
		LabelSelector: labelSel,
	})
	if err != nil {
		return nil, fmt.Errorf("list pods: %w", err)
	}
	if len(pods.Items) == 0 {
		return nil, &notFoundError{fmt.Sprintf("no pods in namespace %q match selector %q", ns, labelSel)}
	}

	// Claim the containers before injecting, so a concurrent create for an
	// overlapping selector is refused instead of injecting the same containers
	// and leaving two timeshifts that each believe they own the clock.
	release, err := c.reserve(name, ns, pods.Items)
	if err != nil {
		return nil, err
	}
	defer release()

	clk := newClock(target, freeze)
	tasks := runningContainers(pods.Items)
	handles, lost, warnings := c.injectContainers(ctx, tasks, clk)
	if err := ctx.Err(); err != nil {
		// The caller gave up part-way. Nothing records these injections, so undo them.
		undoCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		for _, f := range c.releaseHandles(undoCtx, ns, handles) {
			c.log.Error("could not undo an abandoned create; the container is still on a fake clock and no timeshift tracks it",
				"pod", ns+"/"+f.h.pod, "container", f.h.container, "err", f.err)
		}
		c.undoLost(ctx, lost)
		return nil, err
	}
	if len(handles) == 0 {
		if len(warnings) > 0 {
			c.undoLost(ctx, lost)
			return nil, &injectFailedError{failures: warnings}
		}
		return nil, fmt.Errorf("no running containers found in matched pods")
	}

	now := time.Now()
	s := newTimeshift()
	s.id = newID()
	s.name = name
	s.namespace = ns
	s.labelSelector = labelSel
	s.setClock(clk)
	s.ttl = ttl
	s.createdAt = now
	s.handles = handles
	s.recordInjections(handles, lost)
	if ttl > 0 {
		s.expiresAt = now.Add(ttl)
	}

	c.mu.Lock()
	c.timeshifts[s.id] = s
	snapshot := s.clone()
	c.mu.Unlock()
	snapshot.warnings = warnings

	c.met.timeshiftsActive.Inc()
	c.persist(ctx)
	release() // or the pod watcher would leave them alone
	c.queueLatecomers(s, tasks)

	ttlStr := "none"
	if ttl > 0 {
		ttlStr = ttl.String()
	}
	mode := "advancing"
	if freeze {
		mode = "frozen"
	}
	c.log.Info("created timeshift",
		"timeshift_id", shortID(snapshot.id),
		"timeshift_name", name,
		"namespace", ns,
		"selector", labelSel,
		"target", snapshot.effectiveTime().UTC().Format(time.RFC3339),
		"mode", mode,
		"ttl", ttlStr,
		"containers", len(handles))
	return snapshot, nil
}

// listTimeshifts returns all active timeshifts sorted oldest-first.
func (c *controller) listTimeshifts() []api.TimeshiftResponse {
	c.mu.RLock()
	out := make([]*timeshift, 0, len(c.timeshifts))
	for _, s := range c.timeshifts {
		out = append(out, s.clone())
	}
	c.mu.RUnlock()

	sort.Slice(out, func(i, j int) bool {
		return out[i].createdAt.Before(out[j].createdAt)
	})
	responses := make([]api.TimeshiftResponse, len(out))
	for i, s := range out {
		responses[i] = s.toResponse()
	}
	return responses
}

// getTimeshift returns a snapshot of the timeshift with the given ID or name, or
// a notFoundError.
func (c *controller) getTimeshift(ref string) (*timeshift, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	s, err := c.findLocked(ref)
	if err != nil {
		return nil, err
	}
	return s.clone(), nil
}

// lookup returns the registered timeshift itself, for callers that must lock its
// op mutex and then mutate it. Everything else uses getTimeshift. ref may be a
// name, so afterwards use the ID of the result, not ref, as a key.
func (c *controller) lookup(ref string) (*timeshift, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.findLocked(ref)
}

// findLocked finds a timeshift by its ID or name. The two cannot be confused:
// checkName refuses a name that looks like an ID. c.mu must be held.
func (c *controller) findLocked(ref string) (*timeshift, error) {
	if s := c.timeshifts[ref]; s != nil {
		return s, nil
	}
	if ref != "" {
		for _, s := range c.timeshifts {
			if s.name == ref {
				return s, nil
			}
		}
	}
	return nil, &notFoundError{fmt.Sprintf("timeshift %q not found", ref)}
}

// checkName reports what is wrong with the name of a new timeshift, or nil.
func checkName(name string) error {
	if len(validation.IsDNS1123Label(name)) > 0 {
		return fmt.Errorf("name %q: use at most 63 lowercase letters, digits and hyphens, with a letter or digit at each end", name)
	}
	if b, err := hex.DecodeString(name); err == nil && len(b) == idBytes {
		return fmt.Errorf("name %q looks like a timeshift ID", name)
	}
	return nil
}

// registered reports whether s is still the timeshift registered under its id,
// i.e. was not deleted while the caller waited for its op lock.
func (c *controller) registered(s *timeshift) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.timeshifts[s.id] == s
}

// updateFailedError is returned when an update reached no container at all.
// The registry is left as it was, so the response never claims a clock that no
// container is running.
type updateFailedError struct{ failures []string }

func (e *updateFailedError) Error() string {
	return "no container accepted the update: " + strings.Join(e.failures, "; ")
}

// updateResult is what updating one container produced.
type updateResult struct {
	newHandle string // set when the container had to be re-injected
	err       error
}

// updateHandle sets one container's clock. If the agent has forgotten the handle
// (it restarted) the container is injected again and the new handle returned.
func (c *controller) updateHandle(ctx context.Context, h containerHandle, clk clock) updateResult {
	err := c.agents.SetTime(ctx, h.nodeIP, h.agentHandle, clk.effectiveTime(), clk.frozen)
	if err == nil {
		c.met.setTimeTotal.WithLabelValues("success").Inc()
		return updateResult{}
	}
	c.met.setTimeTotal.WithLabelValues("error").Inc()
	if !isAgentNotFound(err) {
		c.log.Warn("SetTime failed", "handle", shortID(h.agentHandle), "pod", h.pod, "err", err)
		return updateResult{err: err}
	}
	// Agent restarted — re-inject the container.
	c.log.Info("re-injecting container after agent restart",
		"handle", shortID(h.agentHandle),
		"container_id", h.containerID)
	newHandle, injErr := c.agents.Inject(ctx, h.nodeIP, h.containerID, clk.effectiveTime(), clk.frozen)
	if injErr != nil {
		c.log.Warn("re-inject failed", "container_id", h.containerID, "err", injErr)
		c.met.injectTotal.WithLabelValues("error").Inc()
		return updateResult{err: injErr}
	}
	c.met.injectTotal.WithLabelValues("success").Inc()
	return updateResult{newHandle: newHandle}
}

// updateTimeshift calls SetTime on every agent handle for the timeshift and updates the
// registered target time. If an agent handle is gone (agent restarted), it re-injects
// the container and updates the stored handle before retrying.
//
// If the containers are reached only in part, the update stands and the returned
// snapshot lists the ones missed in its warnings. If none is reached it fails and
// the registry keeps its previous clock. reconcile puts the ones that were missed on
// the clock of the registry.
func (c *controller) updateTimeshift(ctx context.Context, id string, target time.Time, freeze bool) (*timeshift, error) {
	s, err := c.lookup(id)
	if err != nil {
		return nil, err
	}
	s.op.Lock()
	defer s.op.Unlock()
	return c.updateLocked(ctx, s, newClock(target, freeze))
}

// updateLocked is updateTimeshift for a caller that already holds s.op.
func (c *controller) updateLocked(ctx context.Context, s *timeshift, clk clock) (*timeshift, error) {
	// The timeshift may have been deleted while we waited for its lock.
	if !c.registered(s) {
		return nil, &notFoundError{fmt.Sprintf("timeshift %q not found", s.id)}
	}

	// Snapshot handles so gRPC calls happen outside the lock.
	c.mu.RLock()
	ending := s.ending
	handles := make([]containerHandle, len(s.handles))
	copy(handles, s.handles)
	c.mu.RUnlock()
	if ending {
		return nil, &endingError{s.describe()}
	}

	results := make([]updateResult, len(handles))
	c.parallel(len(handles), func(i int) {
		results[i] = c.updateHandle(ctx, handles[i], clk)
	})

	var failures []string
	for i, r := range results {
		if r.err != nil {
			failures = append(failures, fmt.Sprintf("%s/%s: %v", handles[i].pod, handles[i].container, r.err))
		}
	}
	if len(handles) > 0 && len(failures) == len(handles) {
		// An agent that did not answer in time can have made the change all the same.
		// The timeshift keeps its clock, so have reconcile put them all back on that.
		c.mu.Lock()
		for i := range s.handles {
			s.handles[i].missed = true
		}
		c.mu.Unlock()
		c.persist(ctx)
		return nil, &updateFailedError{failures: failures}
	}

	c.mu.Lock()
	// Apply re-injected handle IDs. The op lock keeps the handle list unchanged
	// since the snapshot, so the indexes still line up.
	for i, r := range results {
		if i >= len(s.handles) || s.handles[i].containerID != handles[i].containerID {
			continue
		}
		s.handles[i].missed = r.err != nil
		if r.newHandle != "" {
			s.handles[i].agentHandle = r.newHandle
		}
	}
	s.setClock(clk)
	snapshot := s.clone()
	snapshot.warnings = failures
	c.mu.Unlock()
	c.persist(ctx)
	return snapshot, nil
}

// advanceTimeshift advances the timeshift's clock by delta. For advancing
// timeshifts the stored offset grows by delta; for frozen ones frozenAt shifts
// by delta. All agent handles are updated immediately via SetTime.
//
// The clock keeps its mode: advancing a frozen timeshift leaves it frozen at the
// new instant. freeze=true additionally freezes a running one at the shifted
// instant; it can never thaw a frozen one, which takes an absolute-time update.
func (c *controller) advanceTimeshift(ctx context.Context, id string, delta time.Duration, freeze bool) (*timeshift, error) {
	s, err := c.lookup(id)
	if err != nil {
		return nil, err
	}
	s.op.Lock()
	defer s.op.Unlock()

	c.mu.RLock()
	clk := s.clock()
	c.mu.RUnlock()

	target := clk.effectiveTime().Add(delta)
	if freeze || clk.frozen {
		// The store and the API write the time as RFC 3339, which has four-digit years.
		if y := target.UTC().Year(); y < 0 || y > 9999 {
			return nil, &invalidError{"the shifted time is outside the years 0 to 9999"}
		}
		return c.updateLocked(ctx, s, newClock(target, true))
	}
	if !shiftInRange(target) {
		return nil, &invalidError{outOfRangeMsg}
	}
	clk.offset += delta
	return c.updateLocked(ctx, s, clk)
}

// releaseError is returned when a delete could not reset every container. The
// timeshift is kept, holding just those containers, so the delete can be retried.
type releaseError struct {
	remaining int
	failures  []string
}

func (e *releaseError) Error() string {
	return fmt.Sprintf("%d container(s) could not be reset to real time, so the timeshift was kept to retry: %s",
		e.remaining, strings.Join(e.failures, "; "))
}

// deleteTimeshift resets all handles to real time and removes the timeshift.
// The timeshift leaves the registry only once every container is back on the
// real clock; if some cannot be reset it stays, holding just those, and the
// caller is told so the delete can be retried. Dropping it first would leave
// containers on a fake clock that nothing tracks any more.
func (c *controller) deleteTimeshift(ctx context.Context, id string) error {
	s, err := c.lookup(id)
	if err != nil {
		return err
	}
	s.op.Lock()
	defer s.op.Unlock()
	if !c.registered(s) {
		return &notFoundError{fmt.Sprintf("timeshift %q not found", id)}
	}

	_, failed := c.end(ctx, s)
	if len(failed) > 0 {
		failures := make([]string, len(failed))
		for i, f := range failed {
			failures[i] = fmt.Sprintf("%s/%s: %v", f.h.pod, f.h.container, f.err)
		}
		return &releaseError{remaining: len(failed), failures: failures}
	}
	c.log.Info("deleted timeshift", "timeshift_id", shortID(s.id), "timeshift_name", s.name)
	return nil
}

// end puts the containers of s back on the real clock, for a delete or an expiry,
// and removes it from the registry. The containers that could not be reset are
// returned, and s then stays registered holding just those, marked as ending. before
// is s as it was. The caller holds s.op and has checked that s is registered.
func (c *controller) end(ctx context.Context, s *timeshift) (before *timeshift, failed []failedRelease) {
	c.mu.Lock()
	s.ending = true
	before = s.clone()
	var lost []containerHandle
	for key, h := range s.lost {
		if c.ownedByOtherLocked(s, h) {
			delete(s.lost, key) // that timeshift's injection replaced this one
			continue
		}
		claim := containerKey(s.namespace, h.pod, h.container)
		if c.reserved[claim] {
			continue // the request that has it is about to replace it
		}
		c.reserved[claim] = true
		lost = append(lost, h)
	}
	c.mu.Unlock()

	failed = c.releaseHandles(ctx, before.namespace, before.handles)
	left := c.undoLost(ctx, lost)

	c.mu.Lock()
	for _, h := range lost {
		delete(c.reserved, containerKey(s.namespace, h.pod, h.container))
		if !slices.Contains(left, h) {
			delete(s.lost, h.pod+"/"+h.container)
		}
	}
	if len(failed) == 0 {
		delete(c.timeshifts, s.id)
		c.met.timeshiftsActive.Dec()
	} else {
		s.handles = failedHandles(failed)
		s.resetFailures++
	}
	c.mu.Unlock()
	c.persist(ctx)
	return before, failed
}

// ownedByOtherLocked reports whether a timeshift other than s has a handle for the very
// container that h is about. c.mu must be held.
func (c *controller) ownedByOtherLocked(s *timeshift, h containerHandle) bool {
	for _, other := range c.timeshifts {
		if other == s || other.namespace != s.namespace {
			continue
		}
		for _, o := range other.handles {
			if o.pod == h.pod && o.container == h.container && o.containerID == h.containerID {
				return true
			}
		}
	}
	return false
}

// failedRelease is a container that could not be reset, and why.
type failedRelease struct {
	h   containerHandle
	err error
}

func failedHandles(f []failedRelease) []containerHandle {
	out := make([]containerHandle, len(f))
	for i := range f {
		out[i] = f[i].h
	}
	return out
}

// releaseHandles puts every container back on the real clock and takes the
// hooks out, in parallel, and returns the containers that could not be reset.
// A container whose pod has gone away (or whose container was replaced) counts
// as done: there is nothing left to reset.
func (c *controller) releaseHandles(ctx context.Context, ns string, handles []containerHandle) []failedRelease {
	errs := make([]error, len(handles))
	c.parallel(len(handles), func(i int) {
		errs[i] = c.releaseHandle(ctx, ns, handles[i])
	})
	var failed []failedRelease
	for i, err := range errs {
		if err != nil {
			failed = append(failed, failedRelease{h: handles[i], err: err})
		}
	}
	return failed
}

// releaseHandle resets one container to real time, then removes its hook.
//
// The reset is what matters, so it comes first and its failure is what fails
// the release. Removing the hook only gives back the kernel's fast path for
// clock reads, so a failure there is logged and not retried.
func (c *controller) releaseHandle(ctx context.Context, ns string, h containerHandle) error {
	err := c.agents.Reset(ctx, h.nodeIP, h.agentHandle)
	if err != nil && isAgentNotFound(err) {
		// The agent has lost the handle. After a graceful shutdown it resets
		// every clock first, but after a crash the hooks are still in the
		// processes with the old offset. Injecting "now" takes the existing hook
		// over (the agent reuses it) and sets it to real time in the same step.
		c.log.Info("reset: agent has forgotten the handle, taking the container over",
			"handle", shortID(h.agentHandle), "container_id", h.containerID)
		newHandle, injErr := c.agents.Inject(ctx, h.nodeIP, h.containerID, time.Now(), false)
		if injErr == nil {
			h.agentHandle = newHandle
			err = nil
		} else if isAgentNotFound(injErr) || c.gone(ctx, ns, h) {
			err = nil // the container no longer exists: nothing to reset
		} else {
			err = injErr
		}
	}
	if err != nil {
		if c.gone(ctx, ns, h) {
			c.met.resetTotal.WithLabelValues("gone").Inc()
			return nil
		}
		c.met.resetTotal.WithLabelValues("error").Inc()
		c.log.Warn("reset failed", "handle", shortID(h.agentHandle), "pod", h.pod, "err", err)
		return err
	}
	c.met.resetTotal.WithLabelValues("success").Inc()

	if rerr := c.agents.Release(ctx, h.nodeIP, h.agentHandle); rerr != nil && !isAgentNotFound(rerr) && !isUnimplemented(rerr) {
		c.log.Warn("could not remove the clock hook (the container is on real time, but each clock read still costs a syscall)",
			"handle", shortID(h.agentHandle), "pod", h.pod, "err", rerr)
	}
	return nil
}

// gone reports whether the container behind h no longer exists: its pod was
// deleted, or the container was restarted under a new id. If the question
// cannot be answered it reports false, which keeps the retry going.
func (c *controller) gone(ctx context.Context, ns string, h containerHandle) bool {
	pod, err := c.k8s.CoreV1().Pods(ns).Get(ctx, h.pod, metav1.GetOptions{})
	if err != nil {
		return k8serrors.IsNotFound(err)
	}
	for _, cs := range containerStatuses(pod) {
		if cs.Name == h.container {
			return cs.ContainerID != h.containerID || cs.State.Running == nil
		}
	}
	return true // the pod no longer has a container of that name
}

// startSweeper starts a goroutine that resets and removes expired timeshifts on
// each tick of sweepInterval, and saves the registry if the last attempt to do so
// failed. The goroutine exits when ctx is cancelled, but finishes what it is doing.
func (c *controller) startSweeper(ctx context.Context, sweepInterval time.Duration) {
	c.background.Go(func() {
		ticker := time.NewTicker(sweepInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				c.sweepExpired(ctx)
				if c.unsaved.Load() {
					c.persist(ctx)
				}
			}
		}
	})
}

// waitBackground waits until the sweeper and the pod workers have stopped, which
// they do once their context is cancelled, or until ctx ends.
func (c *controller) waitBackground(ctx context.Context) {
	done := make(chan struct{})
	go func() { c.background.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		c.log.Warn("stopping before the sweeper and the pod watcher have finished")
	}
}

// sweepExpired resets and removes every timeshift whose TTL has passed. The TTL
// is the safety net that stops a forgotten timeshift leaving a service on a fake
// clock, so an expired timeshift is removed only once its containers are
// confirmed back on real time. One whose reset fails stays, holding just the
// containers still faked, and is retried on the next sweep.
func (c *controller) sweepExpired(ctx context.Context) {
	now := time.Now()
	c.mu.RLock()
	var expired []*timeshift
	for _, s := range c.timeshifts {
		if s.expired(now) {
			expired = append(expired, s)
		}
	}
	c.mu.RUnlock()

	for _, s := range expired {
		if ctx.Err() != nil {
			return
		}
		// An update or delete is already working on it; the next sweep will see it.
		if !s.op.TryLock() {
			continue
		}
		// Once begun it is finished, even if the controller is told to stop.
		c.expire(context.WithoutCancel(ctx), s, now)
		s.op.Unlock()
	}
}

// expire resets one expired timeshift. The caller holds s.op.
func (c *controller) expire(ctx context.Context, s *timeshift, now time.Time) {
	if !c.registered(s) {
		return
	}
	snapshot, failed := c.end(ctx, s)
	if len(failed) > 0 {
		attempts := snapshot.resetFailures + 1
		c.log.Warn("expired timeshift could not be fully reset; will retry",
			"timeshift_id", shortID(s.id), "timeshift_name", s.name, "containers_still_faked", len(failed), "attempt", attempts)
		if attempts <= maxResetFailureEvents {
			c.postResetFailedEvents(snapshot, failed)
		}
		return
	}

	c.log.Info("expiring timeshift",
		"timeshift_id", shortID(s.id),
		"timeshift_name", s.name,
		"overdue", now.Sub(snapshot.expiresAt).Round(time.Millisecond).String())
	c.met.sweepExpiredTotal.Inc()
	c.postExpiryEvents(snapshot)
}

// postExpiryEvents emits a Kubernetes Event on each unique pod targeted by s,
// recording that the timeshift expired and which time it had been set to.
// No-op when c.recorder is nil.
func (c *controller) postExpiryEvents(s *timeshift) {
	if c.recorder == nil {
		return
	}
	msg := fmt.Sprintf("Timeshift %s (target: %s) expired after %s",
		s.describe(), s.effectiveTime().UTC().Format(time.RFC3339), s.ttl.String())

	seen := make(map[string]bool, len(s.handles))
	for _, h := range s.handles {
		if seen[h.pod] {
			continue
		}
		seen[h.pod] = true
		podRef := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      h.pod,
				Namespace: s.namespace,
			},
		}
		c.recorder.Event(podRef, corev1.EventTypeNormal, "TimeshiftExpired", msg)
	}
}

// postResetFailedEvents warns on each pod whose container could not be put back
// on the real clock after its timeshift expired, because that pod is still
// running on fake time. No-op when c.recorder is nil.
func (c *controller) postResetFailedEvents(s *timeshift, failed []failedRelease) {
	if c.recorder == nil {
		return
	}
	for _, f := range failed {
		podRef := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: f.h.pod, Namespace: s.namespace}}
		c.recorder.Event(podRef, corev1.EventTypeWarning, "TimeshiftResetFailed",
			fmt.Sprintf("Timeshift %s expired but container %s could not be reset to real time and is still on a fake clock; retrying: %v",
				s.describe(), f.h.container, f.err))
	}
}

// ---------------------------------------------------------------------------

type notFoundError struct{ msg string }

func (e *notFoundError) Error() string { return e.msg }

// invalidError means that what the request asks for cannot be done.
type invalidError struct{ msg string }

func (e *invalidError) Error() string { return e.msg }

// endingError is returned for an update of a timeshift that is being removed.
type endingError struct{ timeshift string }

func (e *endingError) Error() string {
	return fmt.Sprintf("timeshift %s is being removed, but some containers could not be reset to real time yet; this is tried again regularly, or delete it again to retry now", e.timeshift)
}

// conflictError is returned by createTimeshift when one or more of the
// resolved containers is already tracked by an active timeshift.
type conflictError struct{ entries []conflictEntry }

type conflictEntry struct {
	pod       string
	container string
	owner     string // the timeshift's name or ID; empty when a create in flight is claiming it
}

// nameTakenError is returned by createTimeshift when an active timeshift, or a
// create in flight, already has the name.
type nameTakenError struct{ name string }

func (e *nameTakenError) Error() string {
	return fmt.Sprintf("the name %q is already used by an active timeshift", e.name)
}

func (e *conflictError) Error() string {
	parts := make([]string, len(e.entries))
	for i, ce := range e.entries {
		owner := "another request in progress"
		if ce.owner != "" {
			owner = "timeshift " + ce.owner
		}
		parts[i] = fmt.Sprintf("%s/%s (%s)", ce.pod, ce.container, owner)
	}
	return "containers already have an active timeshift: " + strings.Join(parts, ", ")
}

// occupiedContainers returns a map of "namespace\x00pod\x00container" → the timeshift's
// name, or its ID if it has none, for every container currently tracked by an active timeshift.
// Must be called with c.mu held for reading.
func (c *controller) occupiedContainers() map[string]string {
	m := make(map[string]string)
	for _, s := range c.timeshifts {
		for _, h := range s.handles {
			key := s.namespace + "\x00" + h.pod + "\x00" + h.container
			m[key] = cmp.Or(s.name, s.id)
		}
	}
	return m
}

func containerKey(ns, pod, container string) string {
	return ns + "\x00" + pod + "\x00" + container
}

// conflictsLocked returns the keys of the running containers in pods that are
// free, or a conflictError naming the ones that are not. c.mu must be held.
func (c *controller) conflictsLocked(ns string, pods []corev1.Pod) ([]string, error) {
	occupied := c.occupiedContainers()
	var keys []string
	var conflicts []conflictEntry
	for _, t := range runningContainers(pods) {
		key := containerKey(ns, t.pod.Name, t.status.Name)
		if owner, ok := occupied[key]; ok {
			conflicts = append(conflicts, conflictEntry{pod: t.pod.Name, container: t.status.Name, owner: owner})
		} else if c.reserved[key] {
			conflicts = append(conflicts, conflictEntry{pod: t.pod.Name, container: t.status.Name})
		} else {
			keys = append(keys, key)
		}
	}
	if len(conflicts) > 0 {
		return nil, &conflictError{entries: conflicts}
	}
	return keys, nil
}

// reserve atomically checks that none of the running containers in pods is
// taken, nor the name, and claims them all, so a concurrent create cannot slip between the
// check and the registration. The returned function releases the claim; call it
// once the timeshift is registered (or the create has failed).
func (c *controller) reserve(name, ns string, pods []corev1.Pod) (func(), error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if name != "" {
		if _, err := c.findLocked(name); err == nil || c.reservedNames[name] {
			return nil, &nameTakenError{name}
		}
	}
	keys, err := c.conflictsLocked(ns, pods)
	if err != nil {
		return nil, err
	}
	if name != "" {
		c.reservedNames[name] = true
	}
	for _, k := range keys {
		c.reserved[k] = true
	}
	return sync.OnceFunc(func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.reservedNames, name)
		for _, k := range keys {
			delete(c.reserved, k)
		}
	}), nil
}

// isAgentNotFound reports whether err (possibly wrapped) is a gRPC NOT_FOUND status,
// indicating the agent restarted and lost its in-memory handle.
func isAgentNotFound(err error) bool {
	for e := err; e != nil; e = errors.Unwrap(e) {
		if s, ok := grpcstatus.FromError(e); ok {
			return s.Code() == codes.NotFound
		}
	}
	return false
}

// outcomeUnknown reports whether err leaves open if the agent did what it was asked:
// the call was cancelled, ran out of time, or lost its connection.
func outcomeUnknown(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	switch grpcstatus.Code(err) {
	case codes.Canceled, codes.DeadlineExceeded, codes.Unavailable:
		return true
	}
	return false
}

// isUnimplemented reports whether err is a gRPC UNIMPLEMENTED status: an agent
// older than the RPC being called.
func isUnimplemented(err error) bool {
	for e := err; e != nil; e = errors.Unwrap(e) {
		if s, ok := grpcstatus.FromError(e); ok {
			return s.Code() == codes.Unimplemented
		}
	}
	return false
}

// idBytes is the length of a timeshift ID before it is written in hex.
const idBytes = 16

func newID() string {
	var b [idBytes]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("controller: rand.Read: %v", err))
	}
	return hex.EncodeToString(b[:])
}
