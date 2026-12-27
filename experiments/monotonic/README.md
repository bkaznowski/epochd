# Experiment: moving the monotonic clock

**A throwaway prototype, not for merging.** It shows that a jump of the clock can wake
sleeping programs. The findings, open decisions and work involved are in
[issue 94](https://github.com/bkaznowski/epochd/issues/94). It covers x86-64 Linux with glibc
only. The error handling is minimal, and `epochd` and `faketime` do not use it.

## What is here

| Path | What it does |
|---|---|
| `pkg/trampoline/src/trampoline.c` | The vDSO hook, which can now also move the monotonic clock |
| `pkg/inject/mono.go` | Sets that offset, and sends a signal to every thread |
| `pkg/inject/libc/wait.c` | The waiting routine: waits in slices of 20 ms against the fake clock |
| `pkg/inject/libcwait.go` | Finds libc's waiting system calls, sends them to that routine, and re-arms the interval timer |
| `experiments/monotonic/preload.c` | The same idea for Python as an `LD_PRELOAD` library |
| `experiments/monotonic/sites.py` | Lists the waiting system calls in a library and whether they can be patched |

## Try it

As root, with Go, gcc and, for the last one, PostgreSQL 16 (or set `PGBIN`):

```bash
cd experiments/monotonic
./build.sh

# Go: jump 25 hours, then send each thread one signal. Without it (0), an idle program stays asleep.
bin/gojump 1 25 bin/gosleeper idle
bin/gojump 0 25 bin/gosleeper idle     # prints STUCK

python3 tests/python_try.py 5          # five runs
python3 tests/postgres_try.py 5611 3   # port, runs

# Patched from the start: a 20 hour sleep that ends after 300 ms.
JUMP=25 AFTER=300ms bin/start sleep 72000

bin/start bin/cancel                   # pthread_cancel inside a patched wait
bin/race 45                            # threads that slip past the patch; NOFIX=1 shows the bug
```
