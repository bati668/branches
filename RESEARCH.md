# Research log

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
