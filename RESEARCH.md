# Research log

## 2026-12-04 · Publishing the first passing edit from a shared checkpoint

**Question.** When an agent has several candidate fixes and a runnable acceptance test, can it try those fixes concurrently, return the first passing checkpoint and release the other VMs before the caller continues? Restore and parallel evaluation are established operations. Modal documents independent sandboxes from a snapshot and Anthropic describes parallel attempts in agent workflows. This experiment measures a local operation that combines selection, conditional publication and cancellation. [Modal snapshots](https://modal.com/docs/guide/sandbox-snapshots) · [Building effective agents](https://www.anthropic.com/research/building-effective-agents)

**Method.** A one-vCPU, 192 MiB guest starts from a checkpoint containing a live counter. Two candidate edits write different values. One sleeps for one second and fails the shared test, the other passes. Three pairs alternate the order of one-worker and two-worker runs. Timing spans CLI launch through durable commit and worker cleanup. A separate test blocks one guest for 60 seconds, checks the winning counter and file, and counts the remaining images and leases. A cold boot, model inference and network calls are outside these measurements.

On an Apple M1 Max with QEMU 9.1.2 ARM64 TCG, the three-pair medians were 1.676 s with one worker and 0.391 s with two. The batch with a 60-second losing candidate returned in 0.415 s. The one-second delay is an experimental control. Independent workloads can have different speedups and use up to twice the active guest memory with two workers.

On an Ubuntu 24.04 Intel Xeon 6975P-C runner with x86 KVM, the three-pair medians were 1.484 s sequentially and 0.484 s with two workers. With the 60-second losing edit the call returned in 0.958 s. A second workload restored a warmed, 1 GiB Go compiler checkpoint at xxhash v2.3.0. Two candidate implementations of a seeded hash were compiled against the same upstream suite and known-answer test. Both modes selected candidate 2. One observation per mode took 11.12 s sequentially and 9.78 s in parallel, in that order. The real workload showed a smaller improvement than the controlled delay. These samples do not establish a general speedup for compilation. [KVM measurements](https://github.com/bati668/branches/actions/runs/47295822850/job/144915021848) · [Pinned xxhash experiment](compiler_test.go)

**Assurance.** Lean proves that an arbitrary sequence of outcomes grants publication authority at most once and that a winner remains selected after any later events. The Go gate is compared against all 256 four-event traces over rejection, two possible winners and an infrastructure failure. VM tests exercise all-rejected rollback, cancellation, branch replacement and conditional adoption of live process state. These checks assume a working QEMU, filesystem and SQLite. [Lean model](formal/Race.lean) · [Go and VM tests](race_test.go)

## 2026-12-04 · Moving reviewed artifacts over virtio

**Question.** The previous KVM run took 23.22 s to export a 1.1 MB archive over the ISA console. Can a second device reduce end-to-end publication time while retaining the same receipt, archive bytes and integrity checks?

**Probe.** On an Apple M1 Max with QEMU 9.1.2 x86 TCG, exporting a 262,417-byte archive took 1.006 s at 9,600 baud and 1.010 s at 115,200 baud in one observation per setting. The supplied x86 Linux guest discovered the additional virtio port on MMIO. The ARM guest discovered it on PCI. Port numbers differed, so the runtime resolves the name through sysfs at initialization and export. QEMU's x86 microVM hardware layout is fixed at boot. [QEMU microVM devices and limits](https://www.qemu.org/docs/master/system/i386/microvm.html) · [ARM virt machine](https://www.qemu.org/docs/master/system/arm/virt.html)

**Design.** Opt in at store creation to checkpoint a machine with one additional virtio-serial port. Ordinary workers attach a null backend. On export the supervisor passes QEMU a private Unix socket descriptor. The guest streams compressed bytes through the named port while returning SHA-256 over the existing command channel. The host drains the socket concurrently, waits for QEMU to exit and the last peer descriptor to close, and checks the complete stream before file publication. No host directory is mounted. Schema 4 identifies the machine with the extra device. The CLI at `41933ec` refused that format, and both CLI revisions restored a console-only x86 store and read the same file digest. [Device configuration](vm.go) · [Transfer and verification](export.go)

**Method.** A 192 MiB, one-vCPU guest holds 17 × 65,536 bytes of high-entropy data in a single regular file. Three pairs alternate route order. Each export uses the same generation receipt on the same virtio-enabled store. One arm forces the console, the other selects the configured port. The timer includes CLI launch, private checkpoint copy, VM restore, compression, transfer, digest checks, file synchronization and publication. Every archive is byte-identical across the six calls. Each payload is checked independently against its guest digest outside the timer. An additional single export uses 129 × 65,536 source bytes. [Paired workload](virtio_export_test.go)

On the Apple host, ARM64 TCG medians were 3.03 s for the console and 0.69 s for virtio. The x86 TCG medians were 3.07 s and 0.80 s. The larger virtio exports took 2.42 s on ARM and 2.06 s on x86. The two architecture runs overlapped on the host. These timings describe the tested workloads on that machine.

On an Ubuntu 24.04 Intel Xeon 6975P-C runner using QEMU 8.2.2 KVM, the same three pairs produced a 1,114,511-byte archive. Console publication took 28.212 s at the median and virtio took 0.249 s. The single 8,455,661-byte virtio export took 0.629 s. In the separate 1 GiB compiler workload, exporting the accepted xxhash sources took 3.81 s and a fresh host directory passed the upstream root suite and the added regression. These results include VM restore and durability costs. The latter workload involves a different checkpoint and payload. [Recorded KVM job](https://github.com/bati668/branches/actions/runs/47292894820/job/144905315828)

**Assurance.** Lean proves that virtio selection requires an available device and that a legacy store selects the console automatically. Go checks all eight route decisions. Transfer tests reject truncated, extended, empty or unacknowledged streams and a guest failure after data has been written. The real-VM test hides the named guest port and checks that export fails without publishing a file. The existing archive publication proof applies to both routes after digest verification. [Route proof](formal/ExportRoute.lean) · [Publication proof](formal/Export.lean)

## 2026-12-04 · Taking reviewed source back to the host

**Question.** Can a developer rebuild an agent's accepted edit in a separate checkout, without mounting the host filesystem or advancing the branch to read its output? Modal already provides sandbox file downloads. The property tested here is binding an exported directory to the generation selected by a review. [Modal filesystem access](https://modal.com/docs/guide/sandbox-files)

**Design.** After admission, the worker checks the requested branch identity, revision and image and pins a private copy under the existing garbage-collection lock. BusyBox streams a gzip-compressed tar of `/work` over the console while hashing the compressed bytes through a FIFO. Go decodes the frames into a temporary file, compares SHA-256 digests, syncs the file and publishes it with a no-replace hard link. Both sides avoid buffering a whole archive in memory. Resuming the private VM also resumes any background writers. A consistent multi-file artifact requires quiescing writers before the reviewed commit. [Implementation](export.go)

**Experiment.** A reviewed workspace contains 17 × 65,536 bytes of high-entropy data, its executable bit, a symbolic link and an empty directory. Checks cover archive and payload digests, preserved file types, unchanged branch receipt and checkpoint set, and refusal of stale generations. The launch-race test suspends the selected worker before QEMU starts, drops and reuses the branch name for an empty tree, then releases the worker and observes the original large archive. A later request for the old receipt fails. A separate test releases two host writers onto the same output name and requires exactly one complete result. The compiler workload exports the accepted xxhash v2.3.0 tree to a fresh host directory and reruns the full root test suite there, including the seeded-hash regression and the upstream inlining test. [VM and stream tests](export_test.go) · [Host rebuild](compiler_test.go)

On an M1 Max with ARM64 TCG and QEMU 9.1.2, one run exported 1,114,639 compressed bytes in 3.10 s from CLI launch through file publication. An ordinary `turn` reading a separate 1.16 MiB file returned guest status 125 at the command-output limit. Exporting that workspace produced a 1,212,929-byte archive and the host file digest matched the digest recorded in the guest. These individual observations measure serial transfer on one host.

On an Ubuntu 24.04 AMD EPYC 9V45 runner with QEMU 8.2.2 KVM, one high-entropy export took 23.22 s for 1,114,641 compressed bytes. A separate export of the accepted xxhash source tree took 4.45 s, including restoration of its 1 GiB compiler guest. The subsequent host rebuild passed the full root suite. The ARM and KVM runs used different hosts, guest architectures and serial devices, so the timing difference does not isolate the cost of acceleration. Serial transport is a limitation for large binary artifacts. [Recorded KVM job](https://github.com/bati668/branches/actions/runs/47290567047/job/144897693957)

**Assurance.** Lean proves that successful transfer admission requires a start marker, positive byte count, successful guest exit and matching digest. Failed admission preserves the destination, and a second publication cannot replace the first without an intervening deletion. Go compares 48 generated cases with its frame receiver and file-publication path. The model takes digest comparison as an input. The real-VM tests exercise hashing and tar contents. [Proof](formal/Export.lean)

## 2026-12-04 · Compiling agent edits inside a checkpoint

**Question.** Can an agent recompile a real Go checkout, discard an incorrect implementation, and publish the exact source and tool state that passed review? The preceding xxhash experiment identified a missing runtime dependency when an upstream test launched its own compiler. E2B already offers sandbox forks, and Modal documents restoring initialized memory. The feature evaluated here is conditional adoption after a source-level test inside a self-hosted worker. [E2B sandbox lifecycle](https://e2b.dev/) · [Modal memory snapshots](https://modal.com/docs/guide/memory-snapshots)

**Method.** The builder verifies the published SHA-256 of the Go 1.26.11 Linux distribution and streams it into the boot image. A guest with one vCPU and 1 GiB of RAM receives the tracked source of xxhash v2.3.0. It has no network device. Two durable turns run the same `go version && go test -count=1 -v .`. The first builds from source with an empty build cache. The second inherits the cache and still runs the tests, including the child `go test` in `TestInlining`. The timed interval includes CLI launch, restore, compilation, tests and durable checkpoint publication. Guest construction, project archive creation and initial boot precede both measurements. [Upstream test](https://github.com/cespare/xxhash/blob/998dce232f17418a7a5721ecf87ca714025a3243/xxhash_unsafe_test.go#L31) · [Workload](compiler_test.go)

**Apple Silicon observation.** On an M1 Max with QEMU 9.1.2 using ARM64 TCG, the CLI's `turn_total_ms` reported 183.06 s on the cold build and 6.01 s on the warm build. Both invocations ran all seven top-level tests, including `TestInlining`. The post-build qcow2 file had a logical length of approximately 576 MiB. These are individual observations from a shared development machine. A simultaneous integration run also used the emulator; the timing includes host contention.

**Linux KVM observation.** On an Ubuntu 24.04 x86_64 Actions runner with QEMU 8.2.2, one cold build, test and checkpoint took 22.23 s. Repeating the same command from the warm checkpoint took 4.82 s. Separately, a review including the failed trial, rollback, successful edit, full test suite and candidate checkpoint took 7.30 s. Adoption and the final parent and control checks occurred after the review timer. The two build observations characterize this checkout on one runner. [Recorded KVM job](https://github.com/bati668/branches/actions/runs/47285619954/job/144881489988)

**Review.** A candidate and control branch share the prepared parent. A trial adds a seeded hash function that ignores the seed and fails a known-answer test from the upstream vectors. The next command checks that the trial's files disappeared, adds the correct implementation, and runs both the new test and the full upstream root suite. The client adopts the committed candidate by its receipt, reruns the complete suite on the parent, and checks that the control branch has neither new file. Projects with external dependencies need a vendored checkout or another prepared offline dependency source.

**Compatibility.** Legacy ARM and x86 stores use 192 MiB. Custom RAM is stored in schema 3. On macOS, the preceding CLI at `28f6d7d` and the new CLI each resumed a default ARM store initialized by the other. The preceding CLI rejected the 1 GiB store. On every launch the new CLI checks QEMU's observed base memory before loading a snapshot. Lean proves that distinct recorded sizes cannot match the same observed size. The Go restore guard agrees with the model on 56 cases covering zero, byte alignment and signed overflow. A real-QEMU test overrides a 192 MiB request with 256 MiB and checks that the failed restore preserves the head. These checks cover the application's admission decision. [QMP memory summary](https://www.qemu.org/docs/master/interop/qemu-qmp-ref.html#command-query-memory-size-summary) · [Lean proof](formal/Memory.lean) · [Conformance and VM tests](backend_test.go)

## 2026-12-04 · Booting with a verified project workspace

**Question.** Can the first durable checkpoint include a real checkout, binary test runner and fixtures without sending the checkout through the guest's serial tool protocol? Does the agent still get isolated trials and conditional adoption of that state?

**Design.** Linux accepts concatenated compressed newc archives in its initial RAM disk. Branches streams a tar or tar.gz into a second newc member of the store's private boot image. Files enter a fresh staging directory inside the guest. Before publishing the first snapshot, the CLI checks that `/work` is empty, installs the tree, verifies regular-file SHA-256 digests and link targets, then removes its temporary verification files. A truncated input, a conflicting path, or a failed guest check ends initialization and leaves the target store available for retry. Current stores keep the prepared initramfs for subsequent worker launches. Their branch rows share the resulting checkpoint. [Linux initramfs format](https://docs.kernel.org/driver-api/early-userspace/buffer-format.html) · [Implementation](workspace.go)

**Upstream workload.** The harness copies the Go distribution's `image/png` package and fixtures into a test-owned Git repository and adds 9 MiB of deterministic, high-entropy data. It builds the upstream Linux test binary on the host and includes it with `git archive --add-file`. An untracked host file is excluded. The workspace also contains a symlink and an executable with unusual filename characters. A trial removes the grayscale fixture and the upstream interlacing test fails. The next trial restores the fixture and passes the reader, writer and interlacing tests. After adoption, the parent reruns the suite successfully and the control branch retains its original files. The compiled test program exercises the code built on the host. The fixture modifications are performed in the guest. [Go reader tests](https://go.dev/src/image/png/reader_test.go) · [Go writer tests](https://go.dev/src/image/png/writer_test.go) · [Guest integration and benchmark](workspace_test.go)

On an Apple M1 Max with QEMU 9.1.2 TCG, Go 1.26.8 and a 192 MiB ARM64 guest, the 12,944,912-byte compressed archive produced a verified first checkpoint in 1,774 ms in one run. The interval starts at CLI launch with the archive already built and ends at successful init exit. This workload exceeds the 8 MiB input limit on an individual serial turn.

**Independent checkout.** The README's Go recipe also ran against cespare/xxhash v2.3.0 at commit `998dce232f17418a7a5721ecf87ca714025a3243`. The complete root test binary reported one failure in the default BusyBox guest. Its inlining check shells out to `go test` and the guest has no Go compiler. A second trial ran all remaining root-package tests with `-test.skip '^TestInlining$'`, returned `PASS`, and the session aborted without publishing changes. Compiling a static runner packages its code; commands the test starts still need to be present. [Upstream inlining test](https://github.com/cespare/xxhash/blob/998dce232f17418a7a5721ecf87ca714025a3243/xxhash_unsafe_test.go#L31)

**Paired comparison.** Both arms start from a fresh store and use the same 32,913-byte compressed archive carrying a 32 KiB file. The serial arm initializes an empty guest and then publishes a successful `turn --stdin` that extracts the archive. The boot arm initializes the project directly. The timer includes CLI launch and durable publication. A later restore checks the same SHA-256 in both stores outside the timer. Five pairs alternate execution order. On the Apple host, serial import measured 3,273 ms at p50 and 3,727 ms at p95. Boot import measured 1,094 ms at p50 and 1,249 ms at p95. At five pairs the reported p95 is the slowest observation. These are first-store timings for a RAM-backed workspace. Toolchain compilation, host archive generation and distributed placement are outside the timed interval.

On an Ubuntu 24.04 AMD EPYC 9V74 runner using QEMU 8.2.2 KVM, the same five pairs measured 5,239 ms at p50 and 5,254 ms at p95 for serial import. Boot import measured 2,137 ms at p50 and 2,261 ms at p95. The Go 1.26.11 amd64 PNG workload had a 13,238,421-byte compressed archive and reached its verified first checkpoint in 2,742 ms in one run. Fixture removal, restored test success, adoption and the independent control branch all passed. [Recorded KVM job](https://github.com/bati668/branches/actions/runs/47279985545/job/144862934925)

**Assurance.** In the Lean admission model, an accepted member can only have missing or directory ancestors. An existing leaf can be reused only as a directory. The Go cpio emitter agrees on 192 combinations of two ancestor kinds, existing leaf kind and incoming member kind. Separate tests reject truncated tar input and gzip checksum failures, check that a conflicting base guest publishes no store, and verify a successful retry after an interrupted input. The model covers directory admission. Parsing, Linux unpacking and guest contents are exercised by the tests. Using the same pinned assets and Go toolchain, the optional import change produced byte-identical default kernel and initramfs files to commit d7f97f3. [Lean proof](formal/Workspace.lean) · [Tests](workspace_test.go)

Two disposable mutations tested the checks themselves. Making Go reject a repeated directory disagreed with the Lean model. Recording an incorrect regular-file digest made guest verification fail and left the requested store path absent.

```sh
BRANCHES_GUEST=.guest BRANCHES_SEED_PAIRS=5 \
  go test -count=1 -v -run 'Test(SeededGoWorkspace|WorkspaceBootConflict|WorkspaceSeedTiming)$' .
BRANCHES_LEAN=1 go test -count=1 -v -run TestWorkspaceConformance .
```

## 2026-12-04 · Independent trials in one worker

**Question.** An evaluator has a running fixture and several possible inputs. Can it run them serially from the same saved process and filesystem state, receive each status and output, and still publish a prepared edit without the tests' side effects?

QEMU can replace a named snapshot and restore guest RAM, devices and writable disk state. E2B documents creating sandboxes from a filesystem-and-memory snapshot. Branches uses QEMU's restore operation inside one already admitted worker. A trial can return a failed assertion to an agent, which can choose the next input without a new branch, CLI or worker. The independent unit here is a sequential command. Concurrent candidates still need separate branches. [QEMU snapshots](https://www.qemu.org/docs/master/system/images.html#vm-snapshots) · [E2B snapshots](https://docs.e2b.dev/sandbox/snapshots)

**Execution.** An initial trial uses the entry checkpoint. The first trial after an edit stops the CPUs and saves a new baseline in the worker's private image. After each trial the worker stops, loads the baseline and returns the status and bytes. The CPUs stay paused until the next command, so background tasks cannot advance while the caller considers the result. A commit immediately after such a trial reuses the saved baseline and performs the existing image sync and SQLite compare-and-swap. A failed restoration ends the session before a result is delivered. These operations cover guest state. The caller's observations and external effects are outside the checkpoint.

**Experiment.** A saved FIFO server holds 41 in process memory and the guest contains a file holding `base`. Eight inputs each verify the file, overwrite it and increment the server by a different delta. Every result must equal 41 plus its delta. One arm starts eight sessions, runs one command and aborts each. The other starts one session, runs eight trials and aborts once. Both arms return eight independent results. Order alternates by pair. The timer includes CLI entry, admission, image copying, VM lifecycle, replies and abort through exit. Outside the timer the harness checks that the head and image set match their entry values and finally restores the original counter. Each guest has one vCPU and 192 MiB of RAM. [Workload and tests](session_test.go)

| Apple M1 Max, ARM64 TCG, QEMU 9.1.2 | Observations | p50 ms | p95 ms |
| --- | ---: | ---: | ---: |
| Eight fresh workers through exit | 8 | 1936.14 | 2083.06 |
| Eight trials in one worker through exit | 8 | 1503.11 | 1543.18 |
| CLI start through first trial result | 8 | 283.67 | 293.26 |
| Subsequent trial request through restored result | 56 | 172.51 | 184.87 |
| Final abort through exit | 8 | 6.97 | 7.54 |

A second run on the same Mac measured 2107.19 ms for eight fresh workers and 1701.53 ms for eight trials at p50. Its supplemental workload applies an edit that advances the live counter to 42, then runs the same increment twice as a trial and commits. Both trial replies must be 50 and restoring the committed branch must produce 42. In eight samples, the first trial after the edit took 126.01 ms at p50 (144.38 ms at p95), the second took 188.49 ms (210.18 ms), and commit through exit took 12.54 ms (22.39 ms). The first two intervals include guest execution and restoration. The first also includes saving the private baseline. Their difference cannot isolate the cost of saving. The guest fixture lives in RAM. Disk-heavy applications and parallel batches were outside this experiment.

The same two workloads ran on an Ubuntu 24.04 runner reporting Intel Xeon 6975P-C and QEMU 8.2.2 with KVM active. For the batch of eight independent inputs, keeping one worker reduced median time by 55%. After an edit, the first and second identical trial took 352 ms and 58 ms, respectively. For six batch samples the nearest-rank p95 is the slowest observation. These figures describe this run. [Recorded KVM job](https://github.com/bati668/branches/actions/runs/47278165543/job/144856899334)

| Intel Xeon, amd64 KVM, QEMU 8.2.2 | Observations | p50 ms | p95 ms |
| --- | ---: | ---: | ---: |
| Eight fresh workers through exit | 6 | 1984.20 | 2991.82 |
| Eight trials in one worker through exit | 6 | 885.48 | 1160.67 |
| CLI start through first trial result | 6 | 275.22 | 492.37 |
| Subsequent trial request through restored result | 42 | 70.25 | 134.91 |
| Final abort through exit | 6 | 17.68 | 20.93 |
| First trial after edit | 6 | 352.05 | 386.52 |
| Identical trial from saved edit | 6 | 58.01 | 100.57 |
| Commit after trial through exit | 6 | 14.88 | 19.96 |

**Verification.** Lean proves that deleting every trial event from an arbitrary session trace preserves its final publication state. All 20 elementary transitions agree with Go. The public Go client also matches 60 commit and receipt traces with a failed trial inserted before each sequence. The real-VM test exercises a failed trial, two distinct prepared baselines, adoption, a trial-only commit refusal and a competing writer. A QMP failure test checks that a completed command's bytes are withheld on a restore error. In a disposable build that skipped the restore, the second trial saw `bad` and 49 instead of `base` and 41, and the lifecycle test failed. Lean covers the publication protocol. The VM tests check the behavior of the hypervisor and guest. [Lean model](formal/Session.lean) · [CLI and VM tests](session_test.go) · [Go client comparison](client/model_test.go)

`Client.Evaluate` ends a successful callback with abort. Lean proves that an unpublished state followed by any sequence without commit and a final abort ends discarded. An independent protocol peer checks that the public API sends no commit with or without preparation. A real guest runs a preparation command and three trials, then verifies the original branch generation and checkpoint inventory. [SDK integration](client_integration_test.go)

```sh
BRANCHES_GUEST=.guest BRANCHES_TRIAL_PAIRS=8 \
  go test -count=1 -v -run 'Test(SessionTrials|TrialLatency|TrialRestoreFailure)$' .
BRANCHES_LEAN=1 go test -count=1 -v -run 'Test(Session|Review)Conformance' ./...
```

## 2026-12-04 · Hardware-backed x86 checkpoints

**Question.** Can a native x86 worker restore a live Linux process, produce independent candidates and adopt the tested checkpoint using the existing CLI and Go client? How much elapsed time does hardware acceleration save for a small tool call and for a CPU-bound call on the same runner?

QEMU's x86 `microvm` machine supports direct kernel boot, a serial console and virtio-mmio devices. QEMU documents limitations on moving this machine's state across versions. Branches pins each new x86 store to its backend and the QEMU version and package string observed at its first checkpoint. Before a restore it queries the target and active KVM status over QMP and checks the version. `branches info` reads the stored requirements without launching a worker. The legacy ARM64 store still uses the versioned `virt-9.1` machine. [QEMU microvm](https://www.qemu.org/docs/master/system/i386/microvm.html) · [QMP query-kvm](https://www.qemu.org/docs/master/interop/qemu-qmp-ref.html#command-query-kvm)

**Method.** On one x86 Linux runner, the harness builds one Alpine amd64 kernel/initramfs pair and initializes two independent stores. Both use QEMU microvm, the qemu64 CPU model, one vCPU, 192 MiB and the same disk and serial configuration. Each store boots a FIFO server holding 41 in process memory and forks two branches. One workload increments the server's live counter. The other also hashes 4 MiB of zeroes inside the guest. For each workload, ten paired turns alternate TCG/KVM order. The test checks every counter, hash and commit receipt, then restores both final counters. Guest-response time includes admission, image copying, QEMU startup, snapshot restore and command execution. CLI time also includes checkpoint saving, synchronization, SQLite commit and process exit. Image creation and the single initial Linux boot are outside the paired turn intervals. [Benchmark](backend_test.go)

On an Ubuntu 24.04 GitHub-hosted runner reporting AMD EPYC 9V74 and QEMU 8.2.2 (Ubuntu package 1:8.2.2+ds-0ubuntu1.20), every KVM launch passed the active-accelerator check. The one-time initial checkpoints took 2,151 ms under TCG and 1,889 ms under KVM. The table gives nearest-rank latency percentiles in milliseconds. With ten samples, p95 is the slowest observation. [Recorded CI job](https://github.com/bati668/branches/actions/runs/47261648322/job/144802277673)

| Workload | Backend | Guest response p50 | Guest response p95 | Durable CLI turn p50 | Durable CLI turn p95 |
| --- | --- | ---: | ---: | ---: | ---: |
| Live process increment | TCG | 426.86 | 454.40 | 489.87 | 518.42 |
| Live process increment | KVM | 173.46 | 280.64 | 292.81 | 418.20 |
| Increment and 4 MiB SHA-256 | TCG | 567.69 | 579.87 | 634.23 | 644.19 |
| Increment and 4 MiB SHA-256 | KVM | 203.82 | 289.19 | 290.00 | 389.04 |

A repeat on another hosted runner reporting the same AMD EPYC 9V74 model used ten pairs per workload and the CLI diagnostics fix described below. Both backends took longer on this run. [Replication CI job](https://github.com/bati668/branches/actions/runs/47264612258/job/144812075871)

| Workload | Backend | Guest response p50 | Guest response p95 | Durable CLI turn p50 | Durable CLI turn p95 |
| --- | --- | ---: | ---: | ---: | ---: |
| Live process increment | TCG | 674.88 | 1921.32 | 1149.39 | 2389.89 |
| Live process increment | KVM | 548.83 | 1623.21 | 1213.06 | 3043.23 |
| Increment and 4 MiB SHA-256 | TCG | 1103.57 | 4612.19 | 1442.92 | 6446.13 |
| Increment and 4 MiB SHA-256 | KVM | 578.01 | 1837.06 | 1018.34 | 2770.04 |

KVM reduced median guest-response time in both workloads on both runs. Median durable time for the short call fell by 40% in the first run and rose by 6% in the repeat. For the hashing call it fell by 54% and 29%, respectively. Host utilization and individual checkpoint I/O stages were not measured, so the cause of the variation is unknown. These figures cover sequential calls on hosted runners. Security isolation against hostile tenants and distributed placement have separate requirements.

**Compatibility and assurance.** Lean proves that a native backend requires active KVM, that x86 resumes require the recorded QEMU version, and that a wrong legacy target or unknown profile is rejected. The Go guard agreed on 432 generated combinations. Removing the accelerator check in a disposable checkout made the comparison fail. A real-VM test changes the recorded version, observes a rejected restore with the original head and checkpoint set intact, then restores the correct version and reads the process counter. On macOS, a store created by the preceding CLI at e0fc8c5 resumed under the new binary, and the preceding binary read a newly created ARM64 store. That binary rejected an x86 store with schema version 2. [Lean model](formal/Restore.lean) · [Restore tests](backend_test.go)

An Intel Linux runner exposed a separate issue. QEMU warned that the qemu64 model requested an unavailable SVM feature. The guest still returned the correct value and the snapshot committed, but the warning entered the CLI metrics stream and invalidated its JSON. The supervisor now captures QEMU diagnostics and attaches them to failed VM operations. A regression test injects a host warning during a successful turn, parses the entire metrics stream, then forces a launch failure and checks the diagnostic and unchanged head. The CPU model and stored checkpoint format stay compatible.

During additional amd64 TCG testing on an Apple M1 Max, one initial boot timed out at 60 s. Eighteen fresh stores, a rerun of the full guest suite, and 24 additional fresh stores with serial capture then succeeded. This isolated observation does not establish its cause or a host reliability rate. VM startup errors now identify the relevant QMP or guest-readiness operation.

```sh
./branches guest --arch amd64 .guest-amd64
BRANCHES_GUEST=.guest-amd64 BRANCHES_BACKEND=amd64-kvm BRANCHES_X86_PAIRS=10 \
  go test -count=1 -v -run 'Test(X86CheckpointVersion|X86Accelerators)$' .
BRANCHES_LEAN=1 go test -count=1 -v -run TestRestoreConformance .
```

## 2026-12-04 · Reviewing a repair from an external Go application

**Integration question.** Can a code-repair service use Branches without linking QEMU or SQLite, and can it hand a tested candidate to a later approver without looking up a newer head? Modal documents a Go client for running sandbox processes. Here the unit returned to the application is a committed branch generation. The client runs the local CLI with argument arrays, and the host application can cancel that process through a Go context. [Modal Go example](https://modal.com/docs/guide/sandbox-spawn) · [Go process API](https://pkg.go.dev/os/exec#CommandContext)

**Failure experiment.** Guest output arrives before the checkpoint is durable. Returning it to a callback and trusting the callback's final error alone would allow an ignored command failure to authorize publication. The Go client remembers the first execution failure. It returns a generation only after the callback approved a nonempty sequence of successful commands and the CLI acknowledged the commit. A dropped acknowledgement produces `ErrCommitUnconfirmed`; the library never synthesizes a receipt from the current head or retries the mutation.

Lean proves that a failed command at any position blocks the commit request, gives the condition for returning a particular acknowledged receipt, and proves receipt absence on acknowledgement loss. An independent subprocess peer records the commit requests made by the public SDK. Sixty traces vary zero to three command outcomes, callback approval and acknowledgement delivery. The peer deliberately accepts commit even after a command failed, so the comparison detects a client that relies entirely on the CLI to veto it. Removing the ignored-command-error guard in a disposable checkout caused the conformance test to fail on a one-command trace with a failed command and an approving callback. These theorems model the review decision and a decoded acknowledgement. OS process cleanup, pipe decoding, QEMU and storage durability have separate runtime tests. [Lean model](formal/Review.lean) · [60-trace comparison](client/model_test.go)

**External consumer.** The test builds the runnable repair client in a different Go module with CGO disabled, an empty module cache and network module fetching disabled, using the local checkout as its Branches dependency. Against the historical readlinkf fixture, the runner first tests a numerical-limit-only fix, then the upstream fix. The first test fails. The runner adopts the second candidate, removes the candidate names and recovers the upstream file digest and the parent's live counter after garbage collection. A second test returns an application veto, panics, ignores a nonzero guest status, cancels a running guest and attempts adoption with stale parent or candidate generations. It also round-trips a valid review through JSON before adoption. [Application](examples/review/main.go) · [Fixture replay](repair_test.go) · [Runtime checks](client_integration_test.go)

```sh
BRANCHES_LEAN=1 go test -count=1 -v -run TestReviewConformance ./client
BRANCHES_GUEST=.guest go test -race -count=1 -v -run 'TestGoClientReview|TestExternalGoConsumer' .
BRANCHES_GUEST=.guest BRANCHES_REPAIR_REPO=/tmp/readlinkf go test -count=1 -v -run TestUpstreamRepair .
```

The app still needs a compatible CLI and QEMU on its execution host. This exercise establishes consumption by independent Go code and correctness on a real repository fixture. Third-party production adoption and distributed execution remain unmeasured.

## 2026-12-04 · Four branches sharing two workers

**Question.** How long can a tool runner keep a VM between calls before that choice slows the other branches? Knative Serving documents a hard concurrency limit with buffering for excess requests. Branches exposes a single-host worker limit and lets the caller choose the checkpoint boundary. The experiment compares two execution policies within Branches. [Knative concurrency](https://knative.dev/docs/serving/autoscaling/concurrency/)

**Method.** Four CLI clients start together on separate branches forked from the same saved Linux process with a counter of 41. Each sends four increments and waits a specified interval after each of the first three replies. The turn arm checkpoints before each reply and releases its worker during the gap. The session arm keeps its worker until one final commit. A capacity refusal before execution causes the client to wait 50 ms and retry the same request. Other failures fail the trial. Each delay has five paired batches with alternating execution order. Outside the timed interval, the harness restores all four branches, checks their counters are 45, and reclaims the images. [Go workload](contention_test.go)

Measurements include startup, delays, rejected attempts, commits and CLI shutdown. Batch p50 is the median time until all four branches finish. Task p95 is the nearest-rank percentile over 20 branches per row. Throughput divides all 20 completions by the sum of the five batch durations. The memory column is the largest observed sum of resident set sizes of this workload's QEMU processes, sampled every 100 ms. RSS can count shared pages in more than one process and sampling can miss short peaks. The baseline used the CLI at commit 03cd1e1 on an Apple M1 Max running macOS 26.6.2, APFS and QEMU 9.1.2 TCG. Each guest is configured with one vCPU and 192 MiB RAM.

| Gap | Checkpoint policy | Batch p50, seconds | Task p95, seconds | Tasks/second | Capacity rejections per batch, p50 | Sampled peak QEMU RSS, MiB |
| ---: | --- | ---: | ---: | ---: | ---: | ---: |
| 0 ms | Every call | 4.072 | 4.173 | 0.942 | 90 | 872.1 |
| 0 ms | End of session | 1.151 | 1.201 | 3.466 | 19 | 872.4 |
| 250 ms | Every call | 3.912 | 4.185 | 1.014 | 65 | 871.9 |
| 250 ms | End of session | 2.595 | 2.689 | 1.535 | 44 | 873.1 |
| 750 ms | Every call | 4.892 | 4.934 | 0.817 | 21 | 872.0 |
| 750 ms | End of session | 5.627 | 5.635 | 0.713 | 96 | 873.8 |
| 1,500 ms | Every call | 7.299 | 7.338 | 0.550 | 18 | 872.1 |
| 1,500 ms | End of session | 10.105 | 10.187 | 0.395 | 173 | 873.8 |

The ordering reversed between the 250 ms and 750 ms samples. At 250 ms, reusing the VM saved enough restore and checkpoint time to offset holding two workers idle. At 750 ms, releasing those workers let the other branches make progress during each gap. This workload has fixed delays, four simultaneous arrivals and a local filesystem. It does not establish a universal timeout, production tail latency or Kubernetes performance.

**Admission change.** `turn --wait DURATION` and `session --wait DURATION` can retry the file locks inside the existing CLI process. Each waiter remembers the requested branch generation before competing for a worker. It checks that generation under the GC lock before copying a checkpoint. The existing SQLite compare-and-swap covers subsequent writes during execution. Requests own no VM while waiting for a worker, and the execution deadline also caps admission. There is no central queue or FIFO guarantee.

We repeated the two endpoint delays with `--wait 20s` in a separate run of three pairs each. The median number of capacity errors reaching the caller was zero in all four rows. In-process lock probes still occur. Batch times did not improve consistently, so the observed benefit is fewer CLI relaunches under contention.

| Gap | Checkpoint policy with bounded wait | Batch p50, seconds | Task p95, seconds | Tasks/second | Capacity rejections per batch, p50 | Sampled peak QEMU RSS, MiB |
| ---: | --- | ---: | ---: | ---: | ---: | ---: |
| 0 ms | Every call | 5.452 | 6.763 | 0.703 | 0 | 872.4 |
| 0 ms | End of session | 1.558 | 1.591 | 2.733 | 0 | 872.5 |
| 1,500 ms | Every call | 7.161 | 7.436 | 0.557 | 0 | 872.0 |
| 1,500 ms | End of session | 10.434 | 10.684 | 0.382 | 0 | 874.2 |

**Verification.** Lean proves that a probe of a stable slot list reports exhaustion exactly when all slots are occupied, that a grant points to a free slot, and that all earlier slots in scan order are held. The conformance test compares the first lock that Go actually acquires against the Lean model for all 126 occupancy patterns of one through six slots. Kernel lock atomicity, scheduling and fairness are outside those theorems. Runtime tests cover expiry, release during a wait, and dropping and recreating the branch before copying its checkpoint. [Lean specification](formal/Admission.lean) · [Go conformance and runtime tests](admission_test.go)

```sh
BRANCHES_GUEST=.guest BRANCHES_LOAD_PAIRS=5 go test -count=1 -v -run '^TestWorkerContention$' .
BRANCHES_GUEST=.guest BRANCHES_LOAD_PAIRS=3 BRANCHES_LOAD_GAPS=0s,1500ms BRANCHES_LOAD_WAIT=20s go test -count=1 -v -run '^TestWorkerContention$' .
BRANCHES_LEAN=1 go test -count=1 -run Conformance .
```

The contention experiment requires `ps` with process RSS (procps on Debian). CI runs one bounded-wait batch per policy and checks the durable state of every branch. Both measurement tables use the local M1 Max host.

## 2026-12-04 · Four adaptive tool calls in one VM

A coding agent inspects a file, edits it, reads a test result and decides whether to keep the change. Forking a checkpoint is already cheap in Branches, but each `turn` restores and saves a VM. We tested whether a caller could keep the candidate private while reading intermediate results, then pay for one checkpoint at the end. Modal provides multiple `exec` calls on a sandbox, and Cloudflare documents running commands in sandbox containers. The design we evaluated combines interactive execution with an explicit checkpoint commit and adoption of that exact generation. [Modal commands](https://modal.com/docs/guide/sandbox-spawn) · [Cloudflare Sandboxes](https://developers.cloudflare.com/sandbox/)

**Method.** Two branches start from the same saved Linux process holding the value 41 in memory. A client sends four increments through a FIFO, checks each reply, and waits for it before issuing the next call. One branch uses four independent durable turns. The other holds one VM until the client commits. After timing both paths, the test restores each checkpoint and verifies 45. The order alternates across 20 pairs. Measurements include CLI startup and shutdown in both total times. Branch creation, later verification and GC fall outside those intervals. The host uses Apple Silicon, APFS and QEMU 9.1.2 TCG with a 1-vCPU, 192 MiB ARM64 guest. Percentiles use nearest rank. [Go benchmark](session_test.go)

| Interval | Samples | p50 | p95 |
| --- | ---: | ---: | ---: |
| Four durable turns, launch through final exit | 20 | 1,199.53 ms | 1,333.94 ms |
| Four session calls and one commit, launch through exit | 20 | 383.59 ms | 417.37 ms |
| Session launch through first result | 20 | 228.10 ms | 257.51 ms |
| Each subsequent request through result | 60 | 24.89 ms | 27.31 ms |
| Commit request through CLI exit | 20 | 77.99 ms | 102.82 ms |

The session reduced median elapsed time by 68% in this workload. A crash before commit loses all four tentative increments. Independent turns preserve each successful increment. The session consumes one execution slot while the caller considers a result. The benchmark includes no model or human deliberation and measures one active branch at a time.

**Quality loop.** Lean proves seven properties of the four-state protocol, including terminal-state absorption, private successful calls and the condition for publication. The checker compares every state/event pair against Go. SQLite performs the final compare-and-swap. Real guest tests check that a concurrent fork reads the original counter, a committed receipt can be adopted, failed or disconnected clients leave the durable head alone, a competing writer survives, and slots become available after abort or client death. The model covers the decision to publish. Disk synchronization, the database and VM restoration are exercised by integration tests. A client can lose the final acknowledgement after a successful commit. [Lean model](formal/Session.lean) · [Go and VM checks](session_test.go)

```sh
BRANCHES_LEAN=1 go test -count=1 -v -run TestSessionConformance .
BRANCHES_GUEST=.guest BRANCHES_SAMPLES=20 go test -count=1 -v -run TestSessionLatency .
```

**Next experiment.** Introduce measured inter-call delays and concurrent branches under a fixed worker cap. Report admission failures, completed tasks per second, end-to-end p95 and peak resident memory. Those measurements determine when keeping a worker between calls helps the whole workload.

## 2026-12-04 · Go port and upstream repair

The CLI, QEMU supervisor, guest builder, SQLite transitions, differential checker and benchmarks now use Go. The VM wire format, SQLite schema and receipt format are compatible with commit 80a359e. In an upgrade exercise, that revision booted a Linux guest, saved a process holding 41 and forked a candidate. The Go CLI resumed the candidate, changed the live value to 42, adopted it, and read back 42 and the original file from the parent.

**Historical code-repair replay.** We imported the complete tracked tree of a pinned readlinkf revision into the offline guest through stdin (8,963 compressed bytes). Both link-resolution functions failed the 40-link boundary check. On one branch we raised the numerical limit alone; the test still failed. On another branch the historical upstream implementation passed the 40-link checks and rejected 41 links in the POSIX implementation. We adopted the receipt of that successful test, discarded the candidate names and verified the adopted source digest and the retained process counter. This reproduces a known fix with a test we wrote; it measures neither agent-generated patch quality nor adoption frequency in real user traffic. [Upstream change](https://github.com/ko1nksm/readlinkf/commit/a1112ce3ff6be50da8f45abe6667e0e4be7d9bb8) · [Integration test](repair_test.go)

```sh
git clone https://github.com/ko1nksm/readlinkf.git /tmp/readlinkf
BRANCHES_GUEST=.guest BRANCHES_REPAIR_REPO=/tmp/readlinkf go test -count=1 -v -run TestUpstreamRepair .
```

**Selection cost after porting.** On the same Apple Silicon host, QEMU 9.1.2 TCG, 1 vCPU and 192 MiB guest, 20 paired trials measured Go CLI adoption at p50/p95 7.29/7.71 ms and replay at 386.49/428.56 ms. The prior implementation and Go were measured in separate runs. These samples describe observed latency on this host; they do not isolate programming language as a causal factor.

## 2026-12-04 · Choosing a completed execution

**Use case.** A tool runner has already paid to initialize a server, compute a candidate change and test it. How can the parent continue from the reviewed process state if multiple candidates or reviewers are active?

**Prior art.** Git worktrees provide separate working trees and indexes. E2B documents forking new sandboxes from one filesystem and memory snapshot. Daytona also documents a sandbox fork API. Branches implements one local transaction for selecting the exact reviewed generation and rejects it if either endpoint has moved. These comparisons establish overlap in functionality. Industry-wide novelty and performance against those products have yet to be measured. [Git worktrees](https://git-scm.com/docs/git-worktree) · [E2B snapshots](https://docs.e2b.dev/sandbox/snapshots) · [Daytona fork](https://docs.rl.trydaytona.com/docs/documentation/lifecycle/fork/)

**Iteration 1 — choosing a candidate by name.** A reviewer tests candidate A. Another turn updates A. Copying the current image of A would adopt a state the reviewer never ran. The implemented CLI emits a receipt when the testing turn commits and requires that receipt for adoption. The real-guest test advances A, submits its previous receipt and checks that the parent stays at its previous head.

**Iteration 2 — competing reviewers and reused names.** Matching the candidate only would still let a late reviewer overwrite a parent's newer work. A child now records the parent's identity, revision and image at fork. A single SQLite transaction checks both heads and advances the parent revision. In the real-guest race, two children held counters of 43 and 50 in memory. Exactly one adoption succeeded. The parent recovered the winner's counter after both child names and unused images were removed. Dropping and recreating the parent with the same name and original image also invalidated the earlier child's fork point.

**What Lean checks.** The transition over branch records succeeds exactly when the child was advanced, both recorded heads match, and the identities differ. The new parent points to the reviewed image. After one child succeeds, a sibling from the same fork point cannot also succeed. Rejection preserves the table and unrelated heads are unchanged. These are model theorems over arbitrary natural-number identities and revisions. SQLite transaction isolation and immutable checkpoint files are implementation assumptions. The kernel, host runtime and hypervisor are outside the proof. [Specification](formal/Adopt.lean) · [SQLite conformance test](store_test.go) · [VM lifecycle test](integration_test.go)

Lean 4.13.0 checked seven theorems without proof placeholders. The executable model and SQLite agreed in all 124 generated cases. As a sensitivity check, we removed the reviewed-receipt guard and the fork-point guard separately from disposable copies of the implementation. Each change caused the verification suite to fail.

**Measuring the cost of selection.** The paired benchmark forks two targets from one checkpoint. It runs the candidate once, increments a counter inside a live process and hashes a 4 MiB input. One target adopts the tested checkpoint, the other replays the same command. It alternates execution order and checks the final counter and digest on both sides. Timings cover CLI launch through exit. Candidate preparation, later verification and garbage collection are outside the timed selection operation. [Benchmark](integration_test.go)

```sh
BRANCHES_GUEST=.guest BRANCHES_SAMPLES=20 go test -count=1 -v -run TestSelectionCost .
```

In the pre-port baseline on Apple Silicon with APFS, QEMU 9.1.2 TCG and a 1-vCPU, 192 MiB ARM64 guest, 20 paired observations gave the following nearest-rank percentiles. Both arms returned the same counter and digest in every pair.

| Post-review operation | p50 | p95 |
| --- | ---: | ---: |
| Adopt the tested checkpoint | 55.76 ms | 56.81 ms |
| Re-run and checkpoint the candidate command | 461.28 ms | 468.21 ms |

This measures the cost of carrying completed work into the parent. An agent still pays to execute and test candidates. Results against E2B, Daytona, Kubernetes warm pools or a production hypervisor are unmeasured.

**Next falsifiable question.** On traces of real code-repair tasks, how often can a successful candidate be reused, and how many candidate checkpoints must be retained per accepted fix? Record end-to-end task latency, resident memory and storage alongside acceptance rate. Single-host microbenchmarks alone cannot predict adoption by infrastructure teams.
