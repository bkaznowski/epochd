# Local processes

How to fake the clock of a process on your own machine, from the command line or from Go.
Linux only.

## Running a command: `run`

```bash
epochd run --time=2030-01-01T00:00:00Z [--freeze] [--track] [--mode=vdso|preload] -- COMMAND [ARGS]
```

`run` needs no privileges for a process it starts itself. Without them, `sudo` and other setuid
programs do not get their extra rights while they are traced: see
[Choosing a mode](#choosing-a-mode).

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
epochd: warning: the preload library was never loaded by "mydaemon", so it ran on real time.
```

## Changing a running process: `inject` and `reset`

```
epochd inject --pid=PID --time=RFC3339 [--freeze]
epochd reset  --pid=PID
```

| Flag | Description |
|------|-------------|
| `--pid` | Target process PID (required) |
| `--time` | Fake wall-clock time in RFC3339, e.g. `2030-01-01T00:00:00Z` |
| `--freeze` | Pin the clock at `--time` so it never advances |

**Permissions**: attaching to a process needs `CAP_SYS_PTRACE` (or `root`), or for your own
processes a `ptrace_scope` of 0:

```bash
echo 0 | sudo tee /proc/sys/kernel/yama/ptrace_scope
```

## From Go

The library is its own module:

```bash
go get github.com/bkaznowski/epochd/pkg/faketime
```

```go
session := faketime.NewSession(target, faketime.WithTracking())
defer session.Close()

// Freeze first, and the programs start with their clock frozen.
session.Freeze(target)

// The program, and every process it starts, see the fake time.
session.Start(cmd)
defer session.Stop(cmd, syscall.SIGTERM)

// Add a process that is already running. It keeps running after Close, so call
// session.Reset first to put it back on the real clock.
session.Attach(pid)

session.Advance(24 * time.Hour) // still frozen, a day later
session.SetTime(target)         // advancing from target
```

In a test, use `faketime.NewTestSession(t, target)`: it has tracking on and cleans up when the
test ends.

Use `session.WaitPID(cmd.Process.Pid)` to wait for a program. With tracking it does not wait
for output that goes to a buffer (`cmd.Stdout = &buf`), so call `cmd.Wait()` after it, and
ignore its error, before you read the buffer.

`faketime.Diagnose` returns the same report as `epochd doctor`.

## Choosing a mode

The mode can also be chosen per process within one `faketime.Session`, with `WithMode`,
`WithModeFilter` and `Session.StartMode`. `WithAutoMode()` makes the common choice for you:
preload for a binary that is positively a dynamically linked, non-Go ELF, ptrace for everything
else (scripts, Go, static, setuid) and for `Attach`.

A setuid program, such as `sudo`, or one with file capabilities gets the fake time from ptrace,
but Linux gives it its extra rights only if the process that traces it has `CAP_SYS_PTRACE`.
Without that, it runs as an ordinary program. In preload mode it keeps its rights, and reads real
time.

`ModePreloadEnv` puts the library in the environment without checking the launcher, which is
what a statically linked Python `.pex` needs: the launcher ignores the library, and the
interpreter it execs loads it. Ask for it with `Session.StartMode`. A static program that never
execs stays on real time without a word; `Session.PreloadAttached()` says whether anything
loaded the library. It does not count programs that run as another user than yours, although they
are on the fake clock.

A session's preload processes share one clock and one library copy (a single temporary
directory, not one per process). `WithPreloadDir(dir)` puts it somewhere other than `$TMPDIR`:
useful when `$TMPDIR` is a private mount or `noexec`, or when an endpoint-protection agent
kills processes that load a library from `/tmp` (seen with a database started under
preload; the same library under `/var/tmp` or `/dev/shm` was left alone). A relative `dir` is
relative to your program's working directory. A path with white space or a colon in it is an
error, because `LD_PRELOAD` cannot name it.

`SysProcAttr.Pdeathsig` on a process started with the vDSO mode is honoured; the thread that
forked the child is kept for its lifetime, because the signal fires when that thread exits.
`Session.SetTime` and friends skip a process that has exited (even one not yet waited for), so
calling `Prune` first is not needed.

`WithTracking` and `epochd run --track` follow every thread and process the program
starts, so a program started from any thread is on the fake clock from its first instruction.
What that costs:

- Starting a thread takes about 0.3 ms longer, and each signal briefly stops the thread that
  gets it. A program that reuses its threads hardly notices.
- `strace` and debuggers cannot attach to a thread that is being followed.
- A program that is paused with `SIGSTOP` can take 20 ms longer to go on after `SIGCONT`.

`WithMainThreadTracking` follows only the main thread of each process, which leaves the other
threads alone. A process started from one of those is then found by sweeping `/proc` every
100 ms and given the clock's current state; one that goes on to `exec` reads real time until
the next sweep reaches it. The same goes for a process that calls `exec` itself from another
thread.

## Absolute deadlines

A program that computes "now + 5s" from the fake clock and hands that absolute
`CLOCK_REALTIME` deadline to the kernel would wait against the real clock (a day too long
for a +1 day offset, not at all for a negative one). In preload mode the library
translates those deadlines back to real time for `pthread_cond_timedwait` (and
`_clockwait`), `sem_timedwait`, `pthread_mutex_timedlock`, the rwlock timed locks,
`pthread_timedjoin_np`, `pthread_clockjoin_np`, the C11 `cnd_timedwait` and `mtx_timedlock`,
`mq_timedreceive`, `mq_timedsend`, `clock_nanosleep(TIMER_ABSTIME)`, `timerfd_settime` and
`timer_settime`. A deadline long past still means "at once", and the largest `time_t` still
means "never". In a frozen clock the deadline is never reached, so the wait lasts as long
in real time as it was asked to in fake time. Translation happens when the call is made, so
an offset changed while a process is already blocked does not affect that wait, and a
`timerfd` that was `dup()`ed is not recognised, nor is a POSIX timer once 1024 more have been
created after it. C++'s `std::future::wait_until` with
`system_clock` is not translated either; `wait_for` is not affected. **`--mode=vdso` does not translate these:** it
only changes what the process reads, so there the original problem remains. Relative
timeouts and the monotonic clocks need nothing and behave normally.
