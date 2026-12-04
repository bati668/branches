package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExportConformance(t *testing.T) {
	if os.Getenv("BRANCHES_LEAN") == "" {
		t.Skip("set BRANCHES_LEAN=1 with Lean on PATH")
	}
	raw, err := exec.Command("lean", "-DwarningAsError=true", "--run", "formal/Export.lean").CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var began, ok, match, occupied bool
		var n int
		var want string
		if _, err := fmt.Sscan(line, &began, &n, &ok, &match, &occupied, &want); err != nil {
			t.Fatal(line, err)
		}
		var wire strings.Builder
		if began {
			wire.WriteString("BEGIN\n")
		}
		data := bytes.Repeat([]byte("a"), n)
		for i := 0; i < n; i += 3 {
			fmt.Fprintln(&wire, base64.StdEncoding.EncodeToString(data[i:i+3]))
		}
		digest := fmt.Sprintf("%x  -\n", sha256.Sum256(data))
		if !match {
			digest = "different  -\n"
		}
		status := 0
		if !ok {
			status = 1
		}
		fmt.Fprintf(&wire, "RESULT %d %s\n", status, base64.StdEncoding.EncodeToString([]byte(digest)))
		dest := filepath.Join(t.TempDir(), "review.tar.gz")
		if occupied {
			if err := os.WriteFile(dest, []byte("previous"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		result, err := writeArchive(dest, func(w io.Writer) (archiveResult, error) {
			return receiveArchive(bufio.NewScanner(strings.NewReader(wire.String())), "BEGIN", "RESULT ", w)
		})
		if (err == nil) != (want == "new") || seen[line] {
			t.Fatalf("decision for %s: %v", line, err)
		}
		seen[line] = true
		got, readErr := os.ReadFile(dest)
		switch want {
		case "new":
			if readErr != nil || !bytes.Equal(got, data) || result.Bytes != int64(n) {
				t.Fatal(line, result, readErr)
			}
		case "absent":
			if !errors.Is(readErr, os.ErrNotExist) {
				t.Fatal(line, readErr)
			}
		case "previous":
			if readErr != nil || string(got) != "previous" {
				t.Fatal(line, readErr)
			}
		default:
			t.Fatal(line)
		}
	}
	if len(seen) != 48 {
		t.Fatal("missing export cases", len(seen))
	}
}

func TestExportPublication(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "out.tar.gz")
	for _, wire := range []string{"BEGIN\nYWFh\n", "BEGIN\ninvalid-base64\n", "BEGIN\nYWFh\nRESULT invalid\n"} {
		_, err := writeArchive(dest, func(w io.Writer) (archiveResult, error) {
			return receiveArchive(bufio.NewScanner(strings.NewReader(wire)), "BEGIN", "RESULT ", w)
		})
		if err == nil {
			t.Fatal("published incomplete transfer")
		}
		files, err := os.ReadDir(dir)
		if err != nil || len(files) != 0 {
			t.Fatalf("partial output: %v %v", files, err)
		}
	}
	ready := make(chan struct{}, 2)
	release := make(chan struct{})
	done := make(chan error, 2)
	for _, data := range []string{"first", "second"} {
		go func() {
			_, err := writeArchive(dest, func(w io.Writer) (archiveResult, error) {
				_, err := io.WriteString(w, data)
				ready <- struct{}{}
				<-release
				return archiveResult{}, err
			})
			done <- err
		}()
	}
	<-ready
	<-ready
	close(release)
	a, b := <-done, <-done
	if (a == nil) == (b == nil) {
		t.Fatal("expected one published archive", a, b)
	}
	got, err := os.ReadFile(dest)
	if err != nil || (string(got) != "first" && string(got) != "second") {
		t.Fatal(string(got), err)
	}
}

func TestReviewedWorkspaceExport(t *testing.T) {
	guest := os.Getenv("BRANCHES_GUEST")
	if guest == "" {
		t.Skip("set BRANCHES_GUEST to exercise a real VM")
	}
	backend := os.Getenv("BRANCHES_BACKEND")
	if backend == "" {
		backend = defaultBackend
	}
	root := t.TempDir()
	h := harness{bin: filepath.Join(root, "branches"), dir: filepath.Join(root, "store")}
	if out, err := exec.Command("go", "build", "-o", h.bin, ".").CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	h.call(t, 0, "init", "--backend", backend, "--kernel", filepath.Join(guest, "Image"), "--initrd", filepath.Join(guest, "initrd.gz"))
	h.call(t, 0, "fork", "main", "empty")
	previous := h.call(t, 0, "head", "main").stdout
	spec := "set -e; mkdir empty; ln -s binary link; dd if=/dev/urandom of=binary bs=65536 count=17 2>/dev/null; chmod 755 binary; sha256sum binary"
	review := h.call(t, 0, "turn", "--metrics", "main", spec)
	var turn turnResult
	if err := json.Unmarshal([]byte(review.stderr), &turn); err != nil || turn.Receipt == nil {
		t.Fatal(turn, err)
	}
	dest := filepath.Join(root, "accepted.tar.gz")
	before := h.images(t)
	start := time.Now()
	export := h.call(t, 0, "--timeout", "180", "export", "main", "--at", *turn.Receipt, dest)
	elapsed := millis(start)
	var meta archiveResult
	if err := json.Unmarshal([]byte(export.stdout), &meta); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(dest)
	if err != nil || len(b) <= 1<<20 || meta.Bytes != int64(len(b)) || meta.Receipt != *turn.Receipt || meta.SHA256 != fmt.Sprintf("%x", sha256.Sum256(b)) {
		t.Fatal(meta, len(b), err)
	}
	z, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	reader := tar.NewReader(z)
	found := map[string]bool{}
	for {
		member, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		n := strings.TrimSuffix(strings.TrimPrefix(member.Name, "./"), "/")
		switch n {
		case "binary":
			digest := sha256.New()
			if _, err := io.Copy(digest, reader); err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(review.stdout, fmt.Sprintf("%x  binary", digest.Sum(nil))) || member.Mode&0111 == 0 {
				t.Fatal("changed binary or permissions", member)
			}
		case "link":
			if member.Typeflag != tar.TypeSymlink || member.Linkname != "binary" {
				t.Fatal(member)
			}
		case "empty":
			if member.Typeflag != tar.TypeDir {
				t.Fatal(member)
			}
		}
		found[n] = true
	}
	if !found["binary"] || !found["empty"] || !found["link"] {
		t.Fatal(found)
	}
	if got := h.call(t, 0, "head", "main").stdout; got != *turn.Receipt || before != h.images(t) {
		t.Fatal("export changed store state", got)
	}
	stale := filepath.Join(root, "stale.tar.gz")
	r := h.call(t, 1, "export", "main", "--at", previous, stale)
	if !strings.Contains(r.stderr, "no longer the branch head") {
		t.Fatal(r)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("published stale output", err)
	}
	t.Logf("backend=%s verified_export_bytes=%d cli_ms=%.2f", backend, len(b), elapsed)
	// Stop the export's private QEMU at launch, after the receipt check and
	// image copy. Reuse the branch name before letting that VM produce bytes.
	h.call(t, 0, "fork", "main", "pinned")
	at := h.call(t, 0, "head", "pinned").stdout
	profile, _ := machineFor(backend)
	exe := "qemu-system-" + profile.arch
	real, err := exec.LookPath(exe)
	if err != nil {
		t.Fatal(err)
	}
	ready, release := filepath.Join(root, "selected"), filepath.Join(root, "release")
	wrapper := "#!/bin/sh\n: > \"$SELECTED\"\nwhile [ ! -e \"$RELEASE\" ]; do sleep 0.05; done\nexec \"$REAL_QEMU\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(root, exe), []byte(wrapper), 0700); err != nil {
		t.Fatal(err)
	}
	pinned := filepath.Join(root, "pinned.tar.gz")
	cmd := h.command("--timeout", "180", "export", "pinned", "--at", at, pinned)
	cmd.Env = append(os.Environ(), "PATH="+root+string(os.PathListSeparator)+os.Getenv("PATH"), "SELECTED="+ready, "RELEASE="+release, "REAL_QEMU="+real)
	var diagnostics bytes.Buffer
	cmd.Stderr = &diagnostics
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			os.WriteFile(release, nil, 0600)
			cmd.Process.Kill()
			cmd.Wait()
		}
	})
	end := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("export never reached QEMU launch")
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.call(t, 0, "drop", "pinned")
	h.call(t, 0, "fork", "empty", "pinned")
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err, diagnostics.String())
	}
	st, err := os.Stat(pinned)
	if err != nil || st.Size() <= 1<<20 {
		t.Fatal("export selected the empty replacement", st, err)
	}
	h.call(t, 1, "export", "pinned", "--at", at, stale)
	h.call(t, 0, "turn", "pinned", "test ! -e binary")
}
