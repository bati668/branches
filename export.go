package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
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
			return verifyArchive(started, size, fmt.Sprintf("%x", hash.Sum(nil)), response)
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

func verifyArchive(started bool, size int64, digest string, response []byte) (archiveResult, error) {
	if !started || size <= 0 || strings.TrimSpace(string(response)) != digest+"  -" {
		return archiveResult{}, errors.New("guest archive digest mismatch")
	}
	return archiveResult{SHA256: digest, Bytes: size}, nil
}

// Device numbers depend on the machine and probe order. Select the named port.
const findExportPort = `port=""
for p in /sys/class/virtio-ports/*; do
  if test -r "$p/name" && test "$(cat "$p/name")" = org.branches.export && test -c "/dev/${p##*/}"; then
    port="/dev/${p##*/}"
    break
  fi
done
test -n "$port" || { echo 'org.branches.export not found'; exit 1; }`

const virtioArchiveScript = `set -eu
set -o pipefail
` + findExportPort + `
cd /work
tar -cf - . | gzip -1 | tee "$port" | sha256sum`

// Pump the raw channel while the guest is running. After QEMU exits the last
// peer descriptor is closed and EOF delimits its bytes, including queued data.
func receiveVirtioArchive(out io.Writer, deadline time.Time, run func(*os.File) ([]byte, error)) (archiveResult, error) {
	conn, peer, err := channel()
	if err != nil {
		return archiveResult{}, err
	}
	defer conn.Close()
	defer peer.Close()
	if err := conn.SetReadDeadline(deadline); err != nil {
		return archiveResult{}, err
	}
	type received struct {
		size   int64
		digest string
		err    error
	}
	done := make(chan received, 1)
	go func() {
		hash := sha256.New()
		n, err := io.Copy(io.MultiWriter(out, hash), conn)
		conn.Close()
		done <- received{n, fmt.Sprintf("%x", hash.Sum(nil)), err}
	}()
	response, runErr := run(peer)
	peer.Close()
	if runErr != nil {
		conn.Close()
	}
	data := <-done
	// A guest failure closes the reader deliberately. Preserve a genuine
	// local transfer failure (for example a full output disk) alongside it.
	if runErr != nil && errors.Is(data.err, net.ErrClosed) {
		return archiveResult{}, runErr
	}
	if err := errors.Join(runErr, data.err); err != nil {
		return archiveResult{}, err
	}
	return verifyArchive(true, data.size, data.digest, response)
}

func selectExportTransport(hasVirtio bool, request string) (bool, error) {
	switch request {
	case "auto":
		return hasVirtio, nil
	case "console":
		return false, nil
	case "virtio":
		if !hasVirtio {
			return false, errors.New("checkpoint has no virtio export device")
		}
		return true, nil
	default:
		return false, fmt.Errorf("unknown export route %q", request)
	}
}

func exportWorkspace(dir string, db *sql.DB, name, at, dest, via string, timeout, wait time.Duration) (archiveResult, error) {
	if at == "" {
		return archiveResult{}, errors.New("export requires a generation receipt")
	}
	return writeArchive(dest, func(out io.Writer) (archiveResult, error) {
		profile, err := loadRuntime(db)
		if err != nil {
			return archiveResult{}, err
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		deadline, _ := ctx.Deadline()
		var result archiveResult
		bulk, err := selectExportTransport(profile.virtioExport, via)
		if err != nil {
			return archiveResult{}, err
		}
		if bulk {
			result, err = receiveVirtioArchive(out, deadline, func(port *os.File) ([]byte, error) {
				var response []byte
				_, err := editWorkspace(ctx, dir, db, name, at, wait, port, func(v *vm) (bool, error) {
					status, data, err := v.execute(virtioArchiveScript)
					if err == nil && status != 0 {
						err = fmt.Errorf("guest archive exited %d: %s", status, strings.TrimSpace(string(data)))
					}
					response = data
					return false, err
				})
				return response, err
			})
		} else {
			_, err = editWorkspace(ctx, dir, db, name, at, wait, nil, func(v *vm) (bool, error) {
				var err error
				result, err = v.streamWorkspace(out)
				return false, err
			})
		}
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
