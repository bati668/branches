# Branches

Fork a running Linux workspace, try several tool calls, and adopt the exact checkpoint that passed your test. The workspace includes live processes and their memory. A dormant branch is a SQLite row. A worker starts only when a branch receives a command.

Suppose a coding agent has started a test server and loaded a fixture into memory. Two candidate changes need the same starting point. Branches can fork that state, run each candidate in isolation, and let the parent continue with the selected server process still alive. If another user changes the parent or the reviewed candidate in the meantime, adoption fails.

[日本語の使い方](README.ja.md) · [Research and evidence](RESEARCH.md)

## Try it

Build from the repository root with Go 1.24 or newer, CGO enabled, and a C compiler. The repository selects Go 1.26.8. The example runs on macOS or Linux and uses jq, QEMU with the ARM64 machine type `virt-9.1`, `qemu-img`, curl and bsdtar. On macOS, install QEMU with `brew install qemu jq`. On Debian trixie, install `qemu-system-arm qemu-utils libarchive-tools curl jq build-essential golang-go`. The demo builds an ARM64 Linux guest with BusyBox.

```sh
go build -o branches .
./branches guest .guest
./branches init --kernel .guest/Image --initrd .guest/initrd.gz
./branches turn main 'echo original > answer'
./branches fork main candidate control

# Capture the generation produced by the successful test.
./branches turn --metrics candidate 'echo 42 > answer; test "$(cat answer)" = 42' 2> review.json
review=$(jq -er .receipt review.json)
./branches adopt main candidate --at "$review"

./branches turn main 'cat answer'       # 42
./branches turn control 'cat answer'    # original
```

Use the receipt emitted by the successful test. A later `head` lookup can identify a generation that nobody tested. A receipt identifies local state and conveys no access rights or certification of test coverage.

## Race several edits against one test

A coding agent can try several fixes from the same running test server. Fork once to keep the parent available for review, then give `race` the candidate shell commands and a shared acceptance test.

```sh
./branches fork main proposed
./branches race --parallel 2 --test 'grep -qx 42 answer' proposed \
  'echo 41 > answer' 'echo 42 > answer' > winner.json
jq '{candidate, branch, receipt}' winner.json
./branches adopt main proposed --at "$(jq -er .receipt winner.json)"
```

Each candidate starts in a private VM at the same generation. The first candidate observed to exit zero on both the edit and the test reserves publication. The command cancels its peers, saves the winner, and joins the workers before returning its one-based candidate number and receipt. The test's own guest changes are included. If every candidate fails, the branch keeps its starting state. A concurrent change to the target prevents publication. Supply `--at RECEIPT` to bind the start to an earlier observation.

The default is two workers, bounded by the store's slot count. Choose `--parallel 1` to test in input order. Use `--wait 5s` to wait for a slot held by another caller. VM or admission errors stop an open race. With the Go SDK, `Client.Race(ctx, branch, at, test, parallel, edits...)` returns a `RaceResult` whose `Review` can go directly to `Adopt` or `Export`. A lost acknowledgement requires checking the branch head before retrying.

## Run on Linux with KVM

On a Linux x86_64 host with an accessible `/dev/kvm`, install `qemu-system-x86_64`, `qemu-img`, curl and bsdtar. Build the amd64 guest and initialize a separate store. The commands below use QEMU's `microvm` machine with one vCPU and 192 MiB of RAM.

```sh
./branches guest --arch amd64 .guest-amd64
./branches --store .branches-kvm init --backend amd64-kvm \
  --kernel .guest-amd64/Image --initrd .guest-amd64/initrd.gz
./branches --store .branches-kvm turn main 'uname -m'
./branches --store .branches-kvm info
```

Choose `amd64-tcg` at initialization to run this guest under software emulation. Each x86 store records its backend and QEMU version, including the package build string reported by QEMU. The CLI checks the running emulator's target, KVM status and version before loading a checkpoint. Keep that QEMU build available when upgrading a host. Existing ARM64 stores continue to use their versioned `virt-9.1` machine. [QEMU microvm machine](https://www.qemu.org/docs/master/system/i386/microvm.html)

## Use Branches from a Go app

After initializing a store, run the example repair client. It forks both candidates, runs each edit and its test in a private VM, and adopts the first passing generation. The example removes its candidate names after adoption. Pass `-export accepted.tar.gz` to also write the winning candidate's workspace to the host.

```sh
go run ./examples/review -bin ./branches -store .branches \
  -test 'test "$(cat answer)" = 42' 'echo 41 > answer' 'echo 42 > answer'
```

In your Go module, run `go get github.com/bati668/branches/client@main` and import `github.com/bati668/branches/client`. The client uses the Go standard library and runs the local CLI as a child process. An application can build with `CGO_ENABLED=0`. Install the Branches CLI and QEMU on the execution host.

```go
func apply(ctx context.Context, c client.Client, candidate string) error {
    if err := c.Fork(ctx, "main", candidate); err != nil {
        return err
    }
    reviewed, err := c.Review(ctx, candidate, func(vm *client.Session) error {
        if _, err := vm.Exec("printf 42 > answer"); err != nil {
            return err
        }
        _, err := vm.Trial(`test "$(cat answer)" = 42`)
        return err
    })
    if err != nil {
        return err
    }
    _, err = c.Adopt(ctx, "main", reviewed)
    return err
}
```

Use `client.Client{Binary: "./branches", Store: ".branches"}` for a local build. `Exec` keeps successful changes in the session. `Trial` runs a test and restores its baseline before returning output and a possible `*client.CommandError`. Returning that error vetoes the review. Handling a trial's guest error lets you try another input. An execution or restore error ends the session. You can JSON-encode `client.Review` for a later approval and pass it back to `Adopt`, which checks both generations again. If `errors.Is(err, client.ErrCommitUnconfirmed)` after a review, the client sent or attempted commit and did not receive a usable receipt. Inspect the branch before deciding whether to execute the changes again. [Runnable client](examples/review/main.go) · [Public API](client)

## Inspect, edit and test in one VM

Use `session` when the next tool call depends on the previous result. Each line on stdin is a JSON request. Each completed command emits one JSON line on stdout, so a client can read the result and decide what to send next. The VM shares files and live processes across calls. Each call starts a fresh shell in the guest's working directory.

```sh
./branches fork main trial
./branches session trial > trial.ndjson <<'JSON'
{"op":"exec","command":"printf 42 > answer"}
{"op":"exec","command":"cat answer"}
{"op":"exec","command":"test \"$(cat answer)\" = 42"}
{"op":"commit"}
JSON
review=$(jq -er 'select(.event == "committed").receipt' trial.ndjson)
./branches adopt main trial --at "$review"
```

The `cat` request returns `{"event":"result","status":0,"output_b64":"NDI="}`. Decode `output_b64` to get the combined stdout and stderr bytes. Only `committed` carries a durable receipt. A nonzero `exec` emits its result followed by `aborted` and exits with the command's status. Send `{"op":"abort"}` to discard voluntarily. Closing stdin before commit, malformed input, or a concurrent writer winning the commit leaves this session's changes unpublished. If the client disconnects after sending commit, the acknowledgement can be lost even when the write succeeds.

The first `exec` or `trial` acquires one execution slot and keeps it between results. Commit or abort before a long model or human wait to release that slot. The global `--timeout SECONDS` bounds protocol waits and VM I/O (default 60 seconds). A dormant branch keeps its checkpoint without holding a worker.

### Run independent tests against a prepared workspace

A test can modify a fixture or a long-running test server. Use `trial` to return its output and status, then run another test from the same saved guest state. This example commits the prepared file after two tests.

```sh
./branches fork main checks
./branches session checks <<'JSON'
{"op":"exec","command":"echo prepared > fixture"}
{"op":"trial","command":"rm fixture; exit 7"}
{"op":"trial","command":"cat fixture"}
{"op":"commit"}
JSON
```

The first trial reports status 7. The second returns `prepared\n`. Trials start from the entry checkpoint until an `exec` makes changes. The first trial after that edit captures a new baseline, and the VM pauses at that baseline between trials. A trial-only session can return any number of results and finish with `abort`. A commit requires a successful `exec`. Separate branches support concurrent candidates. [Benchmark and verification](RESEARCH.md#2026-12-04--independent-trials-in-one-worker)

In Go, use `c.Evaluate(ctx, name, func(s *client.Session) error { ... })` to return results and discard the whole workspace when the callback finishes. An `s.Exec` can prepare a shared fixture for multiple `s.Trial` calls. Use `c.Review` when you want a generation receipt for the prepared edit.

## Try a fix from your own checkout

Use `init --workspace-tar` to put a committed checkout in the first checkpoint. A fresh worker can then fork the prepared tree, tools and test fixtures. The init command verifies the expanded files inside the guest before it publishes the store.

```sh
project=/path/to/project
scratch=$(mktemp -d)
git -C "$project" archive --format=tar.gz HEAD > "$scratch/workspace.tar.gz"
./branches --store "$scratch/store" init --kernel .guest/Image --initrd .guest/initrd.gz \
  --workspace-tar "$scratch/workspace.tar.gz"
./branches --store "$scratch/store" fork main fix-a fix-b
```

For a Go package with tests at the root of a clean checkout, add a statically linked Linux test binary to the archive. Run this example from the Branches checkout with the default ARM64 guest. Choose `GOARCH=amd64` for an amd64 guest.

```sh
(cd "$project" && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go test -c -o "$scratch/project.test" .)
git -C "$project" archive --format=tar --add-file="$scratch/project.test" HEAD > "$scratch/tests.tar"
./branches --store "$scratch/tests" init --kernel .guest/Image --initrd .guest/initrd.gz \
  --workspace-tar "$scratch/tests.tar"
./branches --store "$scratch/tests" session main <<'JSON'
{"op":"trial","command":"./project.test"}
{"op":"abort"}
JSON
```

The binary tests the code compiled on the host. Edits to guest source require another build. Tests that invoke `go`, a compiler or an external service need those dependencies in the execution environment. Local credentials and untracked files enter the archive only if explicitly added or already tracked. Git applies its archive attributes. [Git archive](https://git-scm.com/docs/git-archive)

`--workspace-tar FILE` and `--workspace-tar -` accept tar or gzip-compressed tar. Regular files retain their executable flag, directories are created as needed and symbolic links retain their target text. Hard links and special files are unsupported. The base guest must provide an empty `/work`, a POSIX shell and the BusyBox utilities used for verification. The expanded workspace, guest OS and programs share the RAM set by `init --memory-mib` (default 192 MiB). For an already initialized branch, `turn --stdin` accepts up to 8 MiB per call. [Measured import and real Go tests](RESEARCH.md#2026-12-04--booting-with-a-verified-project-workspace)

## Compile Go source inside a branch

A coding agent can start each candidate with a populated Go build cache. This example builds the complete root package of xxhash, including its test that invokes the compiler again. Run it from the Branches checkout.

```sh
scratch=$(mktemp -d)
git clone --depth 1 --branch v2.3.0 https://github.com/cespare/xxhash.git "$scratch/xxhash"
git -C "$scratch/xxhash" archive --output="$scratch/xxhash.tar" 998dce232f17418a7a5721ecf87ca714025a3243
./branches guest --go --cache "$scratch/assets" "$scratch/go-guest"
./branches --store "$scratch/go-store" init --memory-mib 1024 --export-transport virtio \
  --kernel "$scratch/go-guest/Image" --initrd "$scratch/go-guest/initrd.gz" \
  --workspace-tar "$scratch/xxhash.tar"
./branches --store "$scratch/go-store" --timeout 540 turn main 'go test -count=1 .'
./branches --store "$scratch/go-store" fork main candidate
```

On Linux x86 KVM, add `--arch amd64` to `guest` and `--backend amd64-kvm` to `init`. The Go guest includes the SHA-256-pinned Linux Go 1.26.11 distribution and uses `CGO_ENABLED=0`, `GOPROXY=off` and `GOTOOLCHAIN=local`. Include vendored dependencies in the checkout if the project needs them. Size RAM for the unpacked SDK, source, build cache and compiler working set. The store records the RAM size and checks it against QEMU before restoring a VM. The integration test adds a seeded hash API, rejects the implementation that ignores its seed and adopts the version that passes both the new test and the upstream suite. [Executable example](compiler_test.go) · [Official Go releases](https://go.dev/dl/)

## Export reviewed files

After a successful review, export the candidate's `/work` tree with the receipt returned by that review. The following commands continue the quickstart. The CLI prints the compressed byte count, SHA-256 and receipt. Use the receipt returned by `adopt` if exporting the parent instead.

```sh
./branches export candidate --at "$review" accepted.tar.gz
tar -tzf accepted.tar.gz
```

In Go, call `c.Export(ctx, reviewed, "accepted.tar.gz")`. A stale receipt fails at worker selection. Once selected, the private copy lets an in-flight export finish from that generation even if the named branch moves. The guest streams the archive to a temporary file on the host. The CLI verifies the digest before publishing the destination and preserves existing files. The export leaves the branch head unchanged. For larger exports, set the global `--timeout` in seconds before `export`. [Measured transfer times](RESEARCH.md#2026-12-04--taking-reviewed-source-back-to-the-host)

The archive contains the workspace files and symlink targets. Linux processes, memory and files elsewhere in the guest remain in the VM checkpoint. Because the private VM resumes to run tar, quiesce workspace writers before committing if you need a consistent multi-file build artifact. [Go source review and host rebuild](compiler_test.go)

For bulk artifacts, create a store with `init --export-transport virtio`. This adds a named virtio port to the VM. The CLI attaches a private Unix socket during export and sends the compressed archive as binary data. Ordinary workers use a null endpoint. ARM64 uses a PCI controller and x86 microVMs use MMIO. The supplied Linux guests support both configurations. Initialization checks the guest driver before publishing the store. Existing stores keep their console device. `branches info` reports the configured route. Use `export --via console` to select the console on a virtio-enabled store, or `--via virtio` to require the bulk device. A virtio-enabled store needs a CLI that reads store format 4. [Paired export measurements](RESEARCH.md#2026-12-04--moving-reviewed-artifacts-over-virtio)

## Execution model


| Operation | Effect |
| --- | --- |
| `fork parent a b …` | Record the parent's identity, generation and checkpoint for each new name in one transaction. |
| `turn --metrics a 'command'` | Resume a private copy, run a shell, save a checkpoint and publish its receipt on success. An unsuccessful turn leaves the previous checkpoint available. |
| `session a` | Resume once, return each command's result immediately, then publish a single checkpoint on explicit commit. |
| `adopt parent a --at RECEIPT` | Check the candidate and its fork point in one SQLite write transaction. Advance the parent's generation and point it at the reviewed checkpoint. Other branches keep their own heads. |
| `head a` / `list` | Inspect a generation receipt or list branch names and checkpoint files. |
| `drop a b` / `gc` | Discard names, then reclaim checkpoints no longer referenced by any branch. |

`--store PATH` precedes the subcommand and defaults to `.branches`. Initialize with `--max-active N` to bound simultaneous VMs. When all workers are busy, the default is to return a capacity error immediately. Add `--wait` to a turn or session to keep the request in its CLI process until a worker becomes available.

```sh
./branches turn --wait 2s candidate 'cat answer'
./branches session --wait 500ms candidate
```

A pending request holds no VM or checkpoint copy. It records the branch generation when it requests a worker (on the first `exec` or `trial` for a session). If a writer advances that generation or the branch name is recycled before execution, the request fails. The wait ends at the earlier of its budget and the VM deadline. Competing callers poll the host's locks independently, so arrival order can differ from execution order.

Existing stores migrate on first open. Their existing branches retain their data. To adopt a child of an existing branch, fork a fresh candidate so the store can record its origin.

## Verify a change

```sh
BRANCHES_LEAN=1 go test -count=1 -v -run Conformance ./...  # lean on PATH, version pinned in lean-toolchain
BRANCHES_GUEST=.guest go test -count=1 -v -run 'Test(VMLifecycle|InteractiveSession|SessionAdmission|WaitForWorker)' .
```

CI checks the Lean theorems, compares model decisions with the production SQLite update, and runs the Linux guest test. The guest test forks a running FIFO reader that holds a counter in its process memory, races two adoption requests, drops the candidates, collects unused images and reads the winning counter from the parent.

## Measured latency

Two AMD x86 Linux CI runs each compared ten pairs of short calls to a restored process using the same guest. KVM returned the result sooner in both runs. Median guest response fell from 427 to 173 ms in the first and from 675 to 549 ms in the second. Including checkpoint publication and CLI exit, median time fell from 490 to 293 ms in the first run and rose from 1,149 to 1,213 ms in the second. [Measurements and p95](RESEARCH.md#2026-12-04--hardware-backed-x86-checkpoints)

With four branches sharing two workers, the time between tool calls changed which policy finished the batch first. At 250 ms between calls, keeping the VM in a session took 2.60 s at p50 and checkpointing each call took 3.91 s. At 750 ms, releasing the worker after each call finished in 4.89 s and keeping it took 5.63 s. [Contention experiment](RESEARCH.md#2026-12-04--four-branches-sharing-two-workers)

Four short tool calls on one branch took **383.59 ms at p50** with one session commit and **1,199.53 ms** with a durable checkpoint after every call. Subsequent results in the open session arrived in 24.89 ms at p50 and 27.31 ms at p95. The first result, including CLI launch and VM restore, took 228.10 ms at p50. Both paths restored the same final process counter. [Method and tradeoff](RESEARCH.md) · [Reproduce](session_test.go)

On Apple Silicon with QEMU TCG, the Go CLI adopted a reviewed checkpoint in **7.29 ms at p50** (7.71 ms at p95). Replaying the same 4 MiB hashing command and saving its state took 386.49 ms at p50 (428.56 ms at p95). The 20 paired samples include CLI startup and exclude candidate preparation. [Method](RESEARCH.md) · [Reproduce](integration_test.go)

## Scope

Branches runs offline on one host using QEMU with TCG or Linux KVM. It is a prototype for trusted local experiments. The guest has no virtual NIC or shared host directory. A snapshot contains the parent's memory, including any secrets loaded before the fork. Hostile multi-tenant isolation, external side effects and distributed worker recovery require separate mechanisms. [QEMU security model](https://www.qemu.org/docs/master/system/security.html)

The project is MIT licensed. Linux, BusyBox, QEMU and the optional Go distribution retain their own licenses.
