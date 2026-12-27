import os,time,threading,select,asyncio,sys,signal,socket
def run(n,f):
    def g():
        f(); os.write(1,("WOKE "+n+"\n").encode())
    threading.Thread(target=g,daemon=True).start()
run("time.sleep(20h)",lambda:time.sleep(72000))
run("Event.wait(20h)",lambda:threading.Event().wait(72000))
run("select(20h)",lambda:select.select([],[],[],72000))
a,b=socket.socketpair(); a.settimeout(72000)
def rd():
    try: a.recv(1)
    except TimeoutError: pass
run("socket timeout(20h)",rd)
run("asyncio.sleep(20h)",lambda:asyncio.run(asyncio.sleep(72000)))
run("time.sleep(30h)",lambda:time.sleep(108000))
def short(): # keeps taking short sleeps
    while True:
        time.sleep(0.05); c[0]+=1
c=[0]; threading.Thread(target=short,daemon=True).start()
print("ready",flush=True); sys.stdin.readline()
n=c[0]; end=time.perf_counter_ns(); 
print("wall",time.strftime("%F %T",time.gmtime()),flush=True)
sys.stdin.readline(); print("short sleeps in 1s:",c[0]-n,flush=True)
t=threading.Thread(target=lambda:(time.sleep(0.1),print("new sleep(0.1) returned",flush=True)),daemon=True); t.start()
t=threading.Thread(target=lambda:(threading.Event().wait(0.1),print("new Event.wait(0.1) returned",flush=True)),daemon=True); t.start()
sys.stdin.readline()
