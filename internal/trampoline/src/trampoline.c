/* internal/trampoline/trampoline.c
 *
 * Position-independent x86-64 vDSO hook payloads for clock_gettime,
 * gettimeofday, and time. inject.go JMP-patches each function's real vDSO
 * entry point to the corresponding *_entry symbol below; all three share the
 * single g_state struct, which must stay the LAST thing in the blob so that
 * StateOffset == len(Payload) - StateSize (see link.ld and trampoline.go).
 *
 * Build with ./build.sh (a Docker build; see that file). It compiles this file
 * and link.ld into a flat blob, checks that the result is genuinely
 * position-independent, and regenerates trampoline.bin and
 * offsets_generated.go from the linker's symbol table, so the entry offsets
 * are never counted by hand.
 *
 * Freestanding: no libc, no CRT startup, no stack protector. Calling the real
 * libc clock_gettime()/gettimeofday()/time() from here would recurse into the
 * vDSO entry we just replaced, so the raw_syscallN() helpers below -- each one
 * inline `syscall` instruction -- are the only assembly in this file.
 * Everything else (register allocation, spilling arguments across the
 * syscall, the SysV calling convention these functions are entered with) is
 * ordinary C left to the compiler.
 *
 * State struct layout (shared by all three hooks, written by the Go layer via
 * process_vm_writev -- see trampoline.go's Field* constants):
 *   +0   int64  offset_sec    advancing: added to the real tv_sec
 *                             frozen:    the absolute tv_sec to return
 *   +8   int64  offset_nsec   advancing: added to the real tv_nsec
 *                             frozen:    the absolute tv_nsec to return
 *   +16  uint64 enabled_mask  bit 0 = interception enabled
 *                             bit 1 = freeze mode (no real read at all)
 *   +24  uint32 seq           seqlock sequence, written by the Go layer: even = the
 *                             fields above are stable, odd = an update is in
 *                             progress. A reader takes a snapshot only while it
 *                             is even and unchanged across the read (see
 *                             read_state), so it can never combine the fields of
 *                             two different updates (a torn read), such as the
 *                             seconds of one clock and the nanoseconds of
 *                             another, or the mask of one with the offset of
 *                             the other. The writer is process_vm_writev, which
 *                             cannot write 32 bytes atomically, so it writes seq
 *                             odd, then the fields and check, then seq even.
 *   +28  uint32 check         a checksum of the three fields (state_check), written
 *                             together with them. It tells a reader that has given
 *                             up on seq whether its copy is whole.
 *
 * Error handling: a hooked function returns what the real vDSO function
 * would -- 0 on success, a negative errno on failure -- so a caller probing an
 * unsupported clock or passing a bad pointer sees the real error rather than
 * a bogus success. When the real read fails the offset is not applied.
 */

#include <stdint.h>

#if defined(__x86_64__)
#define SYS_clock_gettime 228
#define SYS_gettimeofday   96
#define SYS_time          201
#elif defined(__aarch64__)
/* The same source builds the arm64 blob. arm64 has no time system call and its
 * vDSO no time(), so that hook is x86-64 only. */
#define SYS_clock_gettime 113
#define SYS_gettimeofday  169
#else
#error "unsupported architecture"
#endif

#define CLOCK_REALTIME        0
#define CLOCK_REALTIME_COARSE 5

#define MASK_ENABLED 1u
#define MASK_FROZEN  2u

#define NS_PER_SEC 1000000000LL

struct timespec {
    int64_t tv_sec;
    int64_t tv_nsec;
};

struct timeval {
    int64_t tv_sec;
    int64_t tv_usec;
};

struct state {
    int64_t  offset_sec;
    int64_t  offset_nsec;
    uint64_t enabled_mask;
    uint32_t seq;
    uint32_t check;
};

/* Kept in its own linker section so link.ld can place it last. `volatile`
 * stops the compiler from caching or eliding reads of memory that another
 * process writes behind its back; `used` keeps it alive without references
 * from outside this translation unit. */
__attribute__((section(".tramp_state"), used))
static volatile struct state g_state = { 0, 0, MASK_ENABLED, 0, 0 };

#if defined(__x86_64__)

/* The `syscall` instruction clobbers rcx (return rip) and r11 (rflags). */
static inline long raw_syscall1(long nr, long a1)
{
    long ret;
    __asm__ volatile("syscall"
                     : "=a"(ret)
                     : "0"(nr), "D"(a1)
                     : "rcx", "r11", "memory");
    return ret;
}

static inline long raw_syscall2(long nr, long a1, long a2)
{
    long ret;
    __asm__ volatile("syscall"
                     : "=a"(ret)
                     : "0"(nr), "D"(a1), "S"(a2)
                     : "rcx", "r11", "memory");
    return ret;
}

#define cpu_relax() __builtin_ia32_pause()

#else /* __aarch64__ */

/* The kernel preserves every register but x0, which carries the result. */
static inline long raw_syscall1(long nr, long a1)
{
    register long x8 __asm__("x8") = nr;
    register long x0 __asm__("x0") = a1;
    __asm__ volatile("svc #0" : "+r"(x0) : "r"(x8) : "memory");
    return x0;
}

static inline long raw_syscall2(long nr, long a1, long a2)
{
    register long x8 __asm__("x8") = nr;
    register long x0 __asm__("x0") = a1;
    register long x1 __asm__("x1") = a2;
    __asm__ volatile("svc #0" : "+r"(x0) : "r"(x8), "r"(x1) : "memory");
    return x0;
}

#define cpu_relax() __asm__ volatile("yield")

#endif

/* How long a reader waits for a writer to finish before it settles for a copy taken
 * while seq is odd (see read_state). A live writer holds seq odd for the length of two
 * syscalls, but it can be preempted in that window; one that died inside it leaves seq
 * odd for good, and a process must not hang on that. */
#define SEQ_SPINS 4096

/* A copy of the state. */
struct snap {
    int64_t  sec;
    int64_t  nsec;
    uint64_t mask;
};

/* The checksum of a copy. stateCheck in trampoline.go must compute the same. */
static inline __attribute__((always_inline)) uint32_t state_check(struct snap s)
{
    const uint64_t k = 0x9E3779B97F4A7C15u;
    uint64_t x = (uint64_t)s.sec;
    x = (x ^ (x >> 32)) * k + (uint64_t)s.nsec;
    x = (x ^ (x >> 32)) * k + s.mask;
    x = (x ^ (x >> 32)) * k;
    return (uint32_t)(x >> 32);
}

/* Seqlock reader: copy the fields, and accept the copy only if seq was even before
 * and unchanged after. Always inlined: the hooks are copied into the target as flat
 * code, so a call to a helper in another section would not survive.
 *
 * A writer that is paused or dead leaves seq odd. After SEQ_SPINS tries the reader stops
 * waiting for it, and takes the fields as they are: the old clock or the new one. The
 * writer may go on at that very moment, so the copy must then match its checksum, or it
 * could be some of each. The second limit is only reached if a writer stopped halfway
 * through the few bytes of the fields themselves. Both limits are for one update: when
 * seq changes, the writer is alive, and the reader starts to count again. */
static inline __attribute__((always_inline)) struct snap read_state(void)
{
    struct snap s = {0, 0, 0};
    uint32_t last = 0;
    for (int i = 0; i < 8 * SEQ_SPINS; i++) {
        uint32_t before = __atomic_load_n(&g_state.seq, __ATOMIC_ACQUIRE);
        if (before != last) {
            last = before;
            i = 0;
        }
        s.sec  = g_state.offset_sec;
        s.nsec = g_state.offset_nsec;
        s.mask = g_state.enabled_mask;
        uint32_t check = g_state.check;
        __atomic_thread_fence(__ATOMIC_ACQUIRE);
        if (!(before & 1u) && __atomic_load_n(&g_state.seq, __ATOMIC_RELAXED) == before)
            break;
        if (i >= SEQ_SPINS && check == state_check(s))
            break;
        cpu_relax();
    }
    return s;
}

/* One correction step is enough: the Go layer keeps offset_nsec in
 * (-1e9, 1e9), so adding it to a normalised fraction overshoots by at most
 * one second. */
static inline void normalize(int64_t *sec, int64_t *nsec)
{
    if (*nsec >= NS_PER_SEC) {
        *nsec -= NS_PER_SEC;
        *sec += 1;
    } else if (*nsec < 0) {
        *nsec += NS_PER_SEC;
        *sec -= 1;
    }
}

/* clock_gettime(clockid_t clk_id, struct timespec *tp)
 *
 * Intercepts CLOCK_REALTIME and CLOCK_REALTIME_COARSE only; every other
 * clk_id (CLOCK_MONOTONIC and friends) passes straight through so a target's
 * internal timeout/latency logic keeps seeing real elapsed time. Advancing
 * mode reads the real clock with the caller's own clk_id, so COARSE stays
 * coarse.
 */
__attribute__((section(".tramp_text.clock_gettime"), used))
int clock_gettime_entry(int clk_id, struct timespec *tp)
{
    if (clk_id != CLOCK_REALTIME && clk_id != CLOCK_REALTIME_COARSE)
        return (int)raw_syscall2(SYS_clock_gettime, clk_id, (long)tp);

    struct snap st = read_state();
    if (!(st.mask & MASK_ENABLED))
        return (int)raw_syscall2(SYS_clock_gettime, clk_id, (long)tp);

    if (st.mask & MASK_FROZEN) {
        tp->tv_sec  = st.sec;
        tp->tv_nsec = st.nsec;
        return 0;
    }

    long rc = raw_syscall2(SYS_clock_gettime, clk_id, (long)tp);
    if (rc)
        return (int)rc;
    int64_t sec  = tp->tv_sec + st.sec;
    int64_t nsec = tp->tv_nsec + st.nsec;
    normalize(&sec, &nsec);
    tp->tv_sec  = sec;
    tp->tv_nsec = nsec;
    return 0;
}

/* gettimeofday(struct timeval *tv, struct timezone *tz)
 *
 * struct timeval is the same 16-byte {sec, frac} shape as struct timespec,
 * just microseconds instead of nanoseconds. This is PostgreSQL's
 * GetCurrentTimestamp() and glibc/bash's own wall-clock reads (e.g. bash's
 * $EPOCHREALTIME) -- neither of which goes through clock_gettime's vDSO entry
 * at all, hence hooking it separately.
 *
 * The real time comes from clock_gettime, and is cut down to microseconds only
 * after the offset is added. Cutting down each on its own would put this clock
 * up to a microsecond ahead of clock_gettime's, or two behind.
 *
 * Only the kernel knows what belongs in tz, so it is asked for that in every mode.
 */
__attribute__((section(".tramp_text.gettimeofday"), used))
int gettimeofday_entry(struct timeval *tv, void *tz)
{
    struct snap st = read_state();
    if (!(st.mask & MASK_ENABLED))
        return (int)raw_syscall2(SYS_gettimeofday, (long)tv, (long)tz);

    if (tv) {
        int64_t sec  = st.sec;
        int64_t nsec = st.nsec;
        if (!(st.mask & MASK_FROZEN)) {
            /* Into tv itself, so that a bad pointer is an error as usual. */
            long rc = raw_syscall2(SYS_clock_gettime, CLOCK_REALTIME, (long)tv);
            if (rc)
                return (int)rc;
            sec  += tv->tv_sec;
            nsec += tv->tv_usec; /* nanoseconds, from clock_gettime */
            normalize(&sec, &nsec);
        }
        tv->tv_sec  = sec;
        tv->tv_usec = nsec / 1000;
    }
    return tz ? (int)raw_syscall2(SYS_gettimeofday, 0, (long)tz) : 0;
}

#if defined(__x86_64__)

/* time(time_t *tloc) -> seconds since epoch, also stored to *tloc if non-NULL.
 *
 * Deliberately does not use the time() syscall for the advancing-mode real
 * reading: SYS_time only ever returns whole seconds, discarding the real
 * fractional second before we would ever see it, so a nonzero offset_nsec
 * could silently carry or borrow across a second boundary this function had
 * no way to detect, making it disagree with clock_gettime/gettimeofday about
 * the current second by up to 1s for the same instant. Instead this reads the
 * real clock_gettime(CLOCK_REALTIME) and applies the same carry-normalised
 * add those two use, so all three hooks always agree. If that read fails it
 * falls back to the real time() syscall rather than returning garbage.
 */
__attribute__((section(".tramp_text.time"), used))
long time_entry(long *tloc)
{
    struct snap st = read_state();
    if (!(st.mask & MASK_ENABLED))
        return raw_syscall1(SYS_time, (long)tloc);

    long result;
    if (st.mask & MASK_FROZEN) {
        result = st.sec;
    } else {
        struct timespec ts;
        if (raw_syscall2(SYS_clock_gettime, CLOCK_REALTIME, (long)&ts))
            return raw_syscall1(SYS_time, (long)tloc);
        int64_t sec  = ts.tv_sec + st.sec;
        int64_t nsec = ts.tv_nsec + st.nsec;
        normalize(&sec, &nsec); /* only the carry into sec matters */
        result = sec;
    }
    if (tloc)
        *tloc = result;
    return result;
}

#endif /* __x86_64__ */
