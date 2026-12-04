"""Compare adopting completed work with replaying it from the same Linux checkpoint."""
import argparse
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import time

from verify import CLI, COUNTER, percentiles

# Advance a live process and compute a deterministic 4 MiB fixture digest.
WORK = ("echo 7 > request; cat reply > count; "
        "dd if=/dev/zero bs=65536 count=64 2>/dev/null | sha256sum > digest; "
        "test \"$(cat count)\" = 48")
OBSERVE = "echo 0 > request; cat reply; cat digest"


def run_comparison(store, guest, count):
    cli = [sys.executable, str(CLI), "--store", str(store)]

    def call(*args):
        start = time.perf_counter()
        proc = subprocess.run(cli + list(args), check=True, capture_output=True, text=True, timeout=75)
        return proc, round((time.perf_counter() - start) * 1000, 2)

    call("init", "--kernel", str(guest / "Image"), "--initrd", str(guest / "initrd.gz"))
    call("turn", "main", COUNTER)
    adoption, replay = [], []
    for i in range(count):
        call("fork", "main", "selected", "replayed")
        call("fork", "selected", "candidate")
        result, _ = call("turn", "--metrics", "candidate", WORK)
        receipt = json.loads(result.stderr)["receipt"]
        # Alternate ordering to avoid always measuring the second arm with the warmer cache.
        arms = [("adopt", "selected", "candidate", "--at", receipt), ("turn", "replayed", WORK)]
        for arm in arms if i % 2 == 0 else reversed(arms):
            _, elapsed = call(*arm)
            (adoption if arm[0] == "adopt" else replay).append(elapsed)
        selected, _ = call("turn", "selected", OBSERVE)
        replayed, _ = call("turn", "replayed", OBSERVE)
        if selected.stdout != replayed.stdout or not selected.stdout.startswith("48\n"):
            raise RuntimeError("selected and replayed application state disagree")
        call("drop", "candidate", "replayed", "selected")
        call("gc")
    return {"samples": count, "adopt_cli_ms": percentiles(adoption),
            "replay_cli_ms": percentiles(replay), "adopt_raw_ms": adoption, "replay_raw_ms": replay}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("guest", type=Path)
    parser.add_argument("--samples", type=int, default=20)
    args = parser.parse_args()
    if args.samples < 1:
        parser.error("--samples must be positive")
    with tempfile.TemporaryDirectory() as tmp:
        print(json.dumps(run_comparison(Path(tmp) / "store", args.guest.resolve(), args.samples)))
