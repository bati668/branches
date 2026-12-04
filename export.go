package main

import (
	"bufio"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type archiveResult struct {
	Receipt string `json:"receipt"`
	SHA256  string `json:"sha256"`
	Bytes   int64  `json:"bytes"`
}

// Keep the archive outside the ordinary command result (which is limited to
// 1 MiB). tee and the hash reader share a FIFO, so no guest-side tar is staged.
const archiveScript = `set -eu
set -o pipefail
cd /work
tmp=$(mktemp -d /run/branches-export.XXXXXX)
trap 'rm -rf "$tmp"' EXIT
mkfifo "$tmp/hash"
sha256sum < "$tmp/hash" > "$tmp/digest" &
hasher=$!
echo %s > /dev/console
tar -cf - . | gzip -1 | tee "$tmp/hash" | base64 -w 3072 > /dev/console
wait "$hasher"
cat "$tmp/digest"`

func (v *vm) streamWorkspace(out io.Writer) (archiveResult, error) {
	id, err := randomID()
	if err != nil {
		return archiveResult{}, err
	}
	begin := "AB_ARCHIVE " + id
	cmd := fmt.Sprintf(archiveScript, shellWord(begin))
	result, err := v.startCommand(cmd)
	if err != nil {
		return archiveResult{}, err
	}
	return receiveArchive(v.lines, begin, result, out)
}

func receiveArchive(lines *bufio.Scanner, begin, result string, out io.Writer) (archiveResult, error) {
	hash := sha256.New()
	dst := io.MultiWriter(out, hash)
	var size int64
	started := false
	for lines.Scan() {
		line := lines.Text()
		if strings.HasPrefix(line, result) {
			status, response, err := decodeResult(strings.TrimPrefix(line, result))
			if err != nil {
				return archiveResult{}, err
			}
			if status != 0 {
				return archiveResult{}, fmt.Errorf("guest archive exited %d: %s", status, strings.TrimSpace(string(response)))
			}
			digest := fmt.Sprintf("%x", hash.Sum(nil))
			if !started || size == 0 || strings.TrimSpace(string(response)) != digest+"  -" {
				return archiveResult{}, errors.New("guest archive digest mismatch")
			}
			return archiveResult{SHA256: digest, Bytes: size}, nil
		}
		if !started {
			started = line == begin
			continue
		}
		b, err := base64.StdEncoding.Strict().DecodeString(line)
		if err != nil {
			return archiveResult{}, fmt.Errorf("invalid guest archive frame: %w", err)
		}
		n, err := dst.Write(b)
		if err != nil {
			return archiveResult{}, err
		}
		size += int64(n)
	}
	if err := lines.Err(); err != nil {
		return archiveResult{}, err
	}
	return archiveResult{}, io.ErrUnexpectedEOF
}

func exportWorkspace(dir string, db *sql.DB, name, at, dest string, timeout, wait time.Duration) (archiveResult, error) {
	if at == "" {
		return archiveResult{}, errors.New("export requires a generation receipt")
	}
	return writeArchive(dest, func(out io.Writer) (archiveResult, error) {
		var result archiveResult
		_, err := editWorkspace(dir, db, name, at, time.Now().Add(timeout), wait, func(v *vm) (bool, error) {
			var err error
			result, err = v.streamWorkspace(out)
			return false, err
		})
		if errors.Is(err, errHeadMoved) {
			return archiveResult{}, errors.New("requested receipt is no longer the branch head")
		}
		result.Receipt = at
		return result, err
	})
}

func writeArchive(dest string, stream func(io.Writer) (archiveResult, error)) (archiveResult, error) {
	if _, err := os.Lstat(dest); err == nil {
		return archiveResult{}, fmt.Errorf("output already exists: %s", dest)
	} else if !os.IsNotExist(err) {
		return archiveResult{}, err
	}
	parent := filepath.Dir(dest)
	f, err := os.CreateTemp(parent, ".branches-export-*")
	if err != nil {
		return archiveResult{}, err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	result, err := stream(f)
	if err != nil {
		return archiveResult{}, err
	}
	if err := f.Sync(); err != nil {
		return archiveResult{}, err
	}
	if err := f.Close(); err != nil {
		return archiveResult{}, err
	}
	// Linking within the destination directory atomically publishes the complete
	// file only if nobody else has claimed its name.
	if err := os.Link(f.Name(), dest); err != nil {
		return archiveResult{}, err
	}
	if err := syncPath(parent); err != nil {
		return archiveResult{}, fmt.Errorf("archive linked at %s but directory sync failed: %w", dest, err)
	}
	return result, nil
}
