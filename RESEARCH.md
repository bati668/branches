# Research log

## 2026-12-04 · Choosing a completed execution

**Use case.** A tool runner has already paid to initialize a server, compute a candidate change and test it. How can the parent continue from the reviewed process state if multiple candidates or reviewers are active?

**Prior art.** Git worktrees provide separate working trees and indexes. E2B documents forking new sandboxes from one filesystem and memory snapshot. Daytona also documents a sandbox fork API. Branches implements one local transaction for selecting the exact reviewed generation and rejects it if either endpoint has moved. These comparisons establish overlap in functionality. Industry-wide novelty and performance against those products have yet to be measured. [Git worktrees](https://git-scm.com/docs/git-worktree) · [E2B snapshots](https://docs.e2b.dev/sandbox/snapshots) · [Daytona fork](https://docs.rl.trydaytona.com/docs/documentation/lifecycle/fork/)

**Iteration 1 — choosing a candidate by name.** A reviewer tests candidate A. Another turn updates A. Copying the current image of A would adopt a state the reviewer never ran. The implemented CLI emits a receipt when the testing turn commits and requires that receipt for adoption. The real-guest test advances A, submits its previous receipt and checks that the parent stays at its previous head.

**Iteration 2 — competing reviewers and reused names.** Matching the candidate only would still let a late reviewer overwrite a parent's newer work. A child now records the parent's identity, revision and image at fork. A single SQLite transaction checks both heads and advances the parent revision. In the real-guest race, two children held counters of 43 and 50 in memory. Exactly one adoption succeeded. The parent recovered the winner's counter after both child names and unused images were removed. Dropping and recreating the parent with the same name and original image also invalidated the earlier child's fork point.

**What Lean checks.** The transition over branch records succeeds exactly when the child was advanced, both recorded heads match, and the identities differ. The new parent points to the reviewed image. After one child succeeds, a sibling from the same fork point cannot also succeed. Rejection preserves the table and unrelated heads are unchanged. These are model theorems over arbitrary natural-number identities and revisions. SQLite transaction isolation and immutable checkpoint files are implementation assumptions. The kernel, Python runtime and hypervisor are outside the proof. [Specification](formal/Adopt.lean) · [SQLite conformance test](formal/conformance.py) · [VM lifecycle test](demo/verify.py)

Lean 4.13.0 checked seven theorems without proof placeholders. The executable model and SQLite agreed in all 124 generated cases. As a sensitivity check, we removed the reviewed-receipt guard and the fork-point guard separately from disposable copies of the implementation. Each change caused the verification suite to fail.

**Measuring the cost of selection.** The paired benchmark forks two targets from one checkpoint. It runs the candidate once, increments a counter inside a live process and hashes a 4 MiB input. One target adopts the tested checkpoint, the other replays the same command. It alternates execution order and checks the final counter and digest on both sides. Timings cover CLI launch through exit. Candidate preparation, later verification and garbage collection are outside the timed selection operation. [Benchmark](demo/compare.py)

```sh
python3 demo/compare.py .guest --samples 20
```

On Apple Silicon with APFS, QEMU 9.1.2 TCG and a 1-vCPU, 192 MiB ARM64 guest, 20 paired observations gave the following nearest-rank percentiles. Both arms returned the same counter and digest in every pair.

| Post-review operation | p50 | p95 |
| --- | ---: | ---: |
| Adopt the tested checkpoint | 55.76 ms | 56.81 ms |
| Re-run and checkpoint the candidate command | 461.28 ms | 468.21 ms |

This measures the cost of carrying completed work into the parent. An agent still pays to execute and test candidates. Results against E2B, Daytona, Kubernetes warm pools or a production hypervisor are unmeasured.

**Next falsifiable question.** On traces of real code-repair tasks, how often can a successful candidate be reused, and how many candidate checkpoints must be retained per accepted fix? Record end-to-end task latency, resident memory and storage alongside acceptance rate. Single-host microbenchmarks alone cannot predict adoption by infrastructure teams.
