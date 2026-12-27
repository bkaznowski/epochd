"""Start the sleeping Python program, patch its libc, jump the clock, and show what it says."""
import os, subprocess, sys, time

HERE = os.path.dirname(os.path.abspath(__file__))
runs = int(sys.argv[1]) if len(sys.argv) > 1 else 1
want = {"time.sleep(20h)", "Event.wait(20h)", "select(20h)", "socket timeout(20h)", "asyncio.sleep(20h)"}
good = 0
for r in range(runs):
    p = subprocess.Popen(["python3", HERE + "/sleeper.py"], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
    time.sleep(0.4)
    j = subprocess.Popen([HERE + "/../bin/libcjump", str(p.pid)], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
    first = []
    while True:
        l = j.stdout.readline()
        if not l or l.startswith("READY"):
            break
        first.append(l.strip())
    time.sleep(0.1)
    j.stdin.write("25\n"); j.stdin.flush()
    first.append(j.stdout.readline().strip())
    time.sleep(0.4)
    p.stdin.write("\n"); p.stdin.flush(); time.sleep(1)
    p.stdin.write("\n"); p.stdin.flush(); time.sleep(0.4)
    alive = p.poll() is None
    p.kill(); j.kill()
    out = p.stdout.read().split("\n")
    woke = {l[5:] for l in out if l.startswith("WOKE")}
    ok = alive and woke == want and "new sleep(0.1) returned" in out and "new Event.wait(0.1) returned" in out
    good += ok
    if runs == 1 or not ok:
        print("\n".join(first + out), "alive:", alive, "missing:", want - woke)
print("good runs:", good, "of", runs)
