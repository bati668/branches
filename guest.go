package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
)

//go:embed demo/guest-init
var initScript []byte

type guestAsset struct{ name, path, sha string }

var arm64Assets = []guestAsset{
	{"kernel", "releases/aarch64/netboot-3.22.8/vmlinuz-virt", "ebf299aa6829b15166008db24b076ac0a8b3e778c72ed66be488742aaf05d741"},
	{"busybox.apk", "main/aarch64/busybox-static-1.37.0-r21.apk", "0abd6363fa000084690b08e3df5500c3ea890a641d6807666c06ad2b0fa60541"},
}

var amd64Assets = []guestAsset{
	{"amd64-kernel", "releases/x86_64/netboot-3.22.8/vmlinuz-virt", "8ce908a8cb28d55adcacacf8a16609fa400e07a8826f0084ae5b13b8cb91b9ab"},
	{"amd64-busybox.apk", "main/x86_64/busybox-static-1.37.0-r21.apk", "e2a8dd5f0d83411b35cb0d6940e160d43060e8687379757ef9f7ad610955f99b"},
}

const goGuestVersion = "go1.26.11"

var goGuestSHA = map[string]string{
	"arm64": "6c2f29b458b5add0835f18b776f69c8881a6d88428f1484a6da55755e620757e",
	"amd64": "9849f4e04ee35303714e34fbc3ac8ab44ea3e448a95aa182f91e3b9b79c710ec",
}

func asset(cache string, a guestAsset) (string, error) {
	path := filepath.Join(cache, a.name)
	source := path
	if _, err := os.Stat(path); os.IsNotExist(err) {
		f, err := os.CreateTemp(cache, "download-")
		if err != nil {
			return "", err
		}
		source = f.Name()
		f.Close()
		defer os.Remove(source)
		url := a.path
		if !strings.HasPrefix(url, "https://") {
			url = "https://dl-cdn.alpinelinux.org/alpine/v3.22/" + url
		}
		if err = runTool("curl", "-fsSL", "--retry", "2", url, "-o", source); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	download, err := os.Open(source)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	_, err = io.Copy(hash, download)
	download.Close()
	if err != nil {
		return "", err
	}
	if fmt.Sprintf("%x", hash.Sum(nil)) != a.sha {
		return "", fmt.Errorf("unexpected SHA-256 for %s", source)
	}
	if source != path {
		if err = os.Rename(source, path); err != nil {
			return "", err
		}
	}
	return path, nil
}

// newc entries each start on a four-byte boundary. Stream file contents so
// repo-sized inputs need not fit into the builder's memory.
type cpioWriter struct {
	out io.Writer
	ino uint32
}

func (w *cpioWriter) entry(name string, mode uint32, size int64, data io.Reader) error {
	if size < 0 || size > 0xffffffff {
		return fmt.Errorf("newc entry %q is too large", name)
	}
	w.ino++
	var header bytes.Buffer
	header.WriteString("070701")
	for _, field := range []uint32{w.ino, mode, 0, 0, 1, 0, uint32(size), 0, 0, 0, 0, uint32(len(name) + 1), 0} {
		fmt.Fprintf(&header, "%08x", field)
	}
	header.WriteString(name)
	header.WriteByte(0)
	var zeros [3]byte
	header.Write(zeros[:(-header.Len())&3])
	if _, err := header.WriteTo(w.out); err != nil {
		return err
	}
	if size != 0 {
		if _, err := io.CopyN(w.out, data, size); err != nil {
			return err
		}
	}
	_, err := w.out.Write(zeros[:(-size)&3])
	return err
}

func initRAMFS(busybox []byte) ([]byte, error) {
	type entry struct {
		name string
		mode uint32
		data []byte
	}
	var entries []entry
	for _, n := range []string{"bin", "dev", "proc", "sys", "tmp"} {
		entries = append(entries, entry{n, 040755, nil})
	}
	entries = append(entries, entry{"bin/busybox", 0100755, busybox}, entry{"init", 0100755, initScript}, entry{"TRAILER!!!", 0, nil})
	var out bytes.Buffer
	z := gzip.NewWriter(&out)
	w := cpioWriter{out: z}
	for _, e := range entries {
		if err := w.entry(e.name, e.mode, int64(len(e.data)), bytes.NewReader(e.data)); err != nil {
			return nil, err
		}
	}
	if err := z.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// Write a second initramfs member from the checksum-pinned Linux distribution.
func writeGoSDK(out io.Writer, archive string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	z := gzip.NewWriter(out)
	w := cpioWriter{out: z}
	for _, name := range []string{"usr", "usr/local"} {
		if err := w.entry(name, 0040755, 0, nil); err != nil {
			return err
		}
	}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := strings.TrimSuffix(h.Name, "/")
		if (name != "go" && !strings.HasPrefix(name, "go/")) || path.Clean(name) != name {
			return fmt.Errorf("invalid Go distribution path %q", h.Name)
		}
		mode := uint32(0100644)
		switch h.Typeflag {
		case tar.TypeDir:
			mode = 0040755
		case tar.TypeReg:
			if h.Mode&0111 != 0 {
				mode = 0100755
			}
		default:
			return fmt.Errorf("unsupported Go distribution entry %q", h.Name)
		}
		if err := w.entry("usr/local/"+name, mode, h.Size, tr); err != nil {
			return err
		}
	}
	if err := w.entry("TRAILER!!!", 0, 0, nil); err != nil {
		return err
	}
	return z.Close()
}

func buildGuest(output, cache, arch string, goSDK bool) error {
	assets := arm64Assets
	switch arch {
	case "arm64":
	case "amd64":
		assets = amd64Assets
	default:
		return fmt.Errorf("unsupported guest architecture %q", arch)
	}
	if cache == "" {
		dir, err := os.MkdirTemp("", "branches-assets-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		cache = dir
	}
	if err := os.MkdirAll(cache, 0755); err != nil {
		return err
	}
	for _, a := range assets {
		if _, err := asset(cache, a); err != nil {
			return err
		}
	}
	image, err := os.ReadFile(filepath.Join(cache, assets[0].name))
	if err != nil {
		return err
	}
	if arch == "arm64" {
		if len(image) < 16 {
			return errors.New("invalid kernel header")
		}
		offset, size := uint64(binary.LittleEndian.Uint32(image[8:])), uint64(binary.LittleEndian.Uint32(image[12:]))
		if offset+size > uint64(len(image)) {
			return errors.New("invalid kernel payload length")
		}
		z, err := gzip.NewReader(bytes.NewReader(image[offset : offset+size]))
		if err != nil {
			return err
		}
		image, err = io.ReadAll(z)
		z.Close()
		if err != nil {
			return err
		}
	}
	busybox, err := exec.Command("bsdtar", "-xOf", filepath.Join(cache, assets[1].name), "bin/busybox.static").Output()
	if err != nil {
		return fmt.Errorf("extract busybox: %w", err)
	}
	initrd, err := initRAMFS(busybox)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(output, 0755); err != nil {
		return err
	}
	if goSDK {
		name := goGuestVersion + ".linux-" + arch + ".tar.gz"
		archive, err := asset(cache, guestAsset{name, "https://dl.google.com/go/" + name, goGuestSHA[arch]})
		if err != nil {
			return err
		}
		f, err := os.CreateTemp(output, ".initrd-*")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		defer f.Close()
		if _, err := f.Write(initrd); err != nil {
			return err
		}
		if err := writeGoSDK(f, archive); err != nil {
			return err
		}
		if err := f.Chmod(0644); err != nil {
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(output, "Image"), image, 0644); err != nil {
			return err
		}
		return os.Rename(f.Name(), filepath.Join(output, "initrd.gz"))
	}
	if err = os.WriteFile(filepath.Join(output, "Image"), image, 0644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(output, "initrd.gz"), initrd, 0644)
}
