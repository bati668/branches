package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bati668/branches/client"
)

func TestWorkspaceConformance(t *testing.T) {
	if os.Getenv("BRANCHES_LEAN") == "" {
		t.Skip("enable Lean conformance with BRANCHES_LEAN=1")
	}
	out, err := exec.Command("lean", "-DwarningAsError=true", "--run", "formal/Workspace.lean").CombinedOutput()
	if err != nil {
		t.Fatalf("Lean: %v\n%s", err, out)
	}
	kinds := map[string]byte{"Workspace.Entry.missing": 0, "Workspace.Entry.dir": tar.TypeDir,
		"Workspace.Entry.file": tar.TypeReg, "Workspace.Entry.link": tar.TypeSymlink}
	seen := map[string]bool{}
	for _, row := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(row)
		if len(fields) != 5 || seen[row] {
			t.Fatal(row)
		}
		seen[row] = true
		layer := workspaceLayer{cpio: cpioWriter{out: io.Discard}, root: "seed/tree", kinds: map[string]byte{}}
		for i, path := range []string{"a", "a/b", "a/b/item"} {
			kind, ok := kinds[fields[i]]
			if !ok {
				t.Fatal(fields[i])
			}
			if kind != 0 {
				layer.kinds[path] = kind
			}
		}
		next, ok := kinds[fields[3]]
		want, err := strconv.ParseBool(fields[4])
		if !ok || next == 0 || err != nil {
			t.Fatal(row)
		}
		err = layer.member(&tar.Header{Name: "a/b/item", Typeflag: next, Linkname: "other"}, strings.NewReader(""))
		if (err == nil) != want {
			t.Fatalf("Go archive writer disagrees with %s: %v", row, err)
		}
	}
	if len(seen) != 192 {
		t.Fatal("missing archive admission cases", len(seen))
	}
}

func TestWorkspaceBootConflict(t *testing.T) {
	guest := os.Getenv("BRANCHES_GUEST")
	if guest == "" {
		t.Skip("set BRANCHES_GUEST for a real boot")
	}
	backend := os.Getenv("BRANCHES_BACKEND")
	if backend == "" {
		backend = defaultBackend
	}
	root := t.TempDir()
	base, err := os.ReadFile(filepath.Join(guest, "initrd.gz"))
	if err != nil {
		t.Fatal(err)
	}
	var data bytes.Buffer
	data.Write(base)
	z := gzip.NewWriter(&data)
	w := cpioWriter{out: z}
	if err := w.entry("work", 0040755, 0, nil); err != nil {
		t.Fatal(err)
	}
	if err := w.entry("work/.existing", 0100644, 5, strings.NewReader("saved")); err != nil {
		t.Fatal(err)
	}
	if err := w.entry("TRAILER!!!", 0, 0, nil); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	initrd := filepath.Join(root, "base.gz")
	if err := os.WriteFile(initrd, data.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	var empty bytes.Buffer
	if err := tar.NewWriter(&empty).Close(); err != nil {
		t.Fatal(err)
	}
	h := harness{bin: filepath.Join(root, "branches"), dir: filepath.Join(root, "store")}
	if out, err := exec.Command("go", "build", "-o", h.bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("%s: %v", out, err)
	}
	cmd := h.command("init", "--kernel", filepath.Join(guest, "Image"), "--initrd", initrd, "--backend", backend, "--workspace-tar", "-")
	cmd.Stdin = &empty
	if out, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(out, []byte("needs an empty /work")) {
		t.Fatalf("unexpected conflict outcome: %s, %v", out, err)
	}
	if _, err := os.Stat(h.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("failed guest verification published the store", err)
	}
}

func TestWorkspaceSeedTiming(t *testing.T) {
	samples := os.Getenv("BRANCHES_SEED_PAIRS")
	if samples == "" {
		t.Skip("set BRANCHES_SEED_PAIRS for paired initialization timings")
	}
	n, err := strconv.Atoi(samples)
	if err != nil || n < 1 {
		t.Fatal("invalid sample count")
	}
	guest := os.Getenv("BRANCHES_GUEST")
	if guest == "" {
		t.Skip("set BRANCHES_GUEST for a real boot")
	}
	backend := os.Getenv("BRANCHES_BACKEND")
	if backend == "" {
		backend = defaultBackend
	}
	data := make([]byte, 32<<10)
	if _, err := rand.New(rand.NewSource(369)).Read(data); err != nil {
		t.Fatal(err)
	}
	var input bytes.Buffer
	gz := gzip.NewWriter(&input)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "fixture", Mode: 0644, Size: int64(len(data))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	bin := filepath.Join(root, "branches")
	if raw, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	inputPath := filepath.Join(root, "input.tgz")
	if err := os.WriteFile(inputPath, input.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	var serial, boot []float64
	for pair := range n {
		for arm := range 2 {
			h := harness{bin: bin, dir: filepath.Join(root, fmt.Sprintf("store-%d-%d", pair, arm))}
			args := []string{"init", "--kernel", filepath.Join(guest, "Image"), "--initrd", filepath.Join(guest, "initrd.gz"), "--backend", backend}
			start := time.Now()
			if (arm+pair)%2 == 0 {
				h.call(t, 0, args...)
				h.stdin(t, "main", "tar -xzf -", input.Bytes())
				serial = append(serial, millis(start))
			} else {
				h.call(t, 0, append(args, "--workspace-tar", inputPath)...)
				boot = append(boot, millis(start))
			}
			h.call(t, 0, "turn", "main", fmt.Sprintf("echo '%x  fixture' | sha256sum -c -", sha256.Sum256(data)))
			if err := os.RemoveAll(h.dir); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, phase := range []struct {
		name   string
		values []float64
	}{{"serial", serial}, {"boot", boot}} {
		p50, p95 := quantiles(phase.values)
		t.Logf("seed method=%s backend=%s bytes=%d pairs=%d p50_ms=%.2f p95_ms=%.2f", phase.name, backend, input.Len(), n, p50, p95)
	}
}

func TestWorkspaceInput(t *testing.T) {
	for _, name := range []string{"", "/root", "one/../two", "zero\x00byte", strings.Repeat("s", 256)} {
		if _, err := workspaceName(name); err == nil {
			t.Fatalf("accepted path %q", name)
		}
	}
	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	body := []byte("data")
	if err := writer.WriteHeader(&tar.Header{Name: "file", Mode: 0644, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	var compressed bytes.Buffer
	z := gzip.NewWriter(&compressed)
	if _, err := z.Write(archive.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	corrupt := bytes.Clone(compressed.Bytes())
	corrupt[len(corrupt)-8] ^= 1
	var longName bytes.Buffer
	extended := tar.NewWriter(&longName)
	if err := extended.WriteHeader(&tar.Header{Name: strings.Repeat("n", 180), Mode: 0644, Format: tar.FormatPAX}); err != nil {
		t.Fatal(err)
	}
	if err := extended.Close(); err != nil {
		t.Fatal(err)
	}
	// One extended header and its payload, with the actual file header absent.
	danglingMetadata := longName.Bytes()[:1024]
	for _, data := range [][]byte{nil, archive.Bytes()[:512], archive.Bytes()[:archive.Len()-512], corrupt,
		danglingMetadata, append(bytes.Clone(archive.Bytes()), 'x')} {
		file := filepath.Join(t.TempDir(), "initrd")
		if err := os.WriteFile(file, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := seedWorkspace(file, bytes.NewReader(data), "test", defaultMemoryMiB); err == nil {
			t.Fatal("accepted incomplete or corrupt tar")
		}
	}
}

// Run the Go distribution's own image/png tests against its real testdata in
// an offline guest. Git tracks the package; an explicit build artifact supplies
// the Linux binary. A high-entropy data file puts the compressed seed over 8 MiB.
func TestSeededGoWorkspace(t *testing.T) {
	guest := os.Getenv("BRANCHES_GUEST")
	if guest == "" {
		t.Skip("set BRANCHES_GUEST for a real boot")
	}
	backend := os.Getenv("BRANCHES_BACKEND")
	if backend == "" {
		backend = defaultBackend
	}
	arch := "arm64"
	if strings.HasPrefix(backend, "amd64-") {
		arch = "amd64"
	}
	root := t.TempDir()
	repo := filepath.Join(root, "png")
	if err := os.CopyFS(repo, os.DirFS(filepath.Join(runtime.GOROOT(), "src", "image", "png"))); err != nil {
		t.Fatal(err)
	}
	run := func(cmd *exec.Cmd) {
		t.Helper()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", cmd.Path, err, out)
		}
	}
	testBin := filepath.Join(root, "png.test")
	build := exec.Command("go", "test", "-c", "-o", testBin, "image/png")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0")
	run(build)
	payload := make([]byte, 9<<20)
	if _, err := rand.New(rand.NewSource(481)).Read(payload); err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(payload))
	if err := os.WriteFile(filepath.Join(repo, "fixture.bin"), payload, 0644); err != nil {
		t.Fatal(err)
	}
	odd := "quote' space\nline\\tail"
	if err := os.WriteFile(filepath.Join(repo, odd), []byte("odd"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("fixture.bin", filepath.Join(repo, "current-fixture")); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) { t.Helper(); run(exec.Command("git", append([]string{"-C", repo}, args...)...)) }
	git("init", "-q")
	git("add", ".")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "PNG test fixtures")
	if err := os.WriteFile(filepath.Join(repo, "local-only"), []byte("untracked"), 0644); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(root, "workspace.tar.gz")
	git("archive", "--format=tar.gz", "--add-file="+testBin, "--output="+archive, "HEAD")
	st, err := os.Stat(archive)
	if err != nil || st.Size() <= 8<<20 {
		t.Fatalf("large fixture: %v %v", st, err)
	}
	h := harness{bin: filepath.Join(root, "branches"), dir: filepath.Join(root, "store")}
	run(exec.Command("go", "build", "-o", h.bin, "."))
	initArgs := []string{"init", "--kernel", filepath.Join(guest, "Image"), "--initrd", filepath.Join(guest, "initrd.gz"), "--backend", backend, "--workspace-tar", "-"}
	// A failed producer leaves the same store path available for a retry.
	bad := h.command(initArgs...)
	bad.Stdin = strings.NewReader("incomplete tar")
	if err := bad.Run(); err == nil {
		t.Fatal("incomplete stdin published a store")
	}
	if _, err := os.Stat(h.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("partial store", err)
	}
	f, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	init := h.command(initArgs...)
	init.Stdin = f
	start := time.Now()
	run(init)
	elapsed := millis(start)
	h.call(t, 0, "fork", "main", "candidate", "control")
	c := client.Client{Binary: h.bin, Store: h.dir}
	const tests = "./png.test -test.run '^Test(Reader|Writer|Interlaced)$'"
	reviewed, err := c.Review(context.Background(), "candidate", func(s *client.Session) error {
		check := "test ! -e local-only && test -x " + shellWord("./"+odd) + " && test -L current-fixture && echo '" + digest + "  current-fixture' | sha256sum -c - >/dev/null && echo prepared > review"
		if _, err := s.Exec(check); err != nil {
			return err
		}
		out, err := s.Trial("rm testdata/gray-gradient.png && ./png.test -test.run '^TestInterlaced$'")
		var failed *client.CommandError
		if !errors.As(err, &failed) || failed.Status != 1 || !bytes.Contains(out, []byte("FAIL: TestInterlaced")) {
			return fmt.Errorf("expected failed fixture trial: %q, %v", out, err)
		}
		out, err = s.Trial(tests)
		if err != nil || strings.TrimSpace(string(out)) != "PASS" {
			return fmt.Errorf("upstream PNG tests: %q, %v", out, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Adopt(context.Background(), "main", reviewed); err != nil {
		t.Fatal(err)
	}
	if h.call(t, 0, "turn", "main", "test -f review && "+tests).stdout != "PASS" {
		t.Fatal("adopted test state mismatch")
	}
	h.call(t, 0, "turn", "control", "test ! -e review && test -f testdata/gray-gradient.png")
	t.Logf("backend=%s go=%s compressed_bytes=%d initial_verified_checkpoint_ms=%.2f", backend, runtime.Version(), st.Size(), elapsed)
}
