package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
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

func TestExportRouteConformance(t *testing.T) {
	if os.Getenv("BRANCHES_LEAN") == "" {
		t.Skip("set BRANCHES_LEAN=1 with Lean on PATH")
	}
	raw, err := exec.Command("lean", "-DwarningAsError=true", "--run", "formal/ExportRoute.lean").CombinedOutput()
	if err != nil {
		t.Fatalf("Lean: %v\n%s", err, raw)
	}
	seen := map[string]bool{}
	for _, row := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var available bool
		var requested, want string
		if _, err := fmt.Sscan(row, &available, &requested, &want); err != nil {
			t.Fatal(row, err)
		}
		use, err := selectExportTransport(available, requested)
		got := "console"
		if err != nil {
			got = "reject"
		} else if use {
			got = "virtio"
		}
		if got != want || seen[row] {
			t.Fatal(row, got)
		}
		seen[row] = true
	}
	if len(seen) != 8 {
		t.Fatal("missing transport cases", len(seen))
	}
}

func TestVirtioTransferIntegrity(t *testing.T) {
	data := bytes.Repeat([]byte{255, 0, 10, 13, 26}, 1<<17)
	valid := []byte(fmt.Sprintf("%x  -\n", sha256.Sum256(data)))
	for _, tc := range []struct {
		name          string
		body, receipt []byte
		failure       error
		ok            bool
	}{
		{"raw binary", data, valid, nil, true},
		{"truncated", data[:len(data)-1], valid, nil, false},
		{"extra bytes", append(bytes.Clone(data), 0), valid, nil, false},
		{"missing receipt", data, nil, nil, false},
		{"empty stream", nil, []byte(fmt.Sprintf("%x  -\n", sha256.Sum256(nil))), nil, false},
		{"guest failed", data, valid, errors.New("guest failed"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "result.tar.gz")
			result, err := writeArchive(dest, func(w io.Writer) (archiveResult, error) {
				return receiveVirtioArchive(w, time.Now().Add(5*time.Second), func(fd *os.File) ([]byte, error) {
					if _, err := fd.Write(tc.body); err != nil {
						return nil, err
					}
					return tc.receipt, tc.failure
				})
			})
			if (err == nil) != tc.ok {
				t.Fatal(err)
			}
			body, readErr := os.ReadFile(dest)
			if tc.ok {
				if readErr != nil || !bytes.Equal(body, data) || result.Bytes != int64(len(data)) {
					t.Fatal(result, readErr)
				}
			} else if !errors.Is(readErr, os.ErrNotExist) {
				t.Fatal("partial archive published", readErr)
			}
		})
	}
}

type failingExportWriter struct{ err error }

func (w failingExportWriter) Write([]byte) (int, error) { return 0, w.err }

func TestVirtioOutputFailure(t *testing.T) {
	outErr := errors.New("output disk full")
	// Exceed the socket buffer so the peer observes the reader's shutdown.
	_, err := receiveVirtioArchive(failingExportWriter{outErr}, time.Now().Add(5*time.Second), func(peer *os.File) ([]byte, error) {
		_, sendErr := peer.Write(make([]byte, 2<<20))
		return nil, sendErr
	})
	if !errors.Is(err, outErr) {
		t.Fatalf("lost output failure: %v", err)
	}
}

func TestVirtioExport(t *testing.T) {
	guest := os.Getenv("BRANCHES_GUEST")
	if guest == "" {
		t.Skip("set BRANCHES_GUEST to compare real transports")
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
	h.call(t, 0, "init", "--backend", backend, "--kernel", filepath.Join(guest, "Image"), "--initrd", filepath.Join(guest, "initrd.gz"), "--export-transport", "virtio")
	var info struct {
		Transport string `json:"export_transport"`
	}
	if err := json.Unmarshal([]byte(h.call(t, 0, "info").stdout), &info); err != nil || info.Transport != "virtio" {
		t.Fatal(info, err)
	}
	makeBlob := func(blocks int) (string, string) {
		t.Helper()
		cmd := fmt.Sprintf("dd if=/dev/urandom of=blob bs=65536 count=%d 2>/dev/null && sha256sum blob", blocks)
		r := h.call(t, 0, "turn", "--metrics", "main", cmd)
		var turn turnResult
		if err := json.Unmarshal([]byte(r.stderr), &turn); err != nil || turn.Receipt == nil {
			t.Fatal(turn, err)
		}
		return *turn.Receipt, strings.Fields(r.stdout)[0]
	}
	run := func(at, via, digest string, bytesExpected int64) (float64, archiveResult) {
		t.Helper()
		dest := filepath.Join(t.TempDir(), "result.tar.gz")
		start := time.Now()
		r := h.call(t, 0, "--timeout", "180", "export", "main", "--at", at, "--via", via, dest)
		elapsed := millis(start)
		var meta archiveResult
		if err := json.Unmarshal([]byte(r.stdout), &meta); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(dest)
		if err != nil || meta.Receipt != at || int64(len(b)) != meta.Bytes || meta.SHA256 != fmt.Sprintf("%x", sha256.Sum256(b)) {
			t.Fatal(meta, err)
		}
		z, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		defer z.Close()
		tr := tar.NewReader(z)
		for {
			h, err := tr.Next()
			if err != nil {
				t.Fatalf("blob missing or unreadable: %v", err)
			}
			if h.Name != "./blob" {
				continue
			}
			hash := sha256.New()
			n, err := io.Copy(hash, tr)
			if err != nil || n != bytesExpected || fmt.Sprintf("%x", hash.Sum(nil)) != digest {
				t.Fatal("blob mismatch", n, err)
			}
			break
		}
		return elapsed, meta
	}
	at, digest := makeBlob(17)
	before := h.images(t)
	var times [2][]float64
	var meta archiveResult
	for pair := 0; pair < 3; pair++ {
		for j := 0; j < 2; j++ {
			i := (pair + j) % 2
			via := []string{"console", "auto"}[i]
			elapsed, result := run(at, via, digest, 17*65536)
			if meta.Bytes != 0 && result != meta {
				t.Fatalf("routes returned different archives: %+v %+v", meta, result)
			}
			meta = result
			times[i] = append(times[i], elapsed)
		}
	}
	if h.call(t, 0, "head", "main").stdout != at || h.images(t) != before {
		t.Fatal("read-only exports changed checkpoint state")
	}
	console, _ := quantiles(times[0])
	bulk, _ := quantiles(times[1])
	t.Logf("backend=%s pairs=3 compressed_bytes=%d console_cli_ms_p50=%.2f virtio_cli_ms_p50=%.2f", backend, meta.Bytes, console, bulk)
	at, digest = makeBlob(129)
	elapsed, meta := run(at, "virtio", digest, 129*65536)
	t.Logf("backend=%s large_virtio_bytes=%d cli_ms=%.2f", backend, meta.Bytes, elapsed)
	h.call(t, 0, "fork", "main", "no-driver")
	h.call(t, 0, "turn", "no-driver", "mount -t tmpfs none /sys/class/virtio-ports")
	hidden := h.call(t, 0, "head", "no-driver").stdout
	dest := filepath.Join(root, "missing-port.tar.gz")
	fail := h.call(t, 1, "export", "no-driver", "--at", hidden, dest)
	if !strings.Contains(fail.stderr, "org.branches.export not found") {
		t.Fatal(fail)
	}
	if _, err := os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("published after missing port", err)
	}
}
