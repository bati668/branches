package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func (h harness) stdin(t *testing.T, branch, script string, input []byte) turnResult {
	t.Helper()
	cmd := h.command("turn", "--stdin", "--metrics", branch, script)
	cmd.Stdin = bytes.NewReader(input)
	var diagnostics bytes.Buffer
	cmd.Stderr = &diagnostics
	if out, err := cmd.Output(); err != nil {
		t.Fatalf("turn stdin: %v: %s %s", err, out, diagnostics.String())
	}
	var result turnResult
	if err := json.Unmarshal(diagnostics.Bytes(), &result); err != nil || !result.Committed || result.Receipt == nil {
		t.Fatalf("bad receipt: %s", diagnostics.String())
	}
	return result
}
func TestUpstreamRepair(t *testing.T) {
	repo := os.Getenv("BRANCHES_REPAIR_REPO")
	if repo == "" {
		t.Skip("set BRANCHES_REPAIR_REPO to a ko1nksm/readlinkf checkout")
	}
	h := setupVM(t)
	const parent = "eae6ee6c316ad4727d13605b626ed6e95e2226be"
	const fixed = "a1112ce3ff6be50da8f45abe6667e0e4be7d9bb8"
	git := func(args ...string) []byte {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %s: %v", args[0], err)
		}
		return out
	}
	archive := git("archive", "--format=tar.gz", parent)
	h.stdin(t, "main", "mkdir repo && tar -xzf - -C repo", archive)
	h.call(t, 0, "turn", "main", `cd repo && mkdir chain && cd chain && : > target
previous=target
for i in $(seq 1 41); do ln -s "$previous" "link$i" || exit 1; previous=link$i; done`)
	const regression = `cd repo || exit 1
. ./readlinkf.sh
expected="$PWD/chain/target"
test "$(readlinkf_posix chain/link40)" = "$expected" &&
test "$(readlinkf_readlink chain/link40)" = "$expected" &&
! readlinkf_posix chain/link41 >/dev/null`
	h.call(t, 1, "turn", "main", regression)
	h.call(t, 0, "fork", "main", "limit-only", "upstream", "sdk-parent")
	h.call(t, 0, "turn", "limit-only", "sed -i 's/max_symlinks=10/max_symlinks=40/g' repo/readlinkf.sh")
	h.call(t, 1, "turn", "limit-only", regression)
	blob := git("show", fixed+":readlinkf.sh")
	result := h.stdin(t, "upstream", "cat > repo/readlinkf.sh && "+regression, blob)
	h.call(t, 0, "adopt", "main", "upstream", "--at", *result.Receipt)
	h.call(t, 0, "drop", "upstream", "limit-only")
	h.call(t, 0, "gc")
	// Verify the adopted bytes and process memory without replaying the candidate fix.
	check := fmt.Sprintf("echo '%x  repo/readlinkf.sh' | sha256sum -c -", sha256.Sum256(blob))
	h.call(t, 0, "turn", "main", check)
	h.step(t, "main", 0, 41)
	t.Logf("imported %d archive bytes; original and limit-only failed; adopted upstream tree and live counter", len(archive))

	// Replay the two candidates through a separately compiled, CGO-free Go app.
	h.stdin(t, "sdk-parent", "cat > upstream-readlinkf.sh", blob)
	runner := buildReviewConsumer(t)
	cmd := exec.Command(runner, "-bin", h.bin, "-store", h.dir, "-parent", "sdk-parent", "-test", regression,
		"sed -i 's/max_symlinks=10/max_symlinks=40/g' repo/readlinkf.sh",
		"cp upstream-readlinkf.sh repo/readlinkf.sh")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "candidate 1 rejected") || !strings.Contains(string(out), "adopted candidate 2") {
		t.Fatalf("external Go repair: %v\n%s", err, out)
	}
	h.call(t, 0, "gc")
	h.call(t, 0, "turn", "sdk-parent", check)
	h.step(t, "sdk-parent", 0, 41)
	t.Log("external Go module rejected the limit-only edit and adopted the upstream digest and live counter")
}
