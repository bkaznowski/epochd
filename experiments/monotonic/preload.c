/* EXPERIMENT: fake CLOCK_MONOTONIC with LD_PRELOAD; waits in slices so that a jump wakes them. */
#define _GNU_SOURCE
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <poll.h>
#include <pthread.h>
#include <semaphore.h>
#include <stdint.h>
#include <stdlib.h>
#include <sys/epoll.h>
#include <sys/mman.h>
#include <sys/select.h>
#include <sys/syscall.h>
#include <time.h>
#include <unistd.h>
static volatile int64_t *off;
#define SLICE 20000000LL
#define REAL(n) ({ static __typeof__(&n) f; if (!f) f = (__typeof__(&n))dlsym(RTLD_NEXT, #n); f; })
__attribute__((constructor)) static void init(void){ int fd=open(getenv("MONO"),O_RDWR); off=mmap(0,8,PROT_READ,MAP_SHARED,fd,0); close(fd); }
static int64_t rn(clockid_t c){ struct timespec t; syscall(SYS_clock_gettime,c,&t); return t.tv_sec*1000000000LL+t.tv_nsec; }
static int mono(clockid_t c){ return c==1||c==4||c==6||c==7; }
static int64_t o(void){ return off?*off:0; }
static int64_t fm(void){ return rn(1)+o(); }
static struct timespec ts(int64_t n){ if(n<0)n=0; return (struct timespec){n/1000000000,n%1000000000}; }
static int64_t ns(const struct timespec*t){ return t->tv_sec*1000000000LL+t->tv_nsec; }
int clock_gettime(clockid_t c, struct timespec*t){ if(syscall(SYS_clock_gettime,c,t))return -1; if(mono(c)||c==0)*t=ts(ns(t)+o()); return 0; }
int clock_nanosleep(clockid_t c,int fl,const struct timespec*r,struct timespec*rem){
  int64_t end = (fl&TIMER_ABSTIME)?ns(r):fm()+ns(r);
  for(;;){ int64_t l=end-fm(); if(l<=0)return 0; struct timespec s=ts(l<SLICE?l:SLICE);
    if(syscall(SYS_nanosleep,&s,0)&&errno==EINTR){ if(rem&&!(fl&TIMER_ABSTIME))*rem=ts(end-fm()); return EINTR; } } }
int nanosleep(const struct timespec*r,struct timespec*rem){ int e=clock_nanosleep(1,0,r,rem); if(e){errno=e;return -1;} return 0; }
int sem_clockwait(sem_t*s,clockid_t c,const struct timespec*abs){ if(!mono(c))return REAL(sem_clockwait)(s,c,abs);
  int64_t end=ns(abs); for(;;){ int64_t l=end-fm(); struct timespec d=ts(rn(1)+(l<SLICE?l:SLICE)); int r=REAL(sem_clockwait)(s,1,&d); if(!r||errno!=ETIMEDOUT)return r; if(fm()>=end){errno=ETIMEDOUT;return -1;} } }
int pthread_cond_clockwait(pthread_cond_t*k,pthread_mutex_t*m,clockid_t c,const struct timespec*abs){ if(!mono(c))return REAL(pthread_cond_clockwait)(k,m,c,abs);
  int64_t end=ns(abs),l=end-fm(); struct timespec d=ts(rn(1)+(l<SLICE?l:SLICE)); int r=REAL(pthread_cond_clockwait)(k,m,1,&d); return r==ETIMEDOUT&&fm()<end?0:r; }
#define LOOP(tms,call,zero) int64_t end=fm()+(tms); for(;;){ int64_t l=end-fm(); if(l<0)l=0; int64_t w=l<SLICE?l:SLICE; int r=call; if(r||fm()>=end)return r; zero; }
int epoll_wait(int e,struct epoll_event*v,int n,int t){ if(t<=0)return REAL(epoll_wait)(e,v,n,t); LOOP(t*1000000LL,REAL(epoll_wait)(e,v,n,(w+999999)/1000000),) }
int poll(struct pollfd*p,nfds_t n,int t){ if(t<=0)return REAL(poll)(p,n,t); LOOP(t*1000000LL,REAL(poll)(p,n,(w+999999)/1000000),) }
int select(int n,fd_set*a,fd_set*b,fd_set*c,struct timeval*t){ if(!t)return REAL(select)(n,a,b,c,t); fd_set A,B,C; if(a)A=*a; if(b)B=*b; if(c)C=*c; struct timeval v;
  LOOP(t->tv_sec*1000000000LL+t->tv_usec*1000LL,(v.tv_sec=0,v.tv_usec=(w+999)/1000,REAL(select)(n,a,b,c,&v)),if(a)*a=A; if(b)*b=B; if(c)*c=C) }
