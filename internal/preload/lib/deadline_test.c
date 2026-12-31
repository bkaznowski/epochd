/* internal/preload/lib/deadline_test.c
 *
 * Run under the preload library with the clock faked, by verify_deadlines.sh when the
 * library is built and by the Go tests of internal/preload:
 * every primitive below is given an absolute deadline 300 ms ahead on the FAKE
 * clock and must really time out after about 300 ms. Without translation the
 * kernel sees a deadline a day away (or a day ago) and the call would block for
 * a day or return at once. Real elapsed time is measured with CLOCK_MONOTONIC,
 * which the library does not touch.
 *
 * Programs also use deadlines that are no real time: a very early one for "at once"
 * and the largest time_t for "never". Those must keep their meaning on any clock.
 *
 * Usage: deadline_test        (all results on stdout; exit status 0 = all passed)
 */
#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <mqueue.h>
#include <poll.h>
#include <pthread.h>
#include <semaphore.h>
#include <signal.h>
#include <stdio.h>
#include <string.h>
#include <sys/time.h>
#include <sys/timerfd.h>
#include <threads.h>
#include <time.h>
#include <unistd.h>

static int failures;

static double mono(void)
{
    struct timespec t;
    clock_gettime(CLOCK_MONOTONIC, &t);
    return (double)t.tv_sec + (double)t.tv_nsec / 1e9;
}

/* now + 300ms on the given clock */
static struct timespec deadline(clockid_t clk)
{
    struct timespec t;
    clock_gettime(clk, &t);
    t.tv_nsec += 300000000L;
    if (t.tv_nsec >= 1000000000L) {
        t.tv_nsec -= 1000000000L;
        t.tv_sec++;
    }
    return t;
}

static void check(const char *name, double began, int ok, const char *detail)
{
    double took = mono() - began;
    int timely = took >= 0.20 && took <= 20.0; /* the wrong wait lasts a day or more */
    printf("%-34s %s  (%.2fs real%s%s)\n", name, ok && timely ? "ok  " : "FAIL", took,
           *detail ? ", " : "", detail);
    if (!(ok && timely))
        failures++;
}

/* A result that has nothing to do with how long the call took. */
static void expect(const char *name, int ok, const char *detail)
{
    printf("%-34s %s  (%s)\n", name, ok ? "ok  " : "FAIL", detail);
    if (!ok)
        failures++;
}

static pthread_mutex_t held_mutex = PTHREAD_MUTEX_INITIALIZER;
static pthread_rwlock_t held_rw = PTHREAD_RWLOCK_INITIALIZER;
static mtx_t held_mtx;
static sem_t holder_ready, holder_done, never;

/* Holds the locks until every test that waits for one is over. */
static void *holder(void *arg)
{
    (void)arg;
    pthread_mutex_lock(&held_mutex);
    pthread_rwlock_wrlock(&held_rw);
    mtx_lock(&held_mtx);
    sem_post(&holder_ready);
    sem_wait(&holder_done);
    mtx_unlock(&held_mtx);
    pthread_rwlock_unlock(&held_rw);
    pthread_mutex_unlock(&held_mutex);
    return NULL;
}

static void *post_never(void *arg)
{
    (void)arg;
    usleep(300000);
    sem_post(&never);
    return NULL;
}

/* timespec_get is the C11 name for the same clock. */
static void test_timespec_get(void)
{
    struct timespec before, got, after;
    clock_gettime(CLOCK_REALTIME, &before);
    int rc = timespec_get(&got, TIME_UTC);
    clock_gettime(CLOCK_REALTIME, &after);
    char why[96];
    snprintf(why, sizeof why, "rc=%d, read %ld, clock_gettime %ld", rc, (long)got.tv_sec, (long)before.tv_sec);
    expect("timespec_get", rc == TIME_UTC && got.tv_sec >= before.tv_sec && got.tv_sec <= after.tv_sec, why);
    expect("timespec_get (unknown base)", timespec_get(&got, 12345) == 0, "refused");
}

/* gettimeofday is clock_gettime cut down to microseconds, never ahead of or behind it.
 * A few misses are allowed, for a real clock that is stepped back during the test. */
static void test_gettimeofday(void)
{
    enum { N = 50000 };
    int bad = 0;
    char why[96];
    for (int i = 0; i < N; i++) {
        struct timespec a, b;
        struct timeval tv;
        clock_gettime(CLOCK_REALTIME, &a);
        gettimeofday(&tv, NULL);
        clock_gettime(CLOCK_REALTIME, &b);
        long long us = tv.tv_sec * 1000000LL + tv.tv_usec;
        if (us < a.tv_sec * 1000000LL + a.tv_nsec / 1000 || us > b.tv_sec * 1000000LL + b.tv_nsec / 1000)
            bad++;
    }
    snprintf(why, sizeof why, "%d of %d outside the clock_gettime calls around them", bad, N);
    expect("gettimeofday", bad <= N / 1000, why);

#ifdef __GLIBC__ /* musl leaves the time zone alone */
    struct timeval tv;
    struct timezone tz = {12345, 678};
    int rc = gettimeofday(&tv, &tz);
    snprintf(why, sizeof why, "rc=%d, %d,%d", rc, tz.tz_minuteswest, tz.tz_dsttime);
    expect("gettimeofday, time zone", rc == 0 && tz.tz_minuteswest != 12345 && tz.tz_dsttime != 678, why);
#endif
}

static void test_c11_waits(void)
{
    mtx_t m;
    cnd_t c;
    mtx_init(&m, mtx_plain);
    cnd_init(&c);
    mtx_lock(&m);
    double t0 = mono();
    struct timespec dl = deadline(CLOCK_REALTIME);
    int rc = cnd_timedwait(&c, &m, &dl);
    check("cnd_timedwait", t0, rc == thrd_timedout, "");
    mtx_unlock(&m);

    t0 = mono();
    dl = deadline(CLOCK_REALTIME);
    rc = mtx_timedlock(&held_mtx, &dl);
    check("mtx_timedlock", t0, rc == thrd_timedout, "");
}

static void test_message_queue(void)
{
    char name[64], msg[8] = "";
    snprintf(name, sizeof name, "/epochd-deadline-%d", (int)getpid());
    struct mq_attr attr = {.mq_maxmsg = 1, .mq_msgsize = sizeof msg};
    mqd_t q = mq_open(name, O_CREAT | O_EXCL | O_RDWR, 0600, &attr);
    if (q == (mqd_t)-1) {
        printf("%-34s skipped: %s\n", "mq_timedreceive, mq_timedsend", strerror(errno));
        return;
    }
    mq_unlink(name);

    double t0 = mono();
    struct timespec dl = deadline(CLOCK_REALTIME);
    int rc = mq_timedreceive(q, msg, sizeof msg, NULL, &dl) == -1 ? errno : 0;
    check("mq_timedreceive", t0, rc == ETIMEDOUT, "");

    mq_send(q, msg, sizeof msg, 0); /* now it is full */
    t0 = mono();
    dl = deadline(CLOCK_REALTIME);
    rc = mq_timedsend(q, msg, sizeof msg, 0, &dl) == -1 ? errno : 0;
    check("mq_timedsend", t0, rc == ETIMEDOUT, "");
    mq_close(q);
}

/* Several timers at once, of which only some are on the wall clock, and with ids that
 * are not zero beforehand: glibc on x86-64 has an older timer_create that writes only
 * half of the id, and gives numbers that the current functions misread. */
static void test_timers(void)
{
    enum { N = 200 };
    timer_t id[N];
    struct sigevent sev;
    struct itimerspec its, cur;
    char name[64], why[96];
    memset(id, 0xff, sizeof id);
    memset(&sev, 0, sizeof sev);
    sev.sigev_notify = SIGEV_NONE; /* the default would raise SIGALRM when it fires */
    /* All of them are created before the first is armed. */
    for (int i = 0; i < N; i++) {
        if (timer_create(i == 0 ? CLOCK_MONOTONIC : CLOCK_REALTIME, &sev, &id[i]) != 0) {
            expect("timer_create", 0, strerror(errno));
            return;
        }
    }
    int before = failures;
    for (int i = 0; i < N; i++) {
        clockid_t clk = i == 0 ? CLOCK_MONOTONIC : CLOCK_REALTIME;
        long want = 1000 * (i + 1);
        snprintf(name, sizeof name, "timer %d of %d", i + 1, N);
        memset(&its, 0, sizeof its);
        clock_gettime(clk, &its.it_value);
        its.it_value.tv_sec += want;
        int set = timer_settime(id[i], TIMER_ABSTIME, &its, NULL);
        memset(&cur, 0, sizeof cur);
        int get = timer_gettime(id[i], &cur);
        long left = (long)cur.it_value.tv_sec;
        snprintf(why, sizeof why, "settime %d, gettime %d, %lds left, want about %lds", set, get, left, want);
        if (!(set == 0 && get == 0 && left > want - 500 && left <= want)) {
            expect(name, 0, why);
            break;
        }
    }
    for (int i = 0; i < N; i++) {
        snprintf(name, sizeof name, "timer_delete %d of %d", i + 1, N);
        if (timer_delete(id[i]) != 0)
            expect(name, 0, strerror(errno));
    }
    snprintf(name, sizeof name, "%d timers", N);
    expect(name, failures == before, "");
}

/* One second after 1970: long past, so nothing may wait or call it an error. */
static void test_at_once(void)
{
    struct timespec past = {.tv_sec = 1};
    struct itimerspec its = {.it_value = past};
    char why[64];

    int rc = clock_nanosleep(CLOCK_REALTIME, TIMER_ABSTIME, &past, NULL);
    expect("clock_nanosleep, long past", rc == 0, strerror(rc));

    sem_t sem;
    sem_init(&sem, 0, 0);
    rc = sem_timedwait(&sem, &past) == -1 ? errno : 0;
    expect("sem_timedwait, long past", rc == ETIMEDOUT, strerror(rc));

    int tfd = timerfd_create(CLOCK_REALTIME, 0);
    rc = timerfd_settime(tfd, TFD_TIMER_ABSTIME, &its, NULL) == -1 ? errno : 0;
    struct pollfd p = {.fd = tfd, .events = POLLIN};
    int fired = poll(&p, 1, 20000);
    snprintf(why, sizeof why, "%s, fired %d", strerror(rc), fired);
    expect("timerfd_settime, long past", rc == 0 && fired == 1, why);
    close(tfd);
}

/* The largest time_t: must not be an error or a wait that ends at once. */
static void test_never(void)
{
    struct timespec max = {.tv_sec = LONG_MAX};
    struct itimerspec its = {.it_value = max}, cur;
    char why[64];

    pthread_t th;
    sem_init(&never, 0, 0);
    pthread_create(&th, NULL, post_never, NULL);
    int rc = sem_timedwait(&never, &max) == -1 ? errno : 0;
    expect("sem_timedwait, never", rc == 0, rc ? strerror(rc) : "blocked until it was posted");
    pthread_join(th, NULL);

    int tfd = timerfd_create(CLOCK_REALTIME, 0);
    rc = timerfd_settime(tfd, TFD_TIMER_ABSTIME, &its, NULL) == -1 ? errno : 0;
    memset(&cur, 0, sizeof cur);
    timerfd_gettime(tfd, &cur);
    snprintf(why, sizeof why, "%s, %lds left", strerror(rc), (long)cur.it_value.tv_sec);
    expect("timerfd_settime, never", rc == 0 && cur.it_value.tv_sec > 1000000000L, why);
    close(tfd);
}

int main(void)
{
    setvbuf(stdout, NULL, _IOLBF, 0);
    struct timespec fake;
    clock_gettime(CLOCK_REALTIME, &fake);
    printf("fake clock reads %ld\n", (long)fake.tv_sec);

    pthread_t th;
    mtx_init(&held_mtx, mtx_timed);
    sem_init(&holder_ready, 0, 0);
    sem_init(&holder_done, 0, 0);
    pthread_create(&th, NULL, holder, NULL);
    sem_wait(&holder_ready);

    double t0;
    struct timespec dl;

    sem_t sem;
    sem_init(&sem, 0, 0);
    t0 = mono();
    dl = deadline(CLOCK_REALTIME);
    int rc = sem_timedwait(&sem, &dl);
    check("sem_timedwait", t0, rc == -1 && errno == ETIMEDOUT, "");

    t0 = mono();
    dl = deadline(CLOCK_REALTIME);
    rc = pthread_mutex_timedlock(&held_mutex, &dl);
    check("pthread_mutex_timedlock", t0, rc == ETIMEDOUT, "");

    t0 = mono();
    dl = deadline(CLOCK_REALTIME);
    rc = pthread_rwlock_timedwrlock(&held_rw, &dl);
    check("pthread_rwlock_timedwrlock", t0, rc == ETIMEDOUT, "");

    t0 = mono();
    dl = deadline(CLOCK_REALTIME);
    rc = pthread_rwlock_timedrdlock(&held_rw, &dl);
    check("pthread_rwlock_timedrdlock", t0, rc == ETIMEDOUT, "");

    pthread_mutex_t m = PTHREAD_MUTEX_INITIALIZER;
    pthread_cond_t c = PTHREAD_COND_INITIALIZER;
    pthread_mutex_lock(&m);
    t0 = mono();
    dl = deadline(CLOCK_REALTIME);
    rc = pthread_cond_timedwait(&c, &m, &dl);
    check("pthread_cond_timedwait (realtime)", t0, rc == ETIMEDOUT, "");

    /* A condition variable on the monotonic clock takes a monotonic deadline,
     * which must not be translated as if it were a wall-clock time. */
    pthread_condattr_t ca;
    pthread_cond_t cm;
    pthread_condattr_init(&ca);
    pthread_condattr_setclock(&ca, CLOCK_MONOTONIC);
    pthread_cond_init(&cm, &ca);
    t0 = mono();
    dl = deadline(CLOCK_MONOTONIC);
    rc = pthread_cond_timedwait(&cm, &m, &dl);
    char why[64];
    snprintf(why, sizeof why, "left alone, rc=%d, deadline %ld, now %ld", rc, (long)dl.tv_sec, (long)mono());
    check("pthread_cond_timedwait (monotonic)", t0, rc == ETIMEDOUT, why);
    pthread_mutex_unlock(&m);

    t0 = mono();
    dl = deadline(CLOCK_REALTIME);
    rc = clock_nanosleep(CLOCK_REALTIME, TIMER_ABSTIME, &dl, NULL);
    check("clock_nanosleep(ABSTIME)", t0, rc == 0, "");

    /* and a monotonic absolute sleep is not touched */
    t0 = mono();
    dl = deadline(CLOCK_MONOTONIC);
    rc = clock_nanosleep(CLOCK_MONOTONIC, TIMER_ABSTIME, &dl, NULL);
    check("clock_nanosleep(MONOTONIC)", t0, rc == 0, "left alone");

    int tfd = timerfd_create(CLOCK_REALTIME, 0);
    struct itimerspec its;
    memset(&its, 0, sizeof its);
    t0 = mono();
    its.it_value = deadline(CLOCK_REALTIME);
    timerfd_settime(tfd, TFD_TIMER_ABSTIME, &its, NULL);
    struct pollfd p = {.fd = tfd, .events = POLLIN};
    rc = poll(&p, 1, 20000);
    check("timerfd_settime(ABSTIME)", t0, rc == 1, "");

    /* Disarming (zero value) with ABSTIME must stay a disarm. */
    memset(&its, 0, sizeof its);
    timerfd_settime(tfd, TFD_TIMER_ABSTIME, &its, NULL);
    struct itimerspec cur;
    timerfd_gettime(tfd, &cur);
    expect("timerfd disarm stays disarmed", cur.it_value.tv_sec == 0 && cur.it_value.tv_nsec == 0, "");

#ifdef __GLIBC__ /* musl has neither */
    t0 = mono();
    dl = deadline(CLOCK_REALTIME);
    rc = pthread_timedjoin_np(th, NULL, &dl);
    check("pthread_timedjoin_np", t0, rc == ETIMEDOUT, "");
#if __GLIBC_PREREQ(2, 31)
    t0 = mono();
    dl = deadline(CLOCK_REALTIME);
    rc = pthread_clockjoin_np(th, NULL, CLOCK_REALTIME, &dl);
    check("pthread_clockjoin_np", t0, rc == ETIMEDOUT, "");
#endif
#endif

    test_timespec_get();
    test_gettimeofday();
    test_c11_waits();
    test_message_queue();
    test_timers();
    test_at_once();
    test_never();

    sem_post(&holder_done);
    pthread_join(th, NULL);

    printf(failures ? "FAILED: %d\n" : "all passed\n", failures);
    return failures != 0;
}
