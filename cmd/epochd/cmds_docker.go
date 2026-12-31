//go:build linux

package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bkaznowski/epochd/internal/inject"
	"github.com/bkaznowski/epochd/internal/k8sresolve"
)

const (
	dockerUsage = "usage: epochd docker set CONTAINER --time=RFC3339 [--freeze] [--watch]\n" +
		"       epochd docker reset CONTAINER"
	// watchInterval is how often --watch looks for new processes.
	watchInterval = 500 * time.Millisecond
	// maxWatchAttempts is how often --watch tries a process it cannot fake.
	maxWatchAttempts = 3
)

// lookupPIDs lists the processes of a container; tests replace it.
var lookupPIDs = k8sresolve.LookupPIDs

func cmdDocker(args []string) error {
	if len(args) == 0 {
		return errors.New("docker: set or reset is required\n" + dockerUsage)
	}
	switch args[0] {
	case "set":
		return cmdDockerSet(args[1:])
	case "reset":
		return cmdDockerReset(args[1:])
	}
	return fmt.Errorf("docker: unknown command %q\n%s", args[0], dockerUsage)
}

// parseContainer parses args for a command that takes one container, before, between or
// after the flags.
func parseContainer(fs *flag.FlagSet, args []string) (string, error) {
	fs.SetOutput(stderr)
	names, err := parseMixed(fs, args)
	if err != nil {
		return "", err
	}
	if len(names) != 1 {
		return "", errors.New("one container is required\n" + dockerUsage)
	}
	return names[0], nil
}

func cmdDockerSet(args []string) error {
	fs := flag.NewFlagSet("docker set", flag.ContinueOnError)
	timeStr := fs.String("time", "", "fake time in RFC3339, e.g. 2030-01-01T00:00:00Z (required)")
	freeze := fs.Bool("freeze", false, "freeze clock at --time (clock does not advance)")
	watch := fs.Bool("watch", false, "keep running and fake processes the container starts later; Ctrl-C puts the clock back")
	debug := fs.Bool("debug", false, debugUsage)
	name, err := parseContainer(fs, args)
	if err != nil {
		return fmt.Errorf("docker set: %w", err)
	}
	if *timeStr == "" {
		return errors.New("docker set: --time is required")
	}
	target, err := time.Parse(time.RFC3339, *timeStr)
	if err != nil {
		return fmt.Errorf("docker set: --time: %w", err)
	}
	if *debug {
		enableTrace()
	}

	if *watch {
		outliveReader()
	}
	ends := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) { // as it is under nohup, to outlive the terminal
		ends = append(ends, syscall.SIGHUP)
	}
	ctx, stop := signal.NotifyContext(context.Background(), ends...)
	defer stop()
	api, found, err := findContainers(ctx, name)
	if err != nil {
		return fmt.Errorf("docker set: %w", err)
	}

	clock := clockFrom(target, *freeze)
	mode := "advancing"
	if *freeze {
		mode = "frozen"
	}
	fakes := make([]*containerFake, 0, len(found))
	for _, c := range found {
		f := newContainerFake(c, clock, *freeze)
		n, err := f.sync()
		fakes = append(fakes, f)
		if err != nil {
			if *watch {
				resetAll(fakes) //nolint:errcheck // the first error is the one to report
			}
			return fmt.Errorf("docker set: %s: %w", c.Name, withDoctorHint(err))
		}
		fmt.Fprintf(stdout, "%s: clock set to %s (%s, %s)\n", c.Name, target.Format(time.RFC3339), mode, processes(n))
	}
	if !*watch {
		return nil
	}

	fmt.Fprintln(stdout, "watching for new processes; press Ctrl-C to put the clock back")
	if err := watchContainers(ctx, api, fakes); err != nil {
		return fmt.Errorf("docker set: %w", err)
	}
	return resetAll(fakes)
}

func cmdDockerReset(args []string) error {
	fs := flag.NewFlagSet("docker reset", flag.ContinueOnError)
	debug := fs.Bool("debug", false, debugUsage)
	name, err := parseContainer(fs, args)
	if err != nil {
		return fmt.Errorf("docker reset: %w", err)
	}
	if *debug {
		enableTrace()
	}
	_, found, err := findContainers(context.Background(), name)
	if err != nil {
		return fmt.Errorf("docker reset: %w", err)
	}
	fakes := make([]*containerFake, len(found))
	for i, c := range found {
		fakes[i] = newContainerFake(c, nil, false)
	}
	return resetAll(fakes)
}

func resetAll(fakes []*containerFake) error {
	var errs []error
	for _, f := range fakes {
		n, err := f.reset()
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("docker reset: %s: %w", f.c.Name, withDoctorHint(err)))
		case n == 0:
			fmt.Fprintf(stdout, "%s: already on real time\n", f.c.Name)
		default:
			fmt.Fprintf(stdout, "%s: clock reset to real time (%s)\n", f.c.Name, processes(n))
		}
	}
	return errors.Join(errs...)
}

func processes(n int) string {
	if n == 1 {
		return "1 process"
	}
	return fmt.Sprintf("%d processes", n)
}

// findContainers looks name up and checks that its processes can be reached.
func findContainers(ctx context.Context, name string) (*dockerAPI, []container, error) {
	api, err := newDockerAPI()
	if err != nil {
		return nil, nil, err
	}
	found, err := api.find(ctx, name)
	if err != nil {
		return nil, nil, err
	}
	for _, c := range found {
		if _, err := lookupPIDs(c.ID); err != nil {
			return nil, nil, fmt.Errorf("%s is running, but its processes cannot be seen from here. "+
				"Docker may be running in a virtual machine, as Docker Desktop does, or epochd in a container without --pid=host", c.Name)
		}
	}
	return api, found, nil
}

// clockFrom returns a function giving the fake time now. Every process is given the
// time from the same clock, so that those faked later agree with the first.
func clockFrom(target time.Time, freeze bool) func() time.Time {
	began := time.Now()
	return func() time.Time {
		if freeze {
			return target
		}
		return target.Add(time.Since(began))
	}
}

// containerFake is the fake clock of one container.
type containerFake struct {
	c        container
	clock    func() time.Time
	freeze   bool
	procs    map[int]*inject.Handle
	failures map[int]int
}

func newContainerFake(c container, clock func() time.Time, freeze bool) *containerFake {
	return &containerFake{c: c, clock: clock, freeze: freeze, procs: map[int]*inject.Handle{}, failures: map[int]int{}}
}

// exited reports whether err only says that a process went away. One that has exited is
// still listed until its parent asks for its status, which in a container may be never,
// and has no memory left to change.
func exited(pid int, err error) bool {
	if errors.Is(err, syscall.ESRCH) {
		return true
	}
	// The first thread can exit before the others, so it alone does not tell.
	threads, _ := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/stat", pid)) // the pattern is valid
	for _, stat := range threads {
		if b, err := os.ReadFile(stat); err == nil && !exiting(b) {
			return false
		}
	}
	return true
}

// exiting reports whether a thread is exiting or has exited, from its /proc stat file.
func exiting(stat []byte) bool {
	// "tid (name) state ppid pgrp session tty tpgid flags ...": the name may hold spaces
	// and parentheses.
	fields := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:]))
	if len(fields) < 7 {
		return false
	}
	flags, err := strconv.ParseUint(fields[6], 10, 64)
	const pfExiting = 0x4 // PF_EXITING in the kernel's sched.h; set before the memory goes
	return err == nil && flags&pfExiting != 0
}

// sync fakes the clock of every process of the container that is not faked yet,
// including one that has replaced its program with exec. It returns how many it faked.
func (f *containerFake) sync() (faked int, err error) {
	pids, err := lookupPIDs(f.c.ID)
	if err != nil {
		return 0, err
	}
	live := make(map[int]bool, len(pids))
	var errs []error
	for _, pid := range pids {
		live[pid] = true
		if h := f.procs[pid]; h != nil && h.Verify() == nil {
			continue
		}
		if f.failures[pid] >= maxWatchAttempts {
			continue
		}
		var h *inject.Handle
		if err = checkNotPreloaded(pid); err == nil {
			if f.freeze {
				h, err = inject.InjectFrozen(pid, f.clock())
			} else {
				h, err = inject.InjectAtTime(pid, f.clock())
			}
		}
		if err != nil {
			delete(f.procs, pid)
			if !exited(pid, err) {
				f.failures[pid]++
				errs = append(errs, fmt.Errorf("pid %d: %w", pid, explainTraced(pid, err)))
			}
			continue
		}
		f.procs[pid] = h
		faked++
	}
	for pid := range f.procs {
		if !live[pid] {
			delete(f.procs, pid)
		}
	}
	for pid := range f.failures {
		if !live[pid] {
			delete(f.failures, pid)
		}
	}
	return faked, errors.Join(errs...)
}

// reset takes the fake clock out of every process of the container, whoever put it
// there, and returns how many had one.
func (f *containerFake) reset() (n int, err error) {
	var preloaded []error
	// Twice, for a process forked from a faked one during the first pass.
	for range 2 {
		pids, err := lookupPIDs(f.c.ID)
		if err != nil {
			return n, nil // the container has stopped
		}
		var errs []error
		preloaded = nil
		for _, pid := range pids {
			h, err := inject.Adopt(pid)
			if err == nil {
				err = h.Uninstall()
			}
			switch {
			case err == nil:
				n++
			case errors.Is(err, inject.ErrNotInjected):
				if err := checkNotPreloaded(pid); err != nil {
					preloaded = append(preloaded, fmt.Errorf("pid %d: %w", pid, err))
				}
			case exited(pid, err):
			default:
				errs = append(errs, fmt.Errorf("pid %d: %w", pid, explainTraced(pid, err)))
			}
		}
		if len(errs) > 0 {
			return n, errors.Join(append(errs, preloaded...)...)
		}
	}
	return n, errors.Join(preloaded...)
}

// watchContainers keeps new processes on the fake clock until ctx is done, or every
// container has been removed. A container that is restarted is faked again.
func watchContainers(ctx context.Context, api *dockerAPI, fakes []*containerFake) error {
	removed := map[string]bool{}
	tick := time.NewTicker(watchInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
		for _, f := range fakes {
			if removed[f.c.ID] {
				continue
			}
			n, err := f.sync()
			if n > 0 {
				fmt.Fprintf(stdout, "%s: %s joined\n", f.c.Name, processes(n))
			}
			if err == nil {
				continue
			}
			if _, lookup := lookupPIDs(f.c.ID); lookup == nil {
				fmt.Fprintf(stderr, "epochd: %s: %v\n", f.c.Name, err)
				continue
			}
			// It has no processes: stopped, which may be a restart, or removed.
			if _, err := api.inspect(ctx, f.c.ID); errors.Is(err, errNoContainer) {
				fmt.Fprintf(stdout, "%s: removed\n", f.c.Name)
				removed[f.c.ID] = true
			}
		}
		if len(removed) == len(fakes) {
			return errors.New("every container has been removed")
		}
	}
}
