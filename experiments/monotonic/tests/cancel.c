/* Checks that pthread_cancel still works inside a patched wait. */
#include <pthread.h>
#include <stdio.h>
#include <time.h>
#include <unistd.h>
#include <poll.h>
#include <semaphore.h>
static int cleaned; static void cl(void*x){ __sync_fetch_and_add(&cleaned,1); }
static sem_t sem; static pthread_mutex_t m=PTHREAD_MUTEX_INITIALIZER; static pthread_cond_t c=PTHREAD_COND_INITIALIZER;
static void*f(void*k){ pthread_cleanup_push(cl,0); struct timespec t; clock_gettime(CLOCK_MONOTONIC,&t); t.tv_sec+=100;
 switch((long)k){ case 0: sleep(100); break; case 1: poll(0,0,100000); break; case 2: sem_clockwait(&sem,CLOCK_MONOTONIC,&t); break;
 case 3: pthread_mutex_lock(&m); pthread_cleanup_push((void(*)(void*))pthread_mutex_unlock,&m); pthread_cond_clockwait(&c,&m,CLOCK_MONOTONIC,&t); pthread_cleanup_pop(1); }
 pthread_cleanup_pop(0); return 0; }
int main(){ sem_init(&sem,0,0); const char*n[]={"sleep","poll","sem","cond"}; for(long i=0;i<4;i++){ pthread_t t; pthread_create(&t,0,f,(void*)i); usleep(100000); pthread_cancel(t); void*r; struct timespec e; clock_gettime(CLOCK_REALTIME,&e); e.tv_sec+=2; int x=pthread_timedjoin_np(t,&r,&e); printf("cancel in %s: %s\n",n[i],x?"HANGS":r==PTHREAD_CANCELED?"ok":"not cancelled"); fflush(stdout);} printf("cleanups %d\n",cleaned); }
