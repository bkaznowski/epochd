//go:build linux

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/bkaznowski/epochd/internal/agentpb"
	"github.com/bkaznowski/epochd/internal/inject"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ---------------------------------------------------------------------------
// What the server needs from the machine it runs on
// ---------------------------------------------------------------------------

// hook is the clock hook installed in one process.
type hook interface {
	Pid() int
	SetTime(target time.Time) error
	Freeze(target time.Time) error
	Uninstall() error
	// Verify reports whether the process is still there and still hooked.
	Verify() error
	Generation() uint32
	StateAddr() uintptr
}

// injector finds a container's processes and hooks them. The real one drives
// ptrace; tests substitute a fake so the server's logic can be exercised without
// touching real processes.
type injector interface {
	// pids lists the processes of a container, its init first.
	pids(containerID string) ([]int, error)
	// scan looks at every process of the node once and returns a pids for that
	// moment, to look up many containers for the price of one.
	scan() (pids func(containerID string) ([]int, error), err error)
	// holds reports whether pid is a running process of the container right now.
	holds(containerID string, pid int) bool
	// inject hooks pid's clock, reusing hooks it already carries.
	inject(pid int, target time.Time, freeze bool) (hook, error)
	// adopt returns a hook for a process that already carries one, or
	// inject.ErrNotInjected.
	adopt(pid int) (hook, error)
}

// ---------------------------------------------------------------------------
// Server implementation
// ---------------------------------------------------------------------------

// handleEntry is one Inject: every process of a container that was hooked for it.
type handleEntry struct {
	mu          sync.Mutex
	procs       []hook // injected processes, in the order they were hooked
	lastTarget  time.Time
	containerID string // bare container ID, for Status and for finding new processes

	// State for sync, which keeps processes started later on the same clock.
	appliedAt time.Time    // when lastTarget was written; an advancing clock runs on from there
	frozen    bool         // lastTarget is a fixed instant
	onReal    bool         // Reset put the processes back on the real clock
	stopped   bool         // released, forgotten or superseded: sync leaves it alone
	failures  map[int]int  // consecutive failed hook attempts, by pid
	behind    map[int]bool // the processes, by pid, that did not take the last change of the clock
	// resetFn overrides reset behaviour; nil means set every process to the real time.
	// Populated by tests to avoid needing a real PID for process_vm_writev.
	resetFn func() error
}

// clock returns the time the handle's processes should read now. The caller holds e.mu.
func (e *handleEntry) clock() time.Time {
	if e.frozen {
		return e.lastTarget
	}
	return time.Now().Add(e.lastTarget.Sub(e.appliedAt))
}

func (e *handleEntry) resetNow() error {
	if e.resetFn != nil {
		return e.resetFn()
	}
	_, err := e.applyAll(time.Now(), false, nil, nil)
	return err
}

// outcome of applying a change to one process.
type outcome int

const (
	applied outcome = iota
	gone            // the process exited, or exec'd and lost the hooks: drop it
	failed          // it is alive but the change did not land
)

// classify decides what an error from a hook means for that process.
func classify(err error) outcome {
	switch {
	case err == nil:
		return applied
	case errors.Is(err, unix.ESRCH), errors.Is(err, inject.ErrHooksLost):
		return gone
	default:
		return failed
	}
}

// apply is applyAll for a change that is good enough if some process took it: it
// returns an error only if none did. sync tries the others again.
func (e *handleEntry) apply(target time.Time, freeze bool, reinject func(pid int) (hook, error), log *slog.Logger) error {
	ok, err := e.applyAll(target, freeze, reinject, log)
	if ok > 0 {
		return nil
	}
	return err
}

// applyAll sets every process of the handle to target (frozen or advancing).
// Processes that have exited are dropped. A process that has exec'd, so no
// longer carries the hooks, is hooked afresh through reinject when one is given,
// and dropped otherwise: it reads the real clock.
// It returns how many processes took the change, and the first error of those that
// are alive and did not, or errGone if no process is left at all. The caller holds e.mu.
func (e *handleEntry) applyAll(target time.Time, freeze bool, reinject func(pid int) (hook, error), log *slog.Logger) (ok int, firstErr error) {
	kept := e.procs[:0:0]
	e.behind = nil
	for _, h := range e.procs {
		err := set(h, target, freeze)
		if errors.Is(err, inject.ErrHooksLost) && reinject != nil {
			// The process replaced its address space, or its pid now belongs to a
			// process of someone else, which reinject refuses. Hook it again.
			if nh, rerr := reinject(h.Pid()); rerr == nil {
				h, err = nh, nil
			} else {
				err = rerr
			}
		}
		switch classify(err) {
		case applied:
			ok++
			kept = append(kept, h)
		case gone:
			// nothing left to set: forget it
		default:
			kept = append(kept, h)
			if e.behind == nil {
				e.behind = make(map[int]bool)
			}
			e.behind[h.Pid()] = true
			if firstErr == nil {
				firstErr = fmt.Errorf("pid %d: %w", h.Pid(), err)
			}
			if log != nil {
				log.Warn("clock update failed for a process", "pid", h.Pid(), "err", err)
			}
		}
	}
	e.procs = kept
	if len(e.procs) == 0 {
		return 0, errGone
	}
	return ok, firstErr
}

func set(h hook, target time.Time, freeze bool) error {
	if freeze {
		return h.Freeze(target)
	}
	return h.SetTime(target)
}

// errGone means every process behind a handle has exited.
var errGone = errors.New("every process behind this handle has exited")

type server struct {
	agentpb.UnimplementedAgentServiceServer

	mu      sync.RWMutex
	handles map[string]*handleEntry
	log     *slog.Logger
	inj     injector

	injecting keyedLock // by container ID: one Inject at a time for each
}

func newServer(logger *slog.Logger) *server {
	return newServerWith(logger, realInjector{})
}

func newServerWith(logger *slog.Logger, inj injector) *server {
	return &server{
		handles: make(map[string]*handleEntry),
		log:     logger,
		inj:     inj,
	}
}

// inject and adopt are the injector's, for a process that must belong to the
// container. A pid is only a number: between finding it and using it, the process can
// exit and the number be given to a process that has nothing to do with the container.
// They answer ESRCH for that, as for a process that exited.
func (s *server) inject(containerID string, pid int, target time.Time, freeze bool) (hook, error) {
	if !s.inj.holds(containerID, pid) {
		return nil, errNotInContainer
	}
	return s.inj.inject(pid, target, freeze)
}

func (s *server) adopt(containerID string, pid int) (hook, error) {
	if !s.inj.holds(containerID, pid) {
		return nil, errNotInContainer
	}
	return s.inj.adopt(pid)
}

var errNotInContainer = fmt.Errorf("the process is no longer in the container: %w", unix.ESRCH)

// strays returns the processes of the container that carry the hooks but are not in
// seen, and adds them to it. A process that forked from a hooked one is like that until
// a sync pass finds it: it has its own copy of the hooks, and of the fake time.
func (s *server) strays(containerID string, seen map[int]bool) []hook {
	pids, err := s.inj.pids(containerID)
	if err != nil {
		return nil // the container is gone
	}
	var out []hook
	for _, pid := range pids {
		if seen[pid] {
			continue
		}
		if h, err := s.adopt(containerID, pid); err == nil {
			seen[pid] = true
			out = append(out, h)
		}
	}
	return out
}

// maxStrayPasses bounds how often undo looks again, for a container that never stops
// forking. Two passes are enough unless a process forks just as it is dealt with.
const maxStrayPasses = 5

// undoStrays calls undo for each process of the container that forked from one of
// procs, and from the ones it finds, until there are no more. The caller has dealt with
// procs already: a process that forks before that passes the fake time on, and one that
// forks later does not, so nothing is missed.
func (s *server) undoStrays(ctx context.Context, containerID string, procs []hook, undo func(hook)) {
	seen := pidSet(procs)
	for range maxStrayPasses {
		found := s.strays(containerID, seen)
		if len(found) == 0 || ctx.Err() != nil {
			return
		}
		for _, h := range found {
			undo(h)
		}
	}
}

// drain resets all active handles to the real clock, and the processes that forked from
// theirs since the last sync pass. Called on shutdown so injected processes are not left
// running with a stale fake clock after the agent exits. Errors are logged but do not
// abort the remaining resets.
func (s *server) drain(ctx context.Context) {
	s.mu.RLock()
	snapshot := make([]*handleEntry, 0, len(s.handles))
	for _, e := range s.handles {
		snapshot = append(snapshot, e)
	}
	s.mu.RUnlock()

	if len(snapshot) == 0 {
		return
	}
	s.log.Info("resetting handles on shutdown", "count", len(snapshot))
	for _, e := range snapshot {
		if ctx.Err() != nil {
			s.log.Warn("drain timed out with handles remaining")
			return
		}
		e.mu.Lock()
		before := e.procs
		err := e.resetNow()
		s.undoStrays(ctx, e.containerID, before, func(h hook) {
			if err := h.SetTime(time.Now()); classify(err) == failed {
				s.log.Warn("drain reset failed", "pid", h.Pid(), "err", err)
			}
		})
		e.mu.Unlock()
		if err != nil && !errors.Is(err, errGone) {
			s.log.Warn("drain reset failed", "err", err)
		}
	}
}

// Inject installs the clock hook in every process of the container and returns
// a handle ID for them. If the caller gives up before it is done, nobody will ever
// learn the handle ID, so it takes back what it did.
func (s *server) Inject(ctx context.Context, req *agentpb.InjectRequest) (*agentpb.InjectResponse, error) {
	if req.ContainerId == "" {
		return nil, status.Error(codes.InvalidArgument, "container_id is required")
	}
	if req.TargetTime == nil {
		return nil, status.Error(codes.InvalidArgument, "target_time is required")
	}

	target := req.TargetTime.AsTime()
	freeze := req.Freeze

	// A caller whose first call timed out may try again while that one is still being
	// taken back, which would take back the second one's work as well.
	unlock, err := s.injecting.lock(ctx, req.ContainerId)
	if err != nil {
		return nil, status.FromContextError(err).Err()
	}
	defer unlock()

	pids, err := s.inj.pids(req.ContainerId)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "resolve container %q: %v", req.ContainerId, err)
	}

	entry := &handleEntry{lastTarget: target, appliedAt: time.Now(), frozen: freeze, containerID: req.ContainerId}
	var firstErr error
	for _, pid := range pids {
		if ctx.Err() != nil {
			break
		}
		// Attaches via PTRACE_SEIZE, writes the trampoline, patches the vDSO, and
		// detaches. It converts target→offset right before writing.
		h, err := s.inject(req.ContainerId, pid, target, freeze)
		if err != nil {
			// A process can exit, or refuse, between listing and attaching; the
			// others are still worth hooking.
			s.log.Warn("inject failed for a process of the container", "container", shortID(req.ContainerId), "pid", pid, "err", err)
			if firstErr == nil {
				firstErr = fmt.Errorf("pid %d: %w", pid, err)
			}
			continue
		}
		entry.procs = append(entry.procs, h)
	}
	if err := ctx.Err(); err != nil {
		s.log.Warn("the caller gave up on an inject, taking it back", "container", shortID(req.ContainerId), "pids", pidList(entry.procs), "err", err)
		s.takeBack(context.WithoutCancel(ctx), entry)
		return nil, status.FromContextError(err).Err()
	}
	if len(entry.procs) == 0 {
		return nil, status.Errorf(codes.Internal, "inject container %s: %v", shortID(req.ContainerId), firstErr)
	}

	id := newHandleID()
	// An older handle for this container must not hook new processes with its
	// own, now stale, time.
	for _, old := range s.snapshot() {
		old.mu.Lock()
		if old.containerID == entry.containerID {
			old.stopped = true
		}
		old.mu.Unlock()
	}
	s.mu.Lock()
	s.handles[id] = entry
	s.mu.Unlock()

	mode := "advancing"
	if freeze {
		mode = "frozen"
	}
	s.log.Info("inject",
		"container", shortID(req.ContainerId),
		"pids", pidList(entry.procs),
		"target", target.UTC().Format(time.RFC3339),
		"mode", mode,
		"handle", id[:8])

	return &agentpb.InjectResponse{HandleId: id}, nil
}

// takeBack undoes an Inject that no handle was given out for. The processes go back to
// the clock of the container's current handle if it has one, and otherwise lose their
// hooks.
func (s *server) takeBack(ctx context.Context, entry *handleEntry) {
	undo := func(h hook) {
		// The real time first, which cannot get stuck as stopping a process can.
		err := h.SetTime(time.Now())
		if err == nil {
			err = h.Uninstall()
		}
		if classify(err) == failed {
			s.log.Warn("could not take an inject back", "pid", h.Pid(), "err", err)
		}
	}
	for _, old := range s.snapshot() {
		old.mu.Lock()
		if old.containerID != entry.containerID || old.stopped {
			old.mu.Unlock()
			continue
		}
		defer old.mu.Unlock()
		target := old.clock()
		undo = func(h hook) {
			if err := set(h, target, old.frozen); classify(err) == failed {
				s.log.Warn("could not take an inject back", "pid", h.Pid(), "err", err)
			}
		}
		break
	}
	for _, h := range entry.procs {
		undo(h)
	}
	s.undoStrays(ctx, entry.containerID, entry.procs, undo)
}

// SetTime updates the fake time on every process behind the handle. Each is a
// single process_vm_writev; the targets are never stopped. Processes the
// container started since the last call are hooked first, so a worker forked
// after Inject does not keep a stale private copy of the clock.
func (s *server) SetTime(ctx context.Context, req *agentpb.SetTimeRequest) (*agentpb.SetTimeResponse, error) {
	if req.HandleId == "" {
		return nil, status.Error(codes.InvalidArgument, "handle_id is required")
	}
	if req.TargetTime == nil {
		return nil, status.Error(codes.InvalidArgument, "target_time is required")
	}

	entry, err := s.lookupHandle(req.HandleId)
	if err != nil {
		return nil, err
	}

	target := req.TargetTime.AsTime()
	freeze := req.Freeze

	entry.mu.Lock()
	defer entry.mu.Unlock()
	s.adoptNewProcesses(entry, target, freeze)
	if err := entry.apply(target, freeze, s.reinjector(entry.containerID, target, freeze), s.log); err != nil {
		return nil, s.applyError(req.HandleId, "SetTime", err)
	}
	entry.lastTarget, entry.appliedAt, entry.frozen, entry.onReal = target, time.Now(), freeze, false
	entry.failures = nil
	return &agentpb.SetTimeResponse{}, nil
}

// Reset snaps the target processes back to the real clock. It fails if any of them
// stays on the fake one, so that the caller tries again.
func (s *server) Reset(ctx context.Context, req *agentpb.ResetRequest) (*agentpb.ResetResponse, error) {
	if req.HandleId == "" {
		return nil, status.Error(codes.InvalidArgument, "handle_id is required")
	}

	entry, err := s.lookupHandle(req.HandleId)
	if err != nil {
		return nil, err
	}

	now := time.Now()
	entry.mu.Lock()
	defer entry.mu.Unlock()
	// Also if this fails part of the way: until it is tried again, sync must not put
	// anything on the fake clock.
	entry.lastTarget, entry.appliedAt, entry.frozen, entry.onReal = now, now, false, true
	// A process that exec'd reads the real clock already. Hooking it again would gain
	// nothing, and would fail the reset if it cannot be hooked.
	if _, err := entry.applyAll(now, false, nil, s.log); err != nil {
		return nil, s.applyError(req.HandleId, "Reset", err)
	}

	s.log.Info("reset", "handle", req.HandleId[:8], "pids", pidList(entry.procs))
	return &agentpb.ResetResponse{}, nil
}

// Release takes the hooks out of every process behind the handle and forgets
// the handle. Unlike Reset, which leaves the hook installed (so each clock read
// stays a real syscall), this gives the processes the kernel's own vDSO fast
// path back. If some process cannot be uninstalled the handle is kept, holding
// just those, so the call can be retried.
func (s *server) Release(ctx context.Context, req *agentpb.ReleaseRequest) (*agentpb.ReleaseResponse, error) {
	if req.HandleId == "" {
		return nil, status.Error(codes.InvalidArgument, "handle_id is required")
	}
	entry, err := s.lookupHandle(req.HandleId)
	if err != nil {
		return nil, err
	}

	entry.mu.Lock()
	defer entry.mu.Unlock()
	// From here on sync must not hook anything again, even if this call fails
	// part of the way and is retried.
	entry.stopped = true

	// A process that forked from a hooked one carries its own copy of the hook
	// and was never tracked. Find those too, or they would keep it.
	entry.procs = append(entry.procs, s.strays(entry.containerID, pidSet(entry.procs))...)

	var remaining []hook
	var firstErr error
	for _, h := range entry.procs {
		// Uninstall stops the process, so look first: a process that exited or exec'd
		// has no hooks to take out, and its pid may be someone else's by now.
		err := h.Verify()
		if err == nil {
			err = h.Uninstall()
		}
		if classify(err) == failed {
			s.log.Warn("uninstall failed", "pid", h.Pid(), "err", err)
			remaining = append(remaining, h)
			if firstErr == nil {
				firstErr = fmt.Errorf("pid %d: %w", h.Pid(), err)
			}
		}
	}
	entry.procs = remaining
	if firstErr != nil {
		return nil, status.Errorf(codes.Internal, "Release: %v", firstErr)
	}

	s.mu.Lock()
	delete(s.handles, req.HandleId)
	s.mu.Unlock()
	s.log.Info("release", "handle", req.HandleId[:8])
	return &agentpb.ReleaseResponse{}, nil
}

// Status returns the current injection state for a handle.
func (s *server) Status(ctx context.Context, req *agentpb.StatusRequest) (*agentpb.StatusResponse, error) {
	if req.HandleId == "" {
		return nil, status.Error(codes.InvalidArgument, "handle_id is required")
	}

	entry, err := s.lookupHandle(req.HandleId)
	if err != nil {
		return nil, err
	}

	entry.mu.Lock()
	defer entry.mu.Unlock()
	if len(entry.procs) == 0 {
		return nil, status.Error(codes.NotFound, "no process is left behind this handle")
	}
	first := entry.procs[0]
	resp := &agentpb.StatusResponse{
		HandleId:       req.HandleId,
		LastTargetTime: timestamppb.New(entry.lastTarget),
		StateAddr:      fmt.Sprintf("0x%x", first.StateAddr()),
		Generation:     first.Generation(),
		Pid:            int32(first.Pid()),
	}
	for _, h := range entry.procs {
		resp.Pids = append(resp.Pids, int32(h.Pid()))
	}
	return resp, nil
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// syncLoop runs syncAll every interval until ctx is done.
func (s *server) syncLoop(ctx context.Context, interval time.Duration) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			s.syncAll(ctx)
		}
	}
}

// syncAll brings every handle's container up to date: processes forked or
// exec'd since the last pass, or that did not take the last change of the clock, are
// put on the handle's clock. A process that
// starts and finishes between two passes is missed.
func (s *server) syncAll(ctx context.Context) {
	entries := s.snapshot()
	if len(entries) == 0 {
		return
	}
	// The node's processes are listed once, not once for each handle.
	pids, err := s.inj.scan()
	if err != nil {
		s.log.Warn("listing the node's processes failed", "err", err)
		return
	}
	for _, e := range entries {
		if ctx.Err() != nil {
			return
		}
		e.mu.Lock()
		s.sync(e, pids)
		e.mu.Unlock()
	}
}

// maxHookAttempts bounds how often sync pauses a process it cannot hook.
const maxHookAttempts = 3

// sync is one pass over one handle, with lookup to list the container's processes. The
// caller holds e.mu.
func (s *server) sync(e *handleEntry, lookup func(containerID string) ([]int, error)) {
	if e.stopped {
		return
	}

	// Drop processes that exited or exec'd. The latter are picked up again below. The
	// former must go even when the whole container has: their pids will be reused.
	known := make(map[int]bool, len(e.procs))
	kept := e.procs[:0:0]
	for _, h := range e.procs {
		err := h.Verify()
		if e.behind[h.Pid()] && classify(err) != gone {
			if err = set(h, e.clock(), e.frozen); err == nil {
				s.log.Info("a process took the clock at a later attempt", "container", shortID(e.containerID), "pid", h.Pid())
			}
		}
		if classify(err) != failed {
			delete(e.behind, h.Pid())
		}
		if classify(err) == gone {
			continue
		}
		kept = append(kept, h)
		known[h.Pid()] = true
	}
	e.procs = kept

	pids, err := lookup(e.containerID)
	if err != nil {
		return // the container is gone; the next SetTime reports it
	}
	target := e.clock()
	failures := make(map[int]int)
	for _, pid := range pids {
		if known[pid] {
			continue
		}
		if n := e.failures[pid]; n >= maxHookAttempts {
			failures[pid] = n
			continue
		}
		h, err := s.hookNew(e, pid, target)
		if err != nil {
			// Nothing to do for a process without hooks once the clock is real.
			// One that has gone since the list was made is no failure either.
			if errors.Is(err, inject.ErrNotInjected) || errors.Is(err, errNotInContainer) {
				continue
			}
			failures[pid] = e.failures[pid] + 1
			if failures[pid] == maxHookAttempts {
				s.log.Warn("giving up on a process the container started", "container", shortID(e.containerID), "pid", pid, "err", err)
			}
			continue
		}
		e.procs = append(e.procs, h)
		s.log.Info("hooked a process the container started", "container", shortID(e.containerID), "pid", pid)
	}
	e.failures = failures
}

// hookNew puts a process the handle does not know about on its clock. After a
// Reset only a process that carries a copy of the hooks, and so may still hold
// a fake time, is touched.
func (s *server) hookNew(e *handleEntry, pid int, target time.Time) (hook, error) {
	if !e.onReal {
		return s.inject(e.containerID, pid, target, e.frozen)
	}
	h, err := s.adopt(e.containerID, pid)
	if err != nil {
		return nil, err
	}
	return h, h.SetTime(target)
}

func (s *server) snapshot() []*handleEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*handleEntry, 0, len(s.handles))
	for _, e := range s.handles {
		out = append(out, e)
	}
	return out
}

// adoptNewProcesses hooks processes the container has started since the handle
// was last touched. Anything that fails is skipped: it may have exited already,
// and the next call tries again. The caller holds entry.mu.
func (s *server) adoptNewProcesses(entry *handleEntry, target time.Time, freeze bool) {
	pids, err := s.inj.pids(entry.containerID)
	if err != nil {
		return // the container is gone; apply will report it
	}
	known := pidSet(entry.procs)
	for _, pid := range pids {
		if known[pid] {
			continue
		}
		if h, err := s.inject(entry.containerID, pid, target, freeze); err == nil {
			entry.procs = append(entry.procs, h)
			s.log.Info("hooked a process the container started", "container", shortID(entry.containerID), "pid", pid)
		}
	}
}

// reinjector hooks a process of the container that exec'd.
func (s *server) reinjector(containerID string, target time.Time, freeze bool) func(pid int) (hook, error) {
	return func(pid int) (hook, error) { return s.inject(containerID, pid, target, freeze) }
}

// applyError turns a failure of entry.apply into the gRPC status the controller
// understands. When every process has exited the handle is useless, so it is
// dropped and NOT_FOUND returned: the controller reads that as "inject this
// container again", which is the right response to a restarted container.
func (s *server) applyError(handleID, op string, err error) error {
	if errors.Is(err, errGone) {
		s.mu.Lock()
		if e := s.handles[handleID]; e != nil {
			e.stopped = true // the caller holds e.mu
		}
		delete(s.handles, handleID)
		s.mu.Unlock()
		return status.Errorf(codes.NotFound, "%s: handle %q: %v", op, handleID, err)
	}
	return status.Errorf(codes.Internal, "%s: %v", op, err)
}

func (s *server) lookupHandle(id string) (*handleEntry, error) {
	s.mu.RLock()
	entry := s.handles[id]
	s.mu.RUnlock()
	if entry == nil {
		return nil, status.Errorf(codes.NotFound, "handle %q not found", id)
	}
	return entry, nil
}

func pidList(procs []hook) []int {
	out := make([]int, len(procs))
	for i, h := range procs {
		out[i] = h.Pid()
	}
	return out
}

func pidSet(procs []hook) map[int]bool {
	out := make(map[int]bool, len(procs))
	for _, h := range procs {
		out[h.Pid()] = true
	}
	return out
}

// keyedLock is a mutex for each key. The zero value is ready to use.
type keyedLock struct {
	mu   sync.Mutex
	held map[string]chan struct{} // closed when the key is unlocked
}

// lock waits until nobody holds key, or ctx is done.
func (l *keyedLock) lock(ctx context.Context, key string) (unlock func(), err error) {
	for {
		l.mu.Lock()
		busy, ok := l.held[key]
		if !ok {
			free := make(chan struct{})
			if l.held == nil {
				l.held = make(map[string]chan struct{})
			}
			l.held[key] = free
			l.mu.Unlock()
			return func() {
				l.mu.Lock()
				delete(l.held, key)
				l.mu.Unlock()
				close(free)
			}, nil
		}
		l.mu.Unlock()
		select {
		case <-busy:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func newHandleID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("agent: rand.Read: %v", err))
	}
	return hex.EncodeToString(b[:])
}

func shortID(containerID string) string {
	// strip runtime:// prefix for logging
	for i, c := range containerID {
		if c == '/' && i > 0 && containerID[i-1] == '/' {
			containerID = containerID[i+1:]
			break
		}
	}
	if len(containerID) > 12 {
		return containerID[:12]
	}
	return containerID
}
