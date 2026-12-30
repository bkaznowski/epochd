#!/usr/bin/env python3
"""Runs the commands of one demo clip, and saves what they print and when.

Usage: record.py inject|kubernetes|scan|faketime

Every command is really run. See README.md for what each clip needs.
"""
import json
import os
import pty
import select
import subprocess
import sys
import tempfile
import time

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(os.path.dirname(HERE))
TIME = "2030-01-01T00:00:00Z"


def record(cmd, cwd, env, then=()):
    """Runs cmd in a terminal. Returns what it printed, as [seconds, text] pairs, and the
    commands run beside it: then lists them as (seconds, command), and None ends cmd.
    """
    main, sub = pty.openpty()
    p = subprocess.Popen(["bash", "-c", "exec " + cmd], cwd=cwd, env=env,
                         stdin=subprocess.DEVNULL, stdout=sub, stderr=sub)
    os.close(sub)
    start, events, side, todo = time.time(), [], [], list(then)

    def now():
        return round(time.time() - start, 3)

    while True:
        if todo and now() >= todo[0][0]:
            other = todo.pop(0)[1]
            if other is None:
                p.terminate()
                continue
            other = other.replace("PID", str(p.pid))
            if "ID" in other:  # the timeshift that the first command created
                other = other.replace("ID", side[0]["out"].split()[2])
            at = now()
            r = subprocess.run(["bash", "-c", other], cwd=cwd, env=env, text=True,
                               stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
            if r.returncode:
                p.terminate()
                sys.exit(f"{other}: {r.stdout}")
            side.append({"cmd": other, "at": at, "done": now(), "out": r.stdout})
        if select.select([main], [], [], 0.02)[0]:
            try:
                b = os.read(main, 65536)
            except OSError:  # the program has ended
                break
            events.append([now(), b.decode().replace("\r", "")])
    p.wait()
    return {"cmd": cmd, "events": events, "side": side}


def main():
    clip = sys.argv[1] if len(sys.argv) == 2 else sys.exit(__doc__)
    with tempfile.TemporaryDirectory() as tmp:
        subprocess.run(["go", "build", "-o", tmp + "/epochd", "./cmd/epochd"], cwd=ROOT, check=True)
        env = dict(os.environ, PATH=tmp + ":" + os.environ["PATH"], TERM="xterm-256color")
        if clip == "inject":
            steps = [record("python3 clock.py", HERE, env, [
                (4.6, f"epochd inject --pid=PID --time={TIME}"),
                (10.6, "epochd reset --pid=PID"),
                (14, None)])]
        elif clip == "kubernetes":
            steps = [record("kubectl logs -f -l app=shop --prefix --tail=1", HERE, env, [
                (5.2, f"epochd create --namespace=default --selector=app=shop --time={TIME}"),
                (8.6, "kubectl get pods"),
                (13.2, "epochd delete ID"),
                (17, None)])]
        elif clip == "scan":
            repo = tmp + "/example"
            subprocess.run(["git", "clone", "-q", "--depth=1",
                            "https://github.com/bkaznowski/epochd-action-example", repo], check=True)
            # Build first, so that the clip does not wait for the compiler.
            subprocess.run(["go", "test", "./near"], cwd=repo, check=True)
            steps = [record("epochd scan -- go test ./near", repo, env)]
        elif clip == "faketime":
            example = ROOT + "/pkg/faketime/examples/trial"
            subprocess.run(["go", "test", "."], cwd=example, check=True)
            steps = [record("grep -A 11 ^func trial_test.go", example, env),
                     record("go test -v -count=1", example, env)]
        else:
            sys.exit(__doc__)
    with open(f"{HERE}/recordings/{clip}.json", "w") as f:
        json.dump(steps, f, indent=1)
        f.write("\n")


main()
