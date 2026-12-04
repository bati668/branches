# Branches

Fork a running Linux workspace, try several tool calls, and adopt the exact checkpoint that passed your test. The workspace includes live processes and their memory. A dormant branch is a SQLite row. A worker starts only when a branch receives a command.

Suppose a coding agent has started a test server and loaded a fixture into memory. Two candidate changes need the same starting point. Branches can fork that state, run each candidate in isolation, and let the parent continue with the selected server process still alive. If another user changes the parent or the reviewed candidate in the meantime, adoption fails.

[日本語の使い方](README.ja.md) · [Research and evidence](RESEARCH.md)

## Try it

You need Python 3.8+, QEMU with the ARM64 machine type `virt-9.1`, `qemu-img`, curl and bsdtar. On macOS, install QEMU with `brew install qemu`. On Debian trixie, install `qemu-system-arm qemu-utils libarchive-tools curl python3`. The demo builds an ARM64 Linux guest with BusyBox.

```sh
python3 demo/build_guest.py .guest
python3 branches.py init --kernel .guest/Image --initrd .guest/initrd.gz
python3 branches.py turn main 'echo original > answer'
python3 branches.py fork main candidate control

# Capture the generation produced by the successful test.
python3 branches.py turn --metrics candidate 'echo 42 > answer; test "$(cat answer)" = 42' 2> review.json
review=$(python3 -c 'import json; print(json.load(open("review.json"))["receipt"])')
python3 branches.py adopt main candidate --at "$review"

python3 branches.py turn main 'cat answer'       # 42
python3 branches.py turn control 'cat answer'    # original
```

Use the receipt emitted by the successful test. A later `head` lookup can identify a generation that nobody tested. A receipt identifies local state and conveys no access rights or certification of test coverage.

## Execution model

| Operation | Effect |
| --- | --- |
| `fork parent a b …` | Record the parent's identity, generation and checkpoint for each new name in one transaction. |
| `turn --metrics a 'command'` | Resume a private copy, run a shell, save a checkpoint and publish its receipt on success. An unsuccessful turn leaves the previous checkpoint available. |
| `adopt parent a --at RECEIPT` | Check the candidate and its fork point in one SQLite write transaction. Advance the parent's generation and point it at the reviewed checkpoint. Other branches keep their own heads. |
| `head a` / `list` | Inspect a generation receipt or list branch names and checkpoint files. |
| `drop a b` / `gc` | Discard names, then reclaim checkpoints no longer referenced by any branch. |

`--store PATH` precedes the subcommand and defaults to `.branches`. Initialize with `--max-active N` to bound simultaneous turns. An occupied execution pool returns a retryable capacity error. Existing stores migrate on first open. Their existing branches retain their data. To adopt a child of an existing branch, fork a fresh candidate so the store can record its origin.

## Verify a change

```sh
python3 formal/conformance.py          # lean on PATH, version pinned in lean-toolchain
python3 demo/verify.py .guest --samples 20
```

CI checks the Lean theorems, compares model decisions with the production SQLite update, and runs the Linux guest test. The guest test forks a running FIFO reader that holds a counter in its process memory, races two adoption requests, drops the candidates, collects unused images and reads the winning counter from the parent.

## Measured selection cost

After a candidate had already passed its test, adopting the checkpoint took 56 ms at p50. Re-running the same command from its fork point and saving the result took 461 ms at p50. Both measurements include CLI startup. The experiment used 20 paired trials on Apple Silicon with QEMU TCG and a 4 MiB hashing workload. [Method and p95](RESEARCH.md) · [Reproduce](demo/compare.py)

## Scope

Branches currently runs offline on one host using QEMU TCG. It is a prototype for trusted local experiments. The guest has no virtual NIC or shared host directory. A snapshot contains the parent's memory, including any secrets loaded before the fork. Hostile multi-tenant isolation, external side effects and distributed worker recovery require separate mechanisms. [QEMU security model](https://www.qemu.org/docs/master/system/security.html)

The project is MIT licensed. Linux, BusyBox and QEMU retain their own licenses.
