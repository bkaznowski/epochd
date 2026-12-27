/* EXPERIMENT: libc's timed waits against a fake monotonic clock. amd64. */
#include <stdint.h>
typedef struct { int64_t s, n; } TS;
__attribute__((section(".state"), used, visibility("hidden"))) volatile struct { int64_t off_sec; int64_t scratch[8]; } g = {0};
#define SLICE 20000000LL
#define NS 1000000000LL
static inline __attribute__((always_inline)) long sc(long n,long a,long b,long c,long d,long e,long f){
  long r; register long r10 __asm__("r10")=d, r8 __asm__("r8")=e, r9 __asm__("r9")=f;
  __asm__ volatile("syscall":"=a"(r):"0"(n),"D"(a),"S"(b),"d"(c),"r"(r10),"r"(r8),"r"(r9):"rcx","r11","memory"); return r; }
#define I static inline __attribute__((always_inline))
I int64_t ns(const TS*t){ return t->s*NS+t->n; }
I TS ts(int64_t v){ if(v<0)v=0; TS t; t.s=(uint64_t)v/NS; t.n=(uint64_t)v%NS; return t; }
I int64_t real(long c){ TS t; sc(228,c,(long)&t,0,0,0,0); return ns(&t); }
I int64_t fake(long c){ return real(c)+g.off_sec*NS; }
I int64_t cut(int64_t l){ return l<0?0:l<SLICE?l:SLICE; }
__attribute__((section(".text.wait"), used))
long wait_c(long a,long b,long c,long d,long e,long f,long nr){
  if((nr==230 && (a==1||a==7||(a==0&&!(b&1)))) || nr==35){
    const TS*req=(TS*)(nr==35?a:c); TS*rem=(TS*)(nr==35?b:d); int abs=nr==230&&(b&1); long clk=nr==35||a==0?1:a;
    if(req->n<0||req->n>=NS||req->s<0) return sc(nr,a,b,c,d,e,f);
    if(req->s>(1LL<<33)) return sc(nr,a,b,c,d,e,f);
    int64_t end=abs?ns(req):fake(clk)+ns(req);
    for(;;){ int64_t l=end-fake(clk); if(l<=0)return 0; TS t=ts(cut(l)); long r=sc(35,(long)&t,0,0,0,0,0);
      if(r){ if(r==-4&&rem&&!abs)*rem=ts(end-fake(clk)); return r; } } }
  if(nr==202 && d && ((b&0x7f)==0 || ((b&0x7f)==9 && !(b&256)))){
    const TS*t0=(TS*)d; if(t0->s>(1LL<<33)||t0->s<0) return sc(nr,a,b,c,d,e,f);
    int64_t end=(b&0x7f)==9?ns(t0):fake(1)+ns(t0); long op=(b&~0x7fL)|9; long bits=(b&0x7f)==9?f:0xffffffff;
    for(;;){ TS t=ts(real(1)+cut(end-fake(1))); long r=sc(202,a,op,c,(long)&t,e,bits); if(r!=-110||fake(1)>=end) return r; } }
  if(nr==232||nr==281||nr==7){
    int ms=(int)(nr==7?c:d); if(ms<=0) return sc(nr,a,b,c,d,e,f); int64_t end=fake(1)+ms*1000000LL;
    for(;;){ long w=(cut(end-fake(1))+999999)/1000000; long r=nr==7?sc(nr,a,b,w,d,e,f):sc(nr,a,b,c,w,e,f); if(r||fake(1)>=end) return r; } }
  if(nr==271 && c){ TS*t0=(TS*)c; if(t0->s>(1LL<<33)||t0->s<0) return sc(nr,a,b,c,d,e,f); int64_t end=fake(1)+ns(t0);
    for(;;){ TS t=ts(cut(end-fake(1))); long r=sc(nr,a,b,(long)&t,d,e,f); if(r||fake(1)>=end) return r; } }
  if(nr==270 && e){ TS*t0=(TS*)e; if(a<0||a>1024||t0->s>(1LL<<33)||t0->s<0) return sc(nr,a,b,c,d,e,f);
    int64_t end=fake(1)+ns(t0); int w=(a+63)/64; uint64_t sv[3][16]; uint64_t*p[3]={(void*)b,(void*)c,(void*)d};
    for(int i=0;i<3;i++) if(p[i]) for(int j=0;j<w;j++) ((volatile uint64_t*)sv[i])[j]=p[i][j];
    for(;;){ TS t=ts(cut(end-fake(1))); long r=sc(nr,a,b,c,d,(long)&t,f); int64_t l=end-fake(1);
      if(r||l<=0){ *t0=ts(l); return r; }
      for(int i=0;i<3;i++) if(p[i]) for(int j=0;j<w;j++) ((volatile uint64_t*)p[i])[j]=sv[i][j]; } }
  return sc(nr,a,b,c,d,e,f);
}
/* Called by a detour with the system call's registers. Keeps all but rax, rcx, r11. */
__asm__(".section .text.entry,\"ax\"\n.globl entry\nentry:\n"
 "push %rbp\n mov %rsp,%rbp\n push %rdi\n push %rsi\n push %rdx\n push %r10\n push %r8\n push %r9\n"
 "and $-16,%rsp\n sub $8,%rsp\n push %rax\n mov %r10,%rcx\n call wait_c\n"
 "mov -8(%rbp),%rdi\n mov -16(%rbp),%rsi\n mov -24(%rbp),%rdx\n mov -32(%rbp),%r10\n mov -40(%rbp),%r8\n mov -48(%rbp),%r9\n"
 "mov %rbp,%rsp\n pop %rbp\n ret\n");
