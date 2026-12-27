"""Private Postgres: start waits of every kind, patch its processes, jump 25 hours, report."""
import os, subprocess, sys, tempfile, time

HERE = os.path.dirname(os.path.abspath(__file__))
B = os.environ.get("PGBIN", "/usr/lib/postgresql/16/bin") + "/"
os.environ["NOW"] = "1"  # start at today: a big first move of the date would end the long sleeps
port, runs = sys.argv[1], int(sys.argv[2])
tmp = tempfile.TemporaryDirectory(dir="/tmp")  # deleted at the end
D = tmp.name
subprocess.run(["chown", "postgres", D])
sh = lambda c, **k: subprocess.run(["su", "postgres", "-c", c], capture_output=True, text=True, cwd="/", **k)
if not os.path.exists(D + "/d/PG_VERSION"):
    sh(f"{B}initdb -D {D}/d -A trust")
psql = f"psql -h {D} -p {port} -XAt"

def bg(sql):
    p = subprocess.Popen(["su", "postgres", "-c", psql], stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    p.stdin.write(sql); p.stdin.flush()
    return p

def tree(pid):
    return [pid] + subprocess.run(["pgrep", "-P", pid], capture_output=True, text=True).stdout.split()

good = 0
for r in range(runs):
    open(D + "/log", "w").close(); os.chmod(D + "/log", 0o666)
    sh(f"{B}pg_ctl -D {D}/d -w -l {D}/log -o '-p {port} -k {D} -c listen_addresses= -c checkpoint_timeout=1h -c log_checkpoints=on -c autovacuum_naptime=2h' start")
    top = open(D + "/d/postmaster.pid").readline().strip()
    sh(psql + " -c 'drop table if exists t; create table t(i int); insert into t values(1)'")
    holder = bg("begin; lock t; select 1;\n")
    time.sleep(0.3)
    jobs = {
        "pg_sleep 20h": (bg("select 'slept', pg_sleep(72000);\n"), "slept"),
        "statement_timeout 20h": (bg("set statement_timeout='20h'; \nselect pg_sleep(720000);\n"), "statement timeout"),
        "lock_timeout 20h": (bg("set lock_timeout='20h';\nselect * from t;\n"), "lock timeout"),
        "idle_in_transaction 20h": (bg("set idle_in_transaction_session_timeout='20h';\nbegin;\nselect 1;\n"), None),
        "MUST STAY pg_sleep 200h": (bg("select pg_sleep(720000);\n"), None),
        "MUST STAY statement_timeout 30h": (bg("set statement_timeout='30h';\nselect pg_sleep(720000);\n"), None),
    }
    time.sleep(0.5)
    pids = tree(top)
    j = subprocess.Popen([HERE + "/../bin/libcjump"] + pids, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
    first = []
    while True:
        l = j.stdout.readline()
        if not l or l.startswith("READY"):
            break
        first.append(l.strip())
    time.sleep(0.2)
    j.stdin.write("25\n"); j.stdin.flush(); first.append(j.stdout.readline().strip())
    time.sleep(1.5)
    log = open(D + "/log").read()
    after = sh(psql + r" -c '\timing' -c 'select now()' -c 'select pg_sleep(0.2)' -c 'set statement_timeout=300' -c 'select pg_sleep(5)'", timeout=20)
    state = sh(psql + " -c \"select query from pg_stat_activity where state='active' and query like '%pg_sleep%' and pid<>pg_backend_pid()\"").stdout.split("\n")
    sh(f"{B}pg_ctl -D {D}/d -w -m immediate stop"); j.kill()
    res = {}
    for n, (p, want) in jobs.items():
        p.stdin.close(); out = p.stdout.read(); p.wait()
        if want: res[n] = want in out
    holder.stdin.close(); holder.wait()
    res["idle_in_transaction 20h"] = "idle-in-transaction timeout" in log
    res["hourly checkpoint"] = "checkpoint starting: time" in log
    res["long ones stayed asleep"] = len([q for q in state if q]) == 2
    res["new session: short sleep, short timeout"] = "Time: 20" in after.stdout and "statement timeout" in after.stderr
    res["no crash"] = not any(w in log for w in ("PANIC", "terminated by signal"))
    ok = all(res.values()); good += ok
    if runs == 1 or not ok:
        print("\n".join(first)); print("\n".join(f"  {'ok ' if v else 'NO '} {k}" for k, v in res.items()))
        if not ok: print(after.stdout, after.stderr, log[-900:], state)
print("postgres good runs:", good, "of", runs)
