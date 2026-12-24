# Local processes

How to fake the clock of a process on your own machine, from the command line or from Go.
Linux only.

## Running a command: `run`

```bash
faketimectl run --time=2030-01-01T00:00:00Z [--freeze] [--track] [--mode=vdso|preload] -- COMMAND [ARGS]
```

`run` needs no privileges for a process it starts itself.

There are two ways to fake the clock, chosen per command with `--mode`:

| | `--mode=vdso` (default) | `--mode=preload` |
|---|---|---|
| How | ptrace + patched vDSO | `LD_PRELOAD` library |
| Works on | any binary, including Go and statically linked ones | dynamically linked, non-Go binaries (glibc **and** musl/Alpine) |
| Children | `--track` follows forks and re-injects after `exec` | always inherit it through the environment |
| Needs ptrace | yes | no |
| Cannot reach | — | a child started with a scrubbed environment (`env -i`) |

Preload mode refuses a binary it cannot affect (Go or static) and says which mode to use.
It also tells you when the library was never loaded by the command, in which case the
command ran on real time:

```
faketimectl: warning: the preload library was never loaded by "mydaemon", so it ran on real time.
```

## Changing a running process: `inject` and `reset`

```
faketimectl inject --pid=PID --time=RFC3339 [--freeze]
faketimectl reset  --pid=PID
```

| Flag | Description |
|------|-------------|
| `--pid` | Target process PID (required) |
| `--time` | Fake wall-clock time in RFC3339, e.g. `2030-01-01T00:00:00Z` |
| `--freeze` | Pin the clock at `--time` so it never advances |

**Permissions**: local injection calls `PTRACE_ATTACH`, which requires `CAP_SYS_PTRACE`
(or `root`) and `ptrace_scope` ≤ 1:

```bash
echo 0 | sudo tee /proc/sys/kernel/yama/ptrace_scope
```

## From Go

The library is its own module:

```bash
go get github.com/bkaznowski/epochd/pkg/faketime
```

```go
// Start a child process with its clock frozen at target.
handle, err := faketime.StartFrozen(cmd, target)

// Attach to an already-running process.
handle, err = faketime.AttachFrozen(pid, target)

// Freeze/unfreeze via the handle.
handle.Freeze(newTarget)
handle.SetTime(advancingTarget) // switches back to advancing mode

// Session-level freeze.
session := faketime.NewSession(target)
session.Freeze(target)
session.Start(cmd) // new processes joined after Freeze() are also frozen

// Session with fork/exec tracking — children and exec'd processes are
// automatically injected. Close() shuts the watcher down.
session := faketime.NewSession(target, faketime.WithTracking())
defer session.Reset()
defer session.Close()
session.Start(cmd) // parent + all descendants see fake time
```

`Advance` moves a handle or a whole session forwards or back:

```go
err = handle.Advance(24 * time.Hour)
err = session.Advance(-time.Hour)
```

`faketime.Diagnose` returns the same report as `faketimectl doctor`.

## Choosing a mode

The mode can also be chosen per process within one `faketime.Session`, with `WithMode`,
`WithModeFilter` and `Session.StartMode`. `WithAutoMode()` makes the common choice for you:
preload for a binary that is positively a dynamically linked, non-Go ELF
(`preload.CheckStrict`), ptrace for everything else (scripts, Go, static, setuid) and for
`Attach`.

`WithAutoModeLenient()` is the opposite default: preload unless it is known not to work. A
dynamic binary or a script gets preload, a static non-Go binary gets `ModePreloadEnv`, and a Go
or setuid binary (and `Attach`) gets ptrace. `ModePreloadEnv` only puts the library in the
environment without checking the launcher, which is what a statically linked Python `.pex`
needs: the launcher ignores the library, the interpreter it execs loads it. The cost of the
lenient policy is that a script which execs a Go binary, or a static program that never execs,
stays on real time without a word; `Handle.PreloadAttached()` says whether anything loaded
the library.

A session's preload processes share one clock and one library copy (a single temporary
directory, not one per process). `WithPreloadDir(dir)` puts it somewhere other than `$TMPDIR`:
useful when `$TMPDIR` is a private mount or `noexec`, or when an endpoint-protection agent
kills processes that load a library from `/tmp` (seen with a database started under
preload; the same library under `/var/tmp` or `/dev/shm` was left alone).

`SysProcAttr.Pdeathsig` on a process started with the vDSO mode is honoured; the thread that
forked the child is kept for its lifetime, because the signal fires when that thread exits.
`Session.SetTime` and friends skip a process that has exited (even one not yet waited for), so
calling `Prune` first is not needed.

`WithTracking` and `faketimectl run --track` follow every thread and process the program
starts, so a program started from any thread is on the fake clock from its first instruction.
What that costs:

- Starting a thread takes about 0.3 ms longer, and each signal briefly stops the thread that
  gets it. A program that reuses its threads hardly notices.
- `strace` and debuggers cannot attach to a thread that is being followed.
- Pausing the program with `SIGSTOP` does not work: it is resumed at once.

`WithMainThreadTracking` follows only the main thread of each process, which leaves the other
threads alone. A process started from one of those is then found by sweeping `/proc` every
100 ms and given the clock's current state; one that goes on to `exec` reads real time until
the next sweep reaches it.

## Absolute deadlines

A program that computes "now + 5s" from the fake clock and hands that absolute
`CLOCK_REALTIME` deadline to the kernel would wait against the real clock (a day too long
for a +1 day offset, not at all for a negative one). In preload mode the library
translates those deadlines back to real time for `pthread_cond_timedwait` (and
`_clockwait`), `sem_timedwait`, `pthread_mutex_timedlock`, the rwlock timed locks,
`pthread_timedjoin_np`, `clock_nanosleep(TIMER_ABSTIME)`, `timerfd_settime` and
`timer_settime`. In a frozen clock the deadline is never reached, so the wait lasts as long
in real time as it was asked to in fake time. Translation happens when the call is made, so
an offset changed while a process is already blocked does not affect that wait, and a
`timerfd` that was `dup()`ed is not recognised. **`--mode=vdso` does not translate these:** it
only changes what the process reads, so there the original problem remains. Relative
timeouts and the monotonic clocks need nothing and behave normally.
