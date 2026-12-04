package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// Both the expanded boot image and the guest workload must fit in this RAM.
const guestMemoryMiB = 192

type workspaceBudget struct {
	dst  io.Writer
	left int64
}

func (b *workspaceBudget) Write(p []byte) (int, error) {
	if int64(len(p)) > b.left {
		return 0, fmt.Errorf("expanded workspace layer exceeds %d MiB of guest RAM", guestMemoryMiB)
	}
	n, err := b.dst.Write(p)
	b.left -= int64(n)
	return n, err
}

// Do not clean away parent components. Every member stays below the staging root.
func workspaceName(raw string) (string, error) {
	if strings.HasPrefix(raw, "/") || strings.ContainsRune(raw, 0) || raw == "" {
		return "", fmt.Errorf("invalid workspace path %q", raw)
	}
	var parts []string
	for _, part := range strings.Split(raw, "/") {
		switch part {
		case "", ".":
			continue
		case "..":
			return "", fmt.Errorf("parent component in workspace path %q", raw)
		}
		if len(part) > 255 {
			return "", fmt.Errorf("workspace path component too long: %q", part)
		}
		parts = append(parts, part)
	}
	name := strings.Join(parts, "/")
	if len("work/")+len(name) >= 4096 {
		return "", fmt.Errorf("workspace path too long: %q", raw)
	}
	return name, nil
}

func shellWord(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }

type workspaceLayer struct {
	cpio   cpioWriter
	root   string
	kinds  map[string]byte
	checks bytes.Buffer
	hashes bytes.Buffer
}

func (l *workspaceLayer) directory(name string) error {
	if kind, exists := l.kinds[name]; exists {
		if kind != tar.TypeDir {
			return fmt.Errorf("workspace directory %q conflicts with a file or symlink", name)
		}
		return nil
	}
	l.kinds[name] = tar.TypeDir
	word := shellWord("./" + name)
	fmt.Fprintf(&l.checks, "test -d %s\ntest ! -L %s\n", word, word)
	return l.cpio.entry(l.root+"/"+name, 0040755, 0, nil)
}

func (l *workspaceLayer) member(h *tar.Header, contents io.Reader) error {
	name, err := workspaceName(h.Name)
	if err != nil {
		return err
	}
	if name == "" {
		if h.Typeflag == tar.TypeDir {
			return nil
		}
		return errors.New("workspace root must be a directory")
	}
	if len(l.root)+1+len(name) >= 4096 {
		return fmt.Errorf("workspace path too long: %q", name)
	}
	for i := range len(name) {
		if name[i] == '/' {
			if err := l.directory(name[:i]); err != nil {
				return err
			}
		}
	}
	if h.Typeflag == tar.TypeDir {
		return l.directory(name)
	}
	if _, exists := l.kinds[name]; exists {
		return fmt.Errorf("duplicate or conflicting workspace member %q", name)
	}
	l.kinds[name] = h.Typeflag
	word := shellWord("./" + name)
	switch h.Typeflag {
	case tar.TypeReg:
		mode := uint32(0100644)
		fmt.Fprintf(&l.checks, "test -f %s\ntest ! -L %s\n", word, word)
		if h.Mode&0111 != 0 {
			mode = 0100755
			fmt.Fprintf(&l.checks, "test -x %s\n", word)
		} else {
			fmt.Fprintf(&l.checks, "test ! -x %s\n", word)
		}
		hash := sha256.New()
		if err := l.cpio.entry(l.root+"/"+name, mode, h.Size, io.TeeReader(contents, hash)); err != nil {
			return err
		}
		if strings.ContainsAny(name, "\r\n\\") {
			fmt.Fprintf(&l.checks, "digest=$(sha256sum < %s)\ntest \"${digest%%%% *}\" = %x\n", word, hash.Sum(nil))
		} else {
			fmt.Fprintf(&l.hashes, "%x  ./%s\n", hash.Sum(nil), name)
		}
		return nil
	case tar.TypeSymlink:
		if h.Linkname == "" || len(h.Linkname) >= 4096 || strings.ContainsRune(h.Linkname, 0) {
			return fmt.Errorf("invalid symlink target for %q", name)
		}
		fmt.Fprintf(&l.checks, "test -L %s\ntest \"$(readlink %s && printf x)\" = %s\n", word, word, shellWord(h.Linkname+"\nx"))
		return l.cpio.entry(l.root+"/"+name, 0120777, int64(len(h.Linkname)), strings.NewReader(h.Linkname))
	default:
		return fmt.Errorf("unsupported tar member type %d for %q", h.Typeflag, name)
	}
}

// archive/tar signals a valid two-block terminator with its own io.EOF.
// Substitute an error at physical end-of-input so a truncated archive cannot
// be accepted, including one ending in extended metadata for a missing member.
type missingTarTrailer struct{}

func (missingTarTrailer) Read([]byte) (int, error) {
	return 0, errors.New("incomplete workspace tar trailer")
}

// Write a second compressed newc archive to the private boot image. Linux
// expands concatenated initramfs members during boot. The host extracts none.
func seedWorkspace(initrd string, input io.Reader, id string) (string, error) {
	src := bufio.NewReader(input)
	magic, err := src.Peek(2)
	if err != nil {
		return "", fmt.Errorf("read workspace archive: %w", err)
	}
	var stream io.Reader = src
	if bytes.Equal(magic, []byte{0x1f, 0x8b}) {
		gz, err := gzip.NewReader(src)
		if err != nil {
			return "", err
		}
		defer gz.Close()
		stream = gz
	}
	file, err := os.OpenFile(initrd, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return "", err
	}
	defer file.Close()
	z := gzip.NewWriter(file)
	budget := workspaceBudget{dst: z, left: guestMemoryMiB << 20}
	// A fresh staging root avoids following any links in a custom base image's
	// /work during kernel unpack. Move entries only after checking its contents.
	base := ".branches-seed-" + id
	layer := workspaceLayer{cpio: cpioWriter{out: &budget}, root: base + "/tree", kinds: make(map[string]byte)}
	if err := layer.cpio.entry(base, 0040700, 0, nil); err != nil {
		return "", err
	}
	if err := layer.cpio.entry(layer.root, 0040755, 0, nil); err != nil {
		return "", err
	}
	layer.checks.WriteString(`set -eu
test -d /work && test ! -L /work || { echo 'workspace needs a real /work directory'; exit 1; }
for item in /work/* /work/.[!.]* /work/..?*; do
  if test -e "$item" || test -L "$item"; then echo 'workspace needs an empty /work'; exit 1; fi
done
`)
	fmt.Fprintf(&layer.checks, "cd /%s\n", layer.root)
	layer.checks.WriteString(`for item in * .[!.]* ..?*; do
  if test -e "./$item" || test -L "./$item"; then mv "./$item" /work/; fi
done
cd /work
`)
	tr := tar.NewReader(io.MultiReader(stream, missingTarTrailer{}))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		if h.Typeflag != tar.TypeXGlobalHeader {
			if err := layer.member(h, tr); err != nil {
				return "", err
			}
			if int64(layer.checks.Len()+layer.hashes.Len()) > budget.left {
				return "", fmt.Errorf("workspace and verification data exceed %d MiB of guest RAM", guestMemoryMiB)
			}
		}
	}
	// Consume blocking padding and the gzip checksum. A second tar following
	// the terminator is ambiguous and must not silently disappear.
	var tail [8192]byte
	for {
		n, err := stream.Read(tail[:])
		if len(bytes.Trim(tail[:n], "\x00")) != 0 {
			return "", errors.New("unexpected data after workspace tar")
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
	}
	if layer.hashes.Len() != 0 {
		fmt.Fprintf(&layer.checks, "sha256sum -c /%s/hashes >/dev/null\n", base)
		if err := layer.cpio.entry(base+"/hashes", 0100600, int64(layer.hashes.Len()), &layer.hashes); err != nil {
			return "", err
		}
	}
	if err := layer.cpio.entry(base+"/check", 0100600, int64(layer.checks.Len()), &layer.checks); err != nil {
		return "", err
	}
	if err := layer.cpio.entry("TRAILER!!!", 0, 0, nil); err != nil {
		return "", err
	}
	if err := z.Close(); err != nil {
		return "", err
	}
	if err := file.Close(); err != nil {
		return "", err
	}
	return "sh /" + base + "/check && rm -r /" + base, nil
}
