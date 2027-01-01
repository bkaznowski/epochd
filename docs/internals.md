# How epochd works

## The problem with patching time at the syscall level

The naive approach — intercept every `clock_gettime` syscall with ptrace — requires
stopping the process for each call. Go's runtime calls `clock_gettime` tens of thousands of
times per second. That's unusable.

## The vDSO shortcut

Modern Linux maps a small shared library called the **vDSO** ("virtual dynamic shared
object") into every process's address space. Glibc's wall-clock functions don't issue a
syscall at all — they call symbols in the vDSO, which reads the kernel's timekeeping data
from a shared memory page directly. This is why `clock_gettime` is typically ~20 ns instead
of ~200 ns.

Because the vDSO is a normal mapped region, its code is writable under `PTRACE_POKETEXT`
(which can write read-only-but-executable pages, exactly as debuggers write breakpoints).

**Three independent functions need patching, not one.** `clock_gettime`, `gettimeofday`, and
`time` are three separate compiled functions at three different addresses in the vDSO — they
are not aliases of each other, even though they all report the same wall clock. Patching only
`clock_gettime` (an earlier version of this tool did) silently misses anything that calls the
other two — notably PostgreSQL's `GetCurrentTimestamp()` and glibc/bash's own wall-clock reads
(`$EPOCHREALTIME`), both of which call `gettimeofday`. All three are patched today, each with
its own small stub, sharing one state struct so a single `SetTime`/`Freeze` call updates all of
them consistently.

## The injection sequence

The diagram and the steps show x86-64. What arm64 does differently is
[below](#arm64).

```
Inside the target process

[vdso]  read-only code, mapped by the kernel
  clock_gettime   first bytes replaced by a jump --> clock_gettime stub
  gettimeofday    first bytes replaced by a jump --> gettimeofday stub
  time            first bytes replaced by a jump --> time stub

[anonymous rwx page]  allocated by the target itself, with mmap
  clock_gettime stub
  gettimeofday stub
  time stub
  state (32 bytes)
    +0   int64   offsetSec
    +8   int64   offsetNsec
    +16  uint64  enabledMask   1 = advancing, 3 = frozen
    +24  uint32  seq           even = stable, odd = being written
    +28  uint32  check         checksum of the first three
```

What each stub does on an advancing clock:

| Stub | Real time from | Then |
|------|----------------|------|
| `clock_gettime` | the same system call | adds the offsets if the clock is `CLOCK_REALTIME` or `CLOCK_REALTIME_COARSE`, and normalises `tv_nsec` |
| `gettimeofday` | `clock_gettime(CLOCK_REALTIME)`, so that both agree to the microsecond | adds the offsets and cuts the result down to microseconds |
| `time` | `clock_gettime(CLOCK_REALTIME)`, as `time()` would drop the fraction of the second | adds the offsets and returns the seconds |

All three stubs live in one allocated page and share one state struct, so a single
`SetTime`/`Freeze`/`Advance` call updates the fake time for all three functions at once —
`clock_gettime`, `gettimeofday`, and `time` in a target process always agree with each other
to the second.

**Step by step** (see `internal/inject/inject.go`):

1. **vDSO discovery** — parse `/proc/<pid>/maps` for `[vdso]`, read those bytes via
   `/proc/<pid>/mem`, parse with `debug/elf`, resolve the `clock_gettime`, `gettimeofday`,
   and `time` symbols → three absolute addresses (`internal/vdso.VDSOInfo`).

2. **Remote mmap** — while the target is ptrace-stopped, temporarily overwrite eight
   bytes at the `clock_gettime` entry (used as a scratch location; it isn't touched again
   until step 4) with `mov eax, SYS_mmap; syscall; int3`, set registers for
   `mmap(addr, 4096, PROT_RWX, MAP_PRIVATE|MAP_ANON|MAP_FIXED_NOREPLACE, -1, 0)`,
   resume, wait for the `int3` SIGTRAP, read `RAX` for the new page address, restore
   original bytes and registers. The address is chosen by scanning `/proc/<pid>/maps` for
   the lowest free page within ±2 GB of the vDSO entry (required for `JMP rel32` reach) —
   all three hooked functions live in the same few-KB vDSO mapping, so one page is in reach
   of all three.

3. **Write trampoline** — copy the embedded binary payload (all three stubs + shared
   state) into the new page with `offsetSec`/`offsetNsec` already set. Use
   `process_vm_writev` (no ptrace stop needed for writeable pages).

4. **Patch vDSO** — for each of the three functions, write `E9 <disp32>` over its first 5
   bytes using `PTRACE_POKETEXT` (the only way to write a read-only mapped page), targeting
   that function's own stub offset in the trampoline page.

5. **Detach** — the target resumes. Every subsequent `clock_gettime`, `gettimeofday`, or
   `time` call now goes through the corresponding trampoline stub.

6. **Update time** — `SetTime` / `Freeze` writes a new state struct (32 bytes) into the
   trampoline page using `process_vm_writev`. No ptrace needed. The `enabledMask` field
   controls behaviour: `MaskEnabled = 1` (bit 0 set) means advancing mode — each stub adds
   `(offsetSec, offsetNsec)` to the real time. `MaskFrozen = 3` (bits 0+1 set) means
   freeze mode — the offsets encode an absolute timestamp; each stub ignores the real
   time and returns that value directly. A sequence number in the struct (a seqlock)
   stops a stub from seeing a half-written update.

### arm64

The sequence is the same, with other instructions (`internal/inject/arch_arm64.go`):

| | x86-64 | arm64 |
|---|---|---|
| Hooked functions | `clock_gettime`, `gettimeofday`, `time` | `clock_gettime`, `gettimeofday`; the vDSO has no `time` |
| Jump over the entry | `JMP rel32`, 5 bytes | `b`, 4 bytes, usually in place of the second instruction |
| Reach of the jump | ±2 GB | ±128 MB |
| Remote system call | `mov eax, nr; syscall; int3` | `mov x0, x9; svc #0; brk #0` |
| Trampoline code written with | `process_vm_writev` | `PTRACE_POKETEXT`, so that the kernel flushes the instruction cache |

The first instruction usually stays, for two reasons. The vDSO can be mapped guarded, where
an indirect call has to land on `bti c` or `paciasp`. And `paciasp` signs the return address,
which a later instruction checks. A signal can stop a thread between the first two
instructions, and the hook can go in or out before the handler returns there. Because only
the second one changes, the return address is signed either way. After `paciasp`, the jump
goes to a short piece of code in the trampoline page that takes the signature off
(`pageCode` in `arch_arm64.go`).

On x86-64, taking the hook out is safe in the same way. Putting it in is not safe while a
thread is in a handler that returns to the middle of the overwritten bytes. The kernel saves
the return address on the handler's stack, so epochd looks for one there first, and lets the
process go on for a moment if it finds one (`seizeToPatch`).

## The trampoline

### Source: `internal/trampoline/src/trampoline.c`

The payload is freestanding C: no libc, no startup code, no stack protector. It contains
three independent entry points, one per hooked vDSO function, followed by one shared state
struct. `inject.go` JMP-patches each vDSO function's real entry point to the corresponding
`*_entry` symbol. The only assembly is the `syscall` instruction inside two tiny inline
helpers; register allocation, spilling and the System V calling convention are left to the
compiler.

Some sandboxes do not have `process_vm_readv` and `process_vm_writev`, and answer them with
`ENOSYS`. epochd then uses `/proc/PID/mem`, which the kernel allows to the same processes. It
does not do so if the calls are refused (`EPERM`).

State struct, shared by all three hooks and written by the Go layer with
`process_vm_writev`:

```c
struct state {
    int64_t  offset_sec;    /* +0   advancing: added to tv_sec;  frozen: absolute tv_sec  */
    int64_t  offset_nsec;   /* +8   advancing: added to tv_nsec; frozen: absolute tv_nsec */
    uint64_t enabled_mask;  /* +16  bit 0 = enabled, bit 1 = freeze mode                  */
    uint32_t seq;           /* +24  seqlock: even = stable, odd = being written            */
    uint32_t check;         /* +28  checksum of offset_sec, offset_nsec and enabled_mask   */
};
```

Key design choices:
- **No call back into original vDSO code**: each hook issues a raw `syscall` to get the
  real time. This avoids saving, relocating and re-executing the original instruction
  bytes (the fiddly part of classic inline hooks). The cost is that an advancing clock pays
  a real syscall per read.
- **Position-independent**: every access to the state struct is RIP-relative, so the
  payload can be placed anywhere within the JMP's reach. The build fails if the object
  contains an absolute address, a GOT/PLT entry or a `call`.
- **`clock_gettime` intercepts `CLOCK_REALTIME` and `CLOCK_REALTIME_COARSE`** (same wall
  clock, the latter is just a faster/coarser read of it). `CLOCK_MONOTONIC`,
  `CLOCK_BOOTTIME`, etc. deliberately pass through unchanged, so
  timeouts and latency measurements that use them keep seeing real elapsed time. Not every
  program's do: PostgreSQL compares `statement_timeout` and lock waits with the wall clock, so
  they follow the fake one.
- **`gettimeofday` and `time` are also intercepted**, not just `clock_gettime`: they are
  independent functions at independent vDSO addresses, not aliases, and PostgreSQL's
  `GetCurrentTimestamp()` calls `gettimeofday`, not `clock_gettime`.
- **`time_entry` calls the real `clock_gettime(CLOCK_REALTIME)` internally, not the
  `time()` syscall**: `SYS_time` only ever returns whole seconds, discarding the real
  fractional second before the trampoline would ever see it, which could make `time()`
  disagree with `clock_gettime`/`gettimeofday` about the current second by up to 1s
  whenever `offset_nsec` was nonzero. Applying the same carry-normalised add keeps all
  three in agreement to the second.
- **Errors are the real errors.** A hook returns what the real vDSO function would: 0, or
  a negative errno such as `-EINVAL` for an unsupported clock or `-EFAULT` for a bad
  pointer. `gettimeofday`'s timezone pointer is passed on to the kernel in every mode, as
  only the kernel knows what belongs there.

### Building

```bash
internal/trampoline/src/build.sh        # needs only Docker
```

The build compiles `trampoline.c` with `link.ld`, verifies the result is genuinely
position-independent, and writes these artifacts into `internal/trampoline/` for each of `amd64`
and `arm64`, all of which are
committed so that consumers need no C toolchain:

| File | Purpose |
|------|---------|
| `trampoline_ARCH.bin` | The flat blob Go embeds |
| `trampoline_ARCH.elf` | The linked ELF; tests read its symbol table |
| `offsets_generated_ARCH.go` | `StateOffset` and the three `*EntryOffset` constants (`TimeEntryOffset` is -1 on arm64, whose vDSO has no `time`), read from the ELF's symbols rather than counted by hand |
| `trampoline.src.sha256` | Hash of `trampoline.c` and `link.ld` |

Nothing relies on a developer remembering to rebuild. `go test ./internal/trampoline` checks
that each `*EntryOffset` and `StateOffset` equals its symbol's address in the ELF, that
each `.bin` is the flat image of that ELF with `g_state` as its last 32 bytes, and
that the sources still hash to the recorded value, so editing the C without rebuilding
fails the test. A further set of tests maps the blob executable and calls the hooks
directly, covering carry and borrow, error propagation and argument passthrough without
ptrace or a target process.

### Embedding

```go
//go:embed trampoline_amd64.bin // or trampoline_arm64.bin, by GOARCH
var Payload []byte
```

The binary is embedded at build time. No runtime file I/O; no CGo.

## `internal/inject` internals

### `findNearbyGap` — why a plain mmap hint isn't enough

`JMP rel32` has a range of ±2 GB, and the arm64 branch only ±128 MB. Anonymous `mmap(hint,
...)` asks the kernel to try placing the region near `hint`, but the kernel is free to
ignore it — and will, when the address space near the vDSO is saturated (common in Docker
where ASLR places the vDSO near the top of userspace, leaving little room above it).

`findNearbyGap` reads `/proc/<pid>/maps` while the tracee is ptrace-stopped (so the map is
stable) and finds the lowest unmapped page within that range of the vDSO entry. That
address is then passed to `remoteMmap` with `MAP_FIXED_NOREPLACE`, which either lands
exactly there or fails with `EEXIST` (no silent fall-back to a far address).

### `remoteMmap` — making the target allocate its own page

The target calls `mmap` on its own behalf so the resulting page is in its own address
space. The sequence:

1. Save the tracee's registers and 8 bytes at `clock_gettime`.
2. Overwrite those bytes with `mov eax, SYS_mmap; syscall; int3`
   (`B8 <nr> 0F 05 CC`, 8 bytes).
3. Set `RIP = clock_gettime` and the argument registers.
4. `PTRACE_CONT` → wait for `SIGTRAP` from the `int3`.
5. Read the result from `RAX`.
6. Restore the original bytes and registers.

The `clock_gettime` vDSO entry is used as the scratch location for this one-time mmap call
because it is already known to be executable and reachable — `gettimeofday` and `time`
aren't touched here. The code loads the system call's number itself, because a process
stopped at its `exec` is still inside that call: on the way out, the kernel stores the
result of `exec` in `RAX`, over anything put there. The final `JMP rel32` patches happen later, once per hooked function
(`clock_gettime`, `gettimeofday`, `time`), after the trampoline has been written.

### `writeState` / `SetTime` / `Freeze` — live updates with no ptrace

After injection, updating the fake time requires only `process_vm_writev` into the state
struct. The target does not need to be stopped. The word at +24 is a seqlock sequence: the
writer (`writeSeqlocked`) sets it odd, writes the three fields and their checksum, then
sets it even, and each hook copies the fields only while it is even and unchanged, so a
read can never combine two updates. `Handle.Generation` still counts writes, for observability.

### Signals during an injection

A signal can arrive for a thread that is being stopped, or that runs code for epochd. It must
not get lost, and it must not run a handler then: the handler would return to where the
thread was, which can be inside the bytes that are about to change. So the thread's signal
mask is changed for that time with `PTRACE_SETSIGMASK`. The signal stays pending in the
kernel, and is delivered as it was sent once the thread is let go.

Signals that a thread causes itself are the exception: faults, `SIGTRAP` and `SIGSYS`. The
kernel takes a handler away if it has to raise one of these while it is blocked. If one
arrives while epochd stops the thread, the thread goes on to the first instruction of its
handler, with its own signal mask, and stops there.

### `Uninstall`, and processes that something else has hooked

`Uninstall` writes the original vDSO bytes back. Usually those are the bytes that the
injection found. If it found a jump out of the vDSO, another version of epochd had hooked
the process, and the bytes come from epochd's own vDSO instead, which is the same in every
process. If epochd itself runs on a fake clock, that one is hooked too: it can then still
change other processes' clocks, but `Uninstall` returns an error for a process that was
already hooked.

### `Tracer` — OS-thread affinity for ptrace

Linux requires that every `ptrace` call for a given tracee come from the same OS thread
that attached to it. Go's scheduler moves goroutines between OS threads freely,
which would break this. `Tracer` solves it by owning a single goroutine that calls
`runtime.LockOSThread()` at startup and never releases it. All ptrace operations are sent
as closures over a channel and executed on that pinned thread.

### `StartAndFollowChild` vs `Seize`

| | `StartAndFollowChild` | `Seize` |
|---|---|---|
| Mechanism | The child calls `PTRACE_TRACEME` and stops at its `exec` | `PTRACE_SEIZE` and `PTRACE_INTERRUPT` on every thread |
| Requires | Starting the process, and `CAP_SYS_PTRACE` if it runs as another user | `CAP_SYS_PTRACE`, or for your own processes `ptrace_scope` 0 |
| Used by | `epochd run` and `scan`, `Session.Start` | `epochd inject` and `docker`, `Session.Attach`, the agent |

`PTRACE_SEIZE` is used and not `PTRACE_ATTACH` because it sends the target no `SIGSTOP`.

### Paused programs

When a followed program gets `SIGSTOP`, its threads stop for the tracer first, and it would
undo the pause by resuming them. It leaves them stopped until the program is sent `SIGCONT`,
which it looks for every 20 ms: the kernel does not tell a tracer of it while every thread is
stopped. `PTRACE_LISTEN` would, but does not work for a program that the tracer started.

When both signals come close together, they can be reported in the wrong order, as each thread
reports its own: a stop after the `SIGCONT` that ended it, or a `SIGCONT` after the next
`SIGSTOP`. So epochd does not go by the reports. It resumes the program if a `SIGCONT` still
waits, as a later `SIGSTOP` would have taken it away. It also looks at the other threads: a
pause stops them all, and if one still runs or sleeps, the pause is over. If all have stopped,
it asks the kernel, which remembers a `SIGCONT` until the next pause is complete.

That last answer can be missing. If epochd attached to the program, and the program's own
parent asks to be told when it goes on, as shells can, the kernel may tell the parent first and
then forget the `SIGCONT`. If the thread that took the signal has exited as well, nothing shows
that the pause is over, and the program stays stopped until the next `SIGCONT`.

A new pause begins when epochd passes the `SIGSTOP` on. So any stop that a thread has made by
then, reported or not, is from an earlier one, and that thread is resumed.

Each new thread begins with a `SIGSTOP` from the kernel, which epochd does not pass on. A
`SIGCONT` takes that one away too, so the first `SIGSTOP` of a thread can be a real one. The
kernel's own has no sender.

A program can be paused already when epochd attaches to it, or be on the way to it. Its main
thread runs the code that patches the program, and then has to be paused again. So epochd asks
every thread it keeps to stop once more before it resumes them, and the kernel says at that
stop whether the program is still paused.

## Torn reads

**State reads are a seqlock.** A `SetTime` racing with a concurrent `clock_gettime`
cannot be seen half done. Measured while the clock was flipped between two values as fast
as possible: 0 torn reads in 310 million reads over 93,000 updates; before the seqlock,
7,112 of 366 million reads over 152,000 updates were a mix of the two.

If the writer is paused or killed halfway, a hook does not wait for it forever. After 4,096
tries it takes the fields as they are, provided that they match their checksum. So it gets
the old clock or the new one, and not some of each. It counts its tries again for each
update, so a run of slow updates does not use them up.
