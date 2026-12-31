# Debugging epochd

When a process does not see the fake time, or a process misbehaves after epochd
touched it, work through this page from the top. Most problems are one of five
things: the wrong mode for the program, ptrace being refused, the program not reading
the clock the way the mode assumes, a clock the program reads that epochd leaves alone
by design, or a process left stopped by an earlier failure.

**Start with `epochd doctor`** (section 3), run in the environment that has the problem. It
checks ptrace permission, capabilities, seccomp, security modules and the preload directory,
starts a short probe under each mode, and says what to change. When you report a bug, its
output is the most useful thing to include.

- [1. Which mode is this process in?](#1-which-mode-is-this-process-in)
- [2. Is the process actually faked?](#2-is-the-process-actually-faked)
- [3. Debug switches and logs](#3-debug-switches-and-logs)
- [4. Common problems](#4-common-problems)
- [5. Isolating a problem](#5-isolating-a-problem)
- [6. Kubernetes (controller and agent)](#6-kubernetes-controller-and-agent)
- [7. Reporting a bug](#7-reporting-a-bug)

## 1. Which mode is this process in?

epochd has three ways to fake the clock. Which one a process uses decides almost
everything below.

| Mode | How | Needs | Does not work for |
|---|---|---|---|
| `ModeVDSO` (default) | ptrace patches the process's vDSO `clock_gettime`, `gettimeofday` and `time` to jump to a trampoline that adds an offset | ptrace permission (see 4.1) | absolute `CLOCK_REALTIME` deadlines passed to the kernel (4.6), the extra rights of setuid programs (4.13) |
| `ModePreload` | `LD_PRELOAD` of `libepochd_preload.so`; the clock is shared memory, so one `SetTime` reaches every process on it | a dynamically linked, non-setuid, non-Go binary | Go binaries, static binaries, setuid/setgid or file-capability binaries, scripts that exec those |
| `ModePreloadEnv` | `ModePreload` without the check of the launched binary: it only puts the library in the command's environment. For a launcher that cannot load it but execs a dynamic program, such as a static Python `.pex` | the program that is eventually exec'd must be dynamic | a launcher that never execs stays on real time; `Session.PreloadAttached` counts the processes that loaded the library |

`WithAutoMode` picks per program: preload where `LD_PRELOAD` can work, otherwise vDSO.
If you are not sure what a session did, look at the process (next section), not at the
configuration.

## 2. Is the process actually faked?

Replace `PID` with the process id. Everything here is read-only.

**State and tracer** — is it stopped, and is something still ptracing it?

```bash
grep -E '^(State|TracerPid|Threads|SigPnd|ShdPnd):' /proc/PID/status
```

- `State: S`/`R` and `TracerPid: 0` is a normal, running, untraced process. A process
  epochd has finished with looks like this, and so does a process that was never touched.
- `TracerPid: N` with `State: t (tracing stop)` means a tracer holds the process stopped.
  If the tracer is gone or finished, this is a leaked stop; see 4.8.
- `State: T (stopped)` is a job-control stop (SIGSTOP / SIGTSTP), not ptrace. `kill -CONT PID`
  releases it.

**Memory map** — what did epochd leave in it?

```bash
grep -E 'vdso|rwxp|epochd' /proc/PID/maps
```

- vDSO mode: an anonymous `rwxp` page one page long, within ±2 GiB of `[vdso]` (the
  trampoline), plus `[vdso]` itself, whose first bytes are patched.
- Preload mode: a `libepochd_preload.so` mapping and a shared mapping of the state file.
  If it is missing, the library was never loaded: the binary is static, setuid, or a Go
  program; or the process was started without the environment (check `environ`).

**Environment** (preload):

```bash
tr '\0' '\n' < /proc/PID/environ | grep -E '^(LD_PRELOAD|EPOCHD_STATE_FILE)='
```

**Does it read the faked clock at all?** Ask the process, not epochd. `epochd run`
prints the clock a command sees; for a running process, `epochd inject --pid PID
--time ...` prints the state address, and a program that prints `date` in a loop shows
the effect directly. A program that reads time through `CLOCK_MONOTONIC`, or through a
system call it makes itself (`syscall(SYS_clock_gettime, ...)`), is unaffected by design
(4.5).

## 3. Debug switches and logs

### `epochd doctor`: check this machine first

```bash
epochd doctor            # reads the system and runs a short probe of each mode
epochd doctor --no-probe # only reads; starts nothing
epochd doctor --json     # the same report, for a script or an issue
```

It answers the question behind most reports, "can this machine, as this user, in this
container, fake a clock at all?", and says what to change when it cannot:

```
[OK  ] platform             linux/amd64, go1.27.5
[INFO] kernel               6.8.0-45-generic (Ubuntu 24.04.1 LTS)
[INFO] environment          Docker
[WARN] privileges           uid 0, but CAP_SYS_PTRACE is dropped
                            -> a container usually drops it: add CAP_SYS_PTRACE (docker run --cap-add SYS_PTRACE; ...)
[OK  ] ptrace_scope         1 (a process may trace its own descendants; attaching to any other needs CAP_SYS_PTRACE)
[INFO] seccomp              a filter is active (it must allow ptrace for vdso mode, and process_vm_readv and process_vm_writev unless it answers those with ENOSYS; the probe shows whether it does)
[OK  ] preload directory    /tmp is writable and allows executables
[FAIL] probe: vdso mode     could not trace and patch /usr/bin/date: inject: StartAndFollowChild: fork/exec /usr/bin/date: operation not permitted
                            -> see DEBUGGING.md, "ptrace: operation not permitted"; the kernel log may show a denial
[OK  ] probe: preload mode  a program started 48h0m0s ahead printed 2026-12-19T13:06:28Z

1 check(s) failed, 1 warning(s).
```

The two **probes** are the checks that cannot be wrong: each starts `date` with its clock
faked two days ahead and compares what it prints with what was asked for. They catch what
reading the system cannot, such as a seccomp profile that blocks `ptrace` or an AppArmor or
SELinux policy that denies `process_vm_writev` or mapping the library from `/tmp`. A failed
probe plus a denial in the kernel log (`dmesg`, `journalctl -k`; look for `apparmor="DENIED"`
or `avc:  denied`) is a complete diagnosis. It exits with status 1 if a check failed, so a CI
job can gate on it. In Go, `faketime.Diagnose(diag.Options{})` returns the same report.

Run it **in the environment that has the problem**: the same container, with the same user
and security context as the process that fails, not on your laptop.

`epochd version` prints the build. The agent logs its own startup diagnostics (problems
at warn or error, the rest at debug) and its version when it starts.

### `--debug` and `WithLogger`: what epochd did

**From the CLI**, `epochd run`, `inject` and `reset` take `--debug`, which traces the
ptrace steps to standard error (the same as `EPOCHD_PTRACE_DEBUG=1`):

```
time=...Z level=DEBUG msg="started /usr/bin/sh on the tracer thread, waiting for its first stop" component=procmem pid=2999
time=...Z level=DEBUG msg="seized the thread group: 1 thread(s) stopped" component=procmem pid=2989
time=...Z level=DEBUG msg="detaching (PTRACE_DETACH)" component=procmem pid=2989
```

**From Go**, `faketime.WithLogger(*slog.Logger)` makes a `Session` say what it does, and
sends the ptrace trace to the same logger:

```go
l := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
s := faketime.NewSession(t, faketime.WithLogger(l), faketime.WithAutoMode())
```

```
level=DEBUG msg=starting      component=faketime path=/usr/bin/psql mode=preload why="auto: dynamically linked binary" frozen=false target=2030-01-01T00:00:00Z
level=DEBUG msg=started       component=faketime path=/usr/bin/psql pid=4121
level=DEBUG msg=SetTime       component=faketime target=2030-01-02T00:00:00Z processes=1
level=WARN  msg="attach failed" component=faketime pid=4130 err="faketime: Attach pid 4130: ... operation not permitted"
```

Routine events are at debug and failures at warn, so a production logger at info shows
only the failures. What each line tells you:

| Message | Meaning |
|---|---|
| `starting` / `attaching` | the session is about to fake a process. `mode` is the mode it got and `why` is the rule that chose it: `StartMode`, `WithModeFilter`, `session default`, or `auto: ...` with what the binary was classified as. This is the line that answers "why was it preload?". |
| `not faked: WithFakeTimeFilter excluded it` | your filter said no, so the process runs on the real clock. |
| `started` / `attached` | it worked, with the pid. |
| `start failed` / `attach failed` | at warn, with the error. |
| `SetTime` / `Freeze` | a clock change reached `processes` processes. At warn, `... did not reach every process` carries the per-process errors. |

**`WithChildWarnings`** adds one more check, for a session without tracking. When the clock
changes, it looks for child processes that do not follow the change:

```
level=WARN msg="child processes do not follow the session's clock; use WithTracking to include them" component=faketime path=/usr/lib/postgresql/16/bin/postgres pid=4121 children="[postgres (pid 4125) postgres (pid 4126)]"
```

It is off by default, warns once for each program, and does not turn tracking on. It works
without `WithLogger` too, and then writes to `slog.Default`.

The ptrace trace is a property of the whole program, not of one session: the last
`WithLogger` wins, and it applies to every session and to `inject` called directly.
Without a session, use `EPOCHD_PTRACE_DEBUG`, below.

### `EPOCHD_PTRACE_DEBUG` (any non-empty value)

The same ptrace trace as `--debug` and `WithLogger`, for a program you cannot change: it
goes to standard error, as `slog` text, at debug level. It is ignored when a logger was
installed. It traces starting a traced child, seizing a process, detaching, and the
code that stops tracees and lets go of them: `Tracer.DetachAll` and `InterruptDetach`,
which are what a tracking session's cleanup (`Session.Close`, `Prune` of a dead
process) and `epochd run --track` use when they end. It is the first
thing to turn on when a tracked process is left stopped or traced after `Close`, or when
`Close` takes about two seconds.

```
time=...Z level=DEBUG msg="asking it to stop (state: State: R (running), TracerPid: 4469)" component=procmem pid=5943
time=...Z level=DEBUG msg="stop: signal stopped (signal) event 0" component=procmem pid=5943
```

Read a line like this: *the pid*, then what the loop did.

| Message | Meaning |
|---|---|
| `asking it to stop (state: ...)` | the loop is about to ask the tracee to stop (`PTRACE_INTERRUPT`, or `SIGSTOP` for a tracee that was `PTRACE_ATTACH`ed). The `/proc` state is shown, with its tracer. |
| `stop: signal <S> event <N>` | a stop was collected. `signal stopped (signal)` is how Go prints `SIGSTOP`, the stop we asked for. `event 0` is a plain signal stop; a non-zero event is a ptrace event (fork, vfork, clone, exec, ...), which the loop resumes and, for a fork, adds the new child to the set to detach. |
| `TIMED OUT; state ...` | the tracee did not reach a stoppable state in two seconds. The loop cancels any stop of its own that is still pending, detaches anyway, and returns an error naming the pid. The `/proc` state printed with it says why (`D` is an uninterruptible sleep, most often a `vfork` parent waiting for its child). |
| `started ... waiting for its first stop`, `attached`, `seized the thread group`, `detaching` | the milestones of attaching and letting go. If a process is left traced, the last of these for its pid shows how far it got. |

Lines from different pids interleave; follow one pid. The variable is read each time, so
it can be set from a test (`t.Setenv`) as well as the shell. It adds no cost when unset.

### Daemons: `LOG_LEVEL`

The controller and the agent log JSON to standard error. `LOG_LEVEL=debug` (or `info`,
`warn`, `error`; default `info`) sets the level. Each line carries `"component":
"controller"` or `"agent"`.

### CLI

`epochd run --track` prints a line for each fork it follows and each exec it
re-injects:

```
epochd: pid 2953: clock set to 2031-01-01T00:00:00Z (advancing, tracking children)
epochd: fork: pid 2953 -> child 2954
epochd: exec: re-injected pid 2954
```

A child that forks but never shows an `exec: re-injected` line was a plain fork (it
inherits the parent's patch). An `exec re-inject pid N: ...` line is an error: that
program is running on real time.

### Metrics

The controller serves Prometheus metrics on `/metrics` (no authentication, like
`/healthz`): `epochd_timeshifts_active`, `epochd_inject_total`, `epochd_settime_total`,
`epochd_reset_total`, `epochd_sweep_expired_total` and `epochd_api_requests_total`. Rising
failure results on `epochd_inject_total` or `epochd_settime_total` mean the agents are
refusing or failing; then read the agent's log.

## 4. Common problems

### 4.1 `operation not permitted` from a start or attach

ptrace is being refused. The error already says so ("ptrace seems not to be permitted
here"). `epochd doctor` runs the checks below for you, and its vdso probe fails exactly
when this error would. By hand, check in this order:

1. **seccomp.** A restrictive profile can block `ptrace`, `process_vm_readv` and
   `process_vm_writev`, and all three must be allowed. `grep Seccomp /proc/self/status` says whether a filter is active
   (`2`), and the pod's or container's `securityContext` says which profile.
2. **Capabilities.** To touch a process that is not your own child you need
   `CAP_SYS_PTRACE` (`capsh --print`), unless it runs as your user and `ptrace_scope` is 0.
   The DaemonSet adds exactly that, with `hostPID`.
3. **Yama.** `cat /proc/sys/kernel/yama/ptrace_scope`: `0` and `1` work (`1` only for your
   own descendants), `2` needs `CAP_SYS_PTRACE`, `3` forbids it.
4. **Security modules.** AppArmor and SELinux can deny ptrace on top of all that. This has
   not been tested on those nodes (see the README, "Known limitations"). `dmesg` and the audit
   log show denials.
5. **Another tracer.** A process can have only one: `TracerPid` in `/proc/PID/status`
   is non-zero if a debugger, `strace` or an EDR agent already holds it. The same goes the
   other way: none of those can attach to a process that epochd is tracking.

**`opening mem: open /proc/PID/mem: permission denied`** means that the program runs as another
user than yours, and you do not have `CAP_SYS_PTRACE`. That is common in a container, where even
root lacks it: a test that is root starts PostgreSQL as `postgres`, or a script under `--track`
switches user. Add the capability (`docker run --cap-add SYS_PTRACE`), or run everything as that
other user.

`ModePreload` needs none of this; if you can use it, it is the way around a hostile
sandbox.

### 4.2 `preload: binary cannot be affected by LD_PRELOAD`

The wrapped error names the reason: a Go binary (its runtime reads the vDSO directly),
a statically linked one, or a binary for another architecture. Use `ModeVDSO` for it, or
`WithAutoMode`, which also uses ptrace for scripts and setuid programs. To see what
`WithAutoMode` took a program for, look at `why=` in the log of `WithLogger` (section 3).

### 4.3 Preload is silently not applied

`epochd run` warns when the command never loaded the library ("the preload library
was never loaded"). A program started *by* a preloaded one can lose the variable if it
clears its environment. Check section 2: `LD_PRELOAD` present in `/proc/PID/environ`, the
library in `/proc/PID/maps`. If the library is there but the time is wrong, the program is
reading it another way (4.5).

Security software that blocks `LD_PRELOAD` libraries loaded from `/tmp` (some EDR
products do) makes the library fail to load. Set `WithPreloadDir` to a directory the
policy allows, and the library and state file are put there.

### 4.4 A program started by the target reads real time

A forked child keeps the clock it was forked with, but a program started with `exec` gets a
fresh, unpatched vDSO. What follows it depends on how the target was faked:

- **Without tracking** (`WithTracking()`, or `--track`): nothing does. Turn tracking on.
- **With tracking**, every thread is followed and a new program is faked before its first
  instruction. If one still reads real time, look for an `exec re-inject` error (section 3).
- **With `WithMainThreadTracking()`**, a child started from another thread is only found by a
  `/proc` sweep, within about 100 ms. Use `WithTracking()` to close that gap.
- **On Kubernetes**, the agent looks for new processes every second (`--sync-interval`), and
  `epochd docker set --watch` does so twice a second. Without `--watch`, a container's
  later programs are not covered.

In preload mode, descendants inherit the clock through the environment.

### 4.5 A clock the program reads is not faked

By design only the wall clock is: `CLOCK_REALTIME` and `_COARSE`, `gettimeofday` and `time`.
`CLOCK_MONOTONIC` and friends pass through, so timeouts and latency measurements keep seeing
real elapsed time. A program that issues the system call itself (`syscall(SYS_clock_gettime,
...)`, some Go and static code in preload mode, `io_uring` timeouts) bypasses the vDSO.

### 4.6 Timeouts and sleeps are wrong in vDSO mode

A program that computes an *absolute* `CLOCK_REALTIME` deadline from the fake clock and
hands it to the kernel (`pthread_cond_timedwait`, `sem_timedwait`, `clock_nanosleep` with
`TIMER_ABSTIME`, `timerfd_settime`, `FUTEX_CLOCK_REALTIME`) waits against the real clock:
an hour ahead means an hour's wait, behind means no wait at all. Preload mode translates
these. Relative waits and monotonic waits are unaffected.

In both modes, a program that compares the wall clock with a deadline itself follows the fake
clock. PostgreSQL's timeouts work this way: a jump ahead can end a waiting query at once, and on
a frozen clock no timeout fires, so a deadlock or `pg_sleep` hangs.

### 4.7 Time far from now reads wrong, or the API rejects it

A shift is held as whole seconds and nanoseconds, so any `time.Time` works in the library.
The controller's API refuses an *advancing* timeshift more than about 280 years from now
(HTTP 400, "time is more than 280 years from now ... set freeze=true"); set `freeze` to pin
the clock at that instant instead.

### 4.8 A process is left in state `t` (or `T`) after `Close`

`State: t (tracing stop)` with a non-zero `TracerPid` means a tracee was stopped and never
resumed. Earlier versions could do this when `Close` detached while a fork, exec or signal
stop was still pending, or while a `vfork` parent waited for its child. If you see it on
a current version, set `EPOCHD_PTRACE_DEBUG=1`, reproduce, and read the lines for that pid
(section 3): a `TIMED OUT` line says what the process was doing. Release it by hand
with `kill -CONT PID`, or by killing the tracer if one is still alive.

### 4.9 `too many open files` after many tracked processes

Go holds a process descriptor (a pidfd) for every command it starts and releases it in
`cmd.Wait`. A tracked process is reaped by its tracker, so its descriptor stays until the
garbage collector finalises the `os.Process`. The session lets go of the command as soon as
the process has exited, but a program that starts thousands of tracked processes without
allocating much can still reach its limit. Call `cmd.Process.Release()` after `WaitPID`
returns (it sets `cmd.Process.Pid` to -1). `ls /proc/self/fd | wc -l` shows the count.

### 4.10 `ErrPreloadLoaded` on attach

The process already has the preload library, so its clock is already faked and a vDSO patch
would shift it a second time. Do not attach to it; change its clock through the `Session` that
started it.

### 4.11 A child with `Pdeathsig` dies at the wrong time

The kernel sends the death signal when the *thread* that created the child exits, not when
the process does. In the ptrace modes epochd forks the child on a pinned thread and keeps
that thread alive until the child exits, so closing a session does not kill it. That costs
one blocked OS thread per such child. In preload mode the child is forked by Go's
`os/exec` on whichever thread the runtime chooses, as in any Go program; lock the calling
goroutine to its thread (`runtime.LockOSThread`) if it must outlive that thread's choices.

### 4.12 Attaching to a many-threaded process is slow, or a thread is missed

Every thread is stopped, the state is written, then they resume; the stop rescans until a
pass finds no thread it has not already stopped, because a running thread can clone before
it is stopped. A process with hundreds of threads takes tens of milliseconds on a machine
with spare CPUs and much longer on a single CPU.

### 4.13 `sudo` says `effective uid is not 0`

```
sudo: effective uid is not 0, is /usr/bin/sudo on a file system with the 'nosuid' option set or an NFS file system without root privileges?
```

The file system is fine. Linux ignores the setuid bit and file capabilities of a program that is
traced by a process without `CAP_SYS_PTRACE`. The program sees the fake time, but runs without
its extra rights. This affects a command that `epochd run` or a session starts directly, and with
`--track` or `WithTracking()` everything that it starts. `epochd scan` can then say that the
command fails at today's date, although it passes on its own.

Run `epochd` or the test as root (`sudo epochd run ...`), so that nothing inside has to gain
rights. Or do without tracking, or use preload mode: `sudo` called from a script then works, but
what it runs reads real time.

## 5. Isolating a problem

**Is it epochd, or the kernel or sandbox?** `test/ptrace-probe` does what epochd does at an
exec stop (ptrace a `fork` + `exec`, optionally with `PTRACE_SETREGS`) and injects nothing:

```bash
setsid -w go run ./test/ptrace-probe -variant none
setsid -w go run ./test/ptrace-probe -variant setregs
```

Healthy variants print the date, `hi`, and `probe: the shell exited with status 0`. If
`none` fails, something is interfering with ptrace itself, not epochd. Its header comment
explains how to read each combination.

**Reproduce in a clean container** with the capabilities the DaemonSet uses:

```bash
docker run -it --rm --cap-add SYS_PTRACE --security-opt seccomp=unconfined \
  -v "$PWD:/src" -w /src golang:1.27 bash
```

then `go test ./internal/... ./pkg/...` inside, and the same in `pkg/faketime`, which is its own module.
Without `--security-opt seccomp=unconfined` and the capability, the ptrace tests fail with
`operation not permitted`.

**Run the reliability tests** (they exercise races, leaks, zombies, `Close` under load, and
real programs):

```bash
cd pkg/faketime
go test -race -run TestReliability -v .
```

and for a flaky one, run it many times in fresh processes, ideally on one CPU
(`docker run --cpus=1 ...`): the races that matter showed up there first.
`go test -tags explore -run Explore -v .` runs the exploratory checks that are too slow or
too destructive for CI.

**Compare the two preload and vDSO results.** `epochd run --mode=preload` and
`--mode=vdso` on the same command show which mode a discrepancy belongs to.

**Use `strace`.** `strace -f -e trace=ptrace,wait4,process_vm_readv,process_vm_writev -p <pid of the epochd
process>` shows the exact ptrace conversation. Attach it to the process that is tracing,
not to the tracee: a process can have only one tracer.

## 6. Kubernetes (controller and agent)

The controller resolves a selector to pods, calls the node agent on each pod's node over
gRPC, and the agent injects the containers' processes (it needs `hostPID` and
`CAP_SYS_PTRACE`; see `deploy/README.md`).

```bash
kubectl -n epochd logs deploy/epochd-controller
kubectl -n epochd logs ds/epochd-agent
epochd status <id>
epochd resolve --namespace=NS --selector=SEL
```

- `resolve` shows what the selector matches, before any time is set: an empty answer is a
  selector or RBAC problem, not an injection problem.
- `status` shows the live injection state of each container the timeshift applies to.
- A `401` from the API means the token is missing or wrong (`EPOCHD_TOKEN` /
  `--auth-token-file`). `/healthz` and `/metrics` never need one.
- Agent calls that fail with `Unauthenticated`/`PermissionDenied` are a token mismatch
  between controller and agents; TLS errors name the certificate problem (the controller
  dials agents by node IP, so set `--agent-server-name` to a name in their certificate).
- If injecting fails with the ptrace error from 4.1, the agent's pod `securityContext`
  (seccomp profile, capabilities) is the first place to look. The agent runs without
  `privileged`.
- An agent restart (and a container restart) is part of the end-to-end suite; see
  `deploy/README.md` for what is expected.

## 7. Reporting a bug

Please include:

0. The output of `epochd version` and `epochd doctor` (or `doctor --json`), run in the
   container or on the host where it fails. It covers the kernel, distribution, ptrace_scope,
   capabilities, seccomp, security modules and a live probe of each mode, which makes most of
   items 1 and 3 below unnecessary.
1. The container runtime and version, and whether it is Kubernetes (which version, and the
   agent's `securityContext`).
2. The mode (`epochd` flags or the session options), and what the target is: its path,
   `file` output (dynamic, static, Go, setuid), and the language runtime.
3. Only if `doctor` cannot run there: `cat /proc/sys/kernel/yama/ptrace_scope` and `grep -E
   'Seccomp|CapEff' /proc/PID/status`.
4. What you expected and what the process printed, with the real and fake times.
   From Go, the output of the session with `faketime.WithLogger` at debug level shows the mode each
   process got and why, and every clock change.
5. For a process left stopped or traced: `grep -E '^(State|TracerPid):' /proc/PID/status`
   and the ptrace trace for that pid (`--debug`, `faketime.WithLogger`, or `EPOCHD_PTRACE_DEBUG=1`).
6. For a clock that is wrong: `grep -E 'vdso|rwxp|epochd' /proc/PID/maps` and, for preload,
   the process's `LD_PRELOAD`.
7. The output of `test/ptrace-probe` for each variant, if ptrace behaviour is the question.
