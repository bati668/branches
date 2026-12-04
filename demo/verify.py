"""Exercise real VM state and measure logical forks separately from activated turns."""
import argparse
import fcntl
from concurrent.futures import ThreadPoolExecutor
import json
import math
from pathlib import Path
import subprocess
import sys
import tempfile
import time

CLI = Path(__file__).resolve().parents[1] / "branches.py"
COUNTER = """mkfifo request reply
(n=41; while :; do read delta < request; n=$((n+delta)); echo "$n" > reply; done) \
    </dev/null >/dev/null 2>&1 &
echo base > note"""
STEP = "echo {} > request; cat reply"


def check(condition, message):
    if not condition:
        raise RuntimeError(message)


def percentiles(values):
    ordered = sorted(values)
    return {f"p{p}": ordered[math.ceil(len(ordered) * p / 100) - 1] for p in (50, 95)}


def verify(store, guest, samples):
    def call(*args, status=0):
        result = subprocess.run([sys.executable, str(CLI), "--store", str(store), *args],
                                capture_output=True, text=True, timeout=70)
        check(result.returncode == status, f"{args[0]} returned {result.returncode}: {result.stderr}")
        return result

    def step(name, delta, expected):
        result = call("turn", "--metrics", name, STEP.format(delta))
        check(result.stdout.strip() == str(expected), f"unexpected counter in {name}")
        return json.loads(result.stderr)

    start = time.perf_counter()
    call("init", "--kernel", str(guest / "Image"), "--initrd", str(guest / "initrd.gz"),
         "--max-active", "2")
    bootstrap_ms = round((time.perf_counter() - start) * 1000, 2)
    call("turn", "main", COUNTER)
    images = set(store.glob("*.qcow2"))
    names = [f"child-{i}" for i in range(1000)]
    start = time.perf_counter()
    fork = json.loads(call("fork", "main", *names).stdout)
    fork_cli_ms = round((time.perf_counter() - start) * 1000, 2)
    check(images == set(store.glob("*.qcow2")), "dormant branches allocated disk images")
    call("fork", "main", "unused", "child-0", status=1)
    check(all(line.split("\t")[0] != "unused" for line in call("list").stdout.splitlines()),
          "failed batch fork was partially applied")

    # Both workers receive the same live FIFO reader and diverge from its memory state.
    with ThreadPoolExecutor(max_workers=2) as pool:
        left = pool.submit(step, names[0], 1, 42)
        right = pool.submit(step, names[1], 9, 50)
        left.result()
        right.result()
    step(names[0], 1, 43)
    step("main", 0, 41)
    call("turn", names[0], "echo left > note")
    check(call("turn", names[1], "cat note").stdout.strip() == "base", "sibling file changed")
    call("turn", names[1], "echo lost > note; exit 7", status=7)
    check(call("turn", names[1], "cat note").stdout.strip() == "base", "failed turn committed")

    # Competing writes must not silently overwrite each other.
    def competing():
        cmd = [sys.executable, str(CLI), "--store", str(store),
               "turn", names[2], "sleep 1; echo 1 > request; cat reply"]
        return subprocess.run(cmd, capture_output=True, text=True, timeout=70)

    with ThreadPoolExecutor(max_workers=2) as pool:
        results = [f.result() for f in [pool.submit(competing), pool.submit(competing)]]
    check(sorted(r.returncode for r in results) == [0, 1] and
          any("branch changed" in r.stderr for r in results), "concurrent head updates lost")
    step(names[2], 0, 42)

    # Hold both real slots, then independently create a sleeping branch.
    with ThreadPoolExecutor(max_workers=2) as pool:
        jobs = [pool.submit(call, "turn", n, "sleep 2") for n in names[:2]]
        deadline = time.monotonic() + 3
        while time.monotonic() < deadline:
            busy = 0
            for slot in (store / "locks").glob("slot-*"):
                with slot.open() as handle:
                    try:
                        fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
                    except BlockingIOError:
                        busy += 1
            if busy == 2:
                break
            time.sleep(0.02)
        check(busy == 2, "expected two active VM turns")
        check("slots are busy" in call("turn", names[2], "true", status=1).stderr,
              "active-worker limit was not enforced")
        call("fork", "main", "dormant")
        for job in jobs:
            job.result()

    # Simulate loss of the caller during execution; the previous checkpoint must survive.
    cmd = [sys.executable, str(CLI), "--store", str(store), "turn", names[0], "sleep 20"]
    proc = subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    try:
        time.sleep(0.65)
        check(proc.poll() is None, "interrupted turn exited before the crash test")
        proc.kill()
        proc.communicate(timeout=5)  # Supervisor and VM must also close their inherited pipes.
    finally:
        if proc.poll() is None:
            proc.kill()
        proc.wait()
    step(names[0], 0, 43)
    call("drop", names[0])
    check("unknown branch" in call("turn", names[0], "true", status=1).stderr, "drop failed")

    # Remove only obsolete generations, then restore through remaining branch heads.
    check(json.loads(call("gc").stdout)["deleted"] > 0, "obsolete images were not reclaimed")
    step("dormant", 0, 41)
    measured = [step(n, 1, 42) for n in names[3:3 + samples]]
    return {"bootstrap_cli_ms": bootstrap_ms, "dormant_branches_created": fork["forked"],
            "fork_batch_transaction_ms": fork["transaction_ms"], "fork_batch_cli_ms": fork_cli_ms,
            "new_images_at_fork": 0, "samples": samples,
            "guest_response_ms": percentiles([r["guest_response_ms"] for r in measured]),
            "turn_including_checkpoint_ms": percentiles([r["turn_total_ms"] for r in measured])}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("guest", type=Path)
    parser.add_argument("--samples", type=int, default=20)
    args = parser.parse_args()
    if not 1 <= args.samples <= 997:
        parser.error("--samples must be from 1 to 997")
    with tempfile.TemporaryDirectory() as tmp:
        print(json.dumps(verify(Path(tmp) / "state", args.guest.resolve(), args.samples), indent=2))


if __name__ == "__main__":
    main()
