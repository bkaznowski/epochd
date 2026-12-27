"""Lists the waiting system calls in a library, and whether they can be patched."""
import subprocess,sys,re,collections
N={230:'clock_nanosleep',202:'futex',232:'epoll_wait',281:'epoll_pwait',441:'epoll_pwait2',7:'poll',271:'ppoll',23:'select',270:'pselect6',35:'nanosleep',38:'setitimer',128:'rt_sigtimedwait'}
for lib in sys.argv[1:]:
    d=subprocess.run(['objdump','-d','--no-show-raw-insn',lib],capture_output=True,text=True).stdout.split('\n')
    ins=[];tg=set()
    for l in d:
        m=re.match(r'\s*([0-9a-f]+):\s+(.*)',l)
        if m:
            ins.append((int(m[1],16),m[2])); t=re.match(r'j\w+\s+([0-9a-f]+)',m[2]); 
            if t: tg.add(int(t[1],16))
    adj=collections.Counter();far=collections.Counter();bad=0
    for i,(a,x) in enumerate(ins):
        if x.strip()!='syscall': continue
        for k in range(1,14):
            m=re.match(r'mov\s+\$0x([0-9a-f]+),%eax',ins[i-k][1])
            if m:
                n=int(m[1],16)
                if n in N:
                    (adj if k==1 else far)[N[n]]+=1
                    if a in tg: bad+=1
                break
    print(lib.split('/')[-1],'adjacent',dict(adj),'| not adjacent',dict(far),'| jumped into',bad)
