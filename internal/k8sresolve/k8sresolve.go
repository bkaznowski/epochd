//go:build linux

// Package k8sresolve maps a Kubernetes container ID to the host PID of the
// container's init process by scanning /proc/*/cgroup.
//
// This approach requires no dependency on the container runtime (containerd,
// Docker, CRI-O) and works as long as the caller has hostPID access to see all
// processes on the node (which the agent DaemonSet provides via hostPID: true).
//
// Future: swap LookupPID for a CRI-socket implementation (k8s.io/cri-api) if
// /proc scanning proves unreliable in a particular runtime configuration.
package k8sresolve

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// procRoot is where process information is read from. It is a variable so
// tests can point it at a fake tree.
var procRoot = "/proc"

// LookupPID returns the init PID of the container identified by containerID:
// the first process in LookupPIDs' order.
func LookupPID(containerID string) (int, error) {
	pids, err := LookupPIDs(containerID)
	if err != nil {
		return 0, err
	}
	return pids[0], nil
}

// LookupPIDs returns every process in the container identified by containerID,
// the container's init process first.
//
// containerID may include a runtime prefix ("containerd://abc123...",
// "docker://abc123...") or be a bare hex container ID. The lookup matches the
// first 20 characters of the ID against each process's /proc/<pid>/cgroup
// content. A container is usually more than its init process (preforked
// workers, helpers started by an entrypoint script), and faking only the first
// would leave the rest on real time.
//
// Processes are ordered by when they started, not by pid number: pids wrap, so
// a process started later can carry a lower number than the init that spawned
// it. Processes whose start time cannot be read sort last, by pid.
//
// A process that has exited but has not been waited for (a zombie) is left out: it
// has no memory left, so there is no clock to change. A container with nothing else
// counts as gone.
//
// The agent must run with hostPID: true so that /proc exposes all node
// processes, not just those in its own PID namespace.
func LookupPIDs(containerID string) ([]int, error) {
	if _, err := idPrefix(containerID); err != nil {
		return nil, err
	}
	procs, err := Scan()
	if err != nil {
		return nil, err
	}
	return procs.PIDs(containerID)
}

// Processes is what one pass over /proc found: every process on the node, with its
// cgroup. Looking up several containers in it costs one pass and not one for each.
type Processes struct {
	cgroups map[int]string
}

// Scan reads which cgroup every process on the node is in.
func Scan() (*Processes, error) {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, fmt.Errorf("k8sresolve: ReadDir %s: %w", procRoot, err)
	}
	p := &Processes{cgroups: make(map[int]string, len(entries))}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 1 {
			continue // skip non-PID entries and PID 1 (the node's init)
		}
		cgroup, err := readCgroup(pid)
		if err != nil {
			continue // process may have exited between ReadDir and ReadFile
		}
		p.cgroups[pid] = cgroup
	}
	return p, nil
}

// PIDs is LookupPIDs, but looks in what the scan found. A process listed can have
// exited since, and its pid can have been reused: see Contains.
func (p *Processes) PIDs(containerID string) ([]int, error) {
	prefix, err := idPrefix(containerID)
	if err != nil {
		return nil, err
	}
	type proc struct {
		pid   int
		start uint64
	}
	var procs []proc
	for pid, cgroup := range p.cgroups {
		if !strings.Contains(cgroup, prefix) {
			continue
		}
		st := readStat(pid)
		if st.exited() {
			continue
		}
		procs = append(procs, proc{pid, st.start})
	}

	if len(procs) == 0 {
		return nil, fmt.Errorf("k8sresolve: no process found for container %s", displayID(stripRuntimePrefix(containerID)))
	}

	sort.Slice(procs, func(i, j int) bool {
		if procs[i].start != procs[j].start {
			return procs[i].start < procs[j].start
		}
		return procs[i].pid < procs[j].pid
	})
	pids := make([]int, len(procs))
	for i, p := range procs {
		pids[i] = p.pid
	}
	return pids, nil
}

// Contains reports whether pid is, at this moment, a running process of the container.
// It reads that one process only, so it is the cheap way to check, just before acting on
// a pid found earlier, that it has not been reused by a process of someone else.
func Contains(containerID string, pid int) bool {
	prefix, err := idPrefix(containerID)
	if err != nil {
		return false
	}
	cgroup, err := readCgroup(pid)
	return err == nil && strings.Contains(cgroup, prefix) && !readStat(pid).exited()
}

// idPrefix returns the part of a container ID that is looked for in the cgroups: 20
// characters, long enough to be unique, short enough that truncated IDs from older k8s
// versions still match.
func idPrefix(containerID string) (string, error) {
	id := stripRuntimePrefix(containerID)
	if len(id) < 8 {
		return "", fmt.Errorf("k8sresolve: container ID too short: %q", containerID)
	}
	if len(id) > 20 {
		id = id[:20]
	}
	return id, nil
}

func readCgroup(pid int) (string, error) {
	b, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "cgroup"))
	return string(b), err
}

// procStat is what is used of /proc/<pid>/stat.
type procStat struct {
	state string // field 3, a letter; empty if it cannot be read
	start uint64 // field 22, in clock ticks since boot; MaxUint64 if it cannot be read
}

// exited reports whether the process is a zombie or dead.
func (s procStat) exited() bool {
	return s.state == "Z" || s.state == "X" || s.state == "x"
}

func readStat(pid int) procStat {
	st := procStat{start: math.MaxUint64}
	b, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "stat"))
	if err != nil {
		return st
	}
	// The command name is parenthesised and may itself contain spaces and
	// parentheses, so count fields from after the last ')'. What follows starts
	// at field 3 (state); starttime is field 22.
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return st
	}
	fields := strings.Fields(s[i+1:])
	if len(fields) > 0 {
		st.state = fields[0]
	}
	const startIdx = 22 - 3
	if len(fields) <= startIdx {
		return st
	}
	if v, err := strconv.ParseUint(fields[startIdx], 10, 64); err == nil {
		st.start = v
	}
	return st
}

// stripRuntimePrefix removes a "<runtime>://" prefix if present.
func stripRuntimePrefix(id string) string {
	if i := strings.Index(id, "://"); i >= 0 {
		return id[i+3:]
	}
	return id
}

// displayID returns a short printable version of a container ID for error messages.
func displayID(id string) string {
	if len(id) > 12 {
		return id[:12] + "..."
	}
	return id
}
