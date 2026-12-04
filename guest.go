package main

import (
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
	"path/filepath"
)

//go:embed demo/guest-init
var initScript []byte

type guestAsset struct{ name, path, sha string }

var guestAssets = []guestAsset{
	{"kernel", "releases/aarch64/netboot/vmlinuz-virt", "ebf299aa6829b15166008db24b076ac0a8b3e778c72ed66be488742aaf05d741"},
	{"busybox.apk", "main/aarch64/busybox-static-1.37.0-r21.apk", "0abd6363fa000084690b08e3df5500c3ea890a641d6807666c06ad2b0fa60541"},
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
		if err = runTool("curl", "-fsSL", "--retry", "2", "https://dl-cdn.alpinelinux.org/alpine/v3.22/"+a.path, "-o", source); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	data, err := os.ReadFile(source)
	if err != nil {
		return "", err
	}
	if fmt.Sprintf("%x", sha256.Sum256(data)) != a.sha {
		return "", fmt.Errorf("unexpected SHA-256 for %s", source)
	}
	if source != path {
		if err = os.Rename(source, path); err != nil {
			return "", err
		}
	}
	return path, nil
}
func initRAMFS(busybox []byte) ([]byte, error) {
	type entry struct {
		name string
		mode int
		data []byte
	}
	var entries []entry
	for _, n := range []string{"bin", "dev", "proc", "sys", "tmp"} {
		entries = append(entries, entry{n, 040755, nil})
	}
	entries = append(entries, entry{"bin/busybox", 0100755, busybox}, entry{"init", 0100755, initScript}, entry{"TRAILER!!!", 0, nil})
	var archive bytes.Buffer
	align := func() {
		for archive.Len()%4 != 0 {
			archive.WriteByte(0)
		}
	}
	for i, e := range entries {
		archive.WriteString("070701")
		for _, field := range []int{i + 1, e.mode, 0, 0, 1, 0, len(e.data), 0, 0, 0, 0, len(e.name) + 1, 0} {
			fmt.Fprintf(&archive, "%08x", field)
		}
		archive.WriteString(e.name)
		archive.WriteByte(0)
		align()
		archive.Write(e.data)
		align()
	}
	var out bytes.Buffer
	z := gzip.NewWriter(&out)
	if _, err := archive.WriteTo(z); err != nil {
		return nil, err
	}
	if err := z.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
func buildGuest(output, cache string) error {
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
	for _, a := range guestAssets {
		if _, err := asset(cache, a); err != nil {
			return err
		}
	}
	kernel, err := os.ReadFile(filepath.Join(cache, "kernel"))
	if err != nil {
		return err
	}
	if len(kernel) < 16 {
		return errors.New("invalid kernel header")
	}
	offset, size := uint64(binary.LittleEndian.Uint32(kernel[8:])), uint64(binary.LittleEndian.Uint32(kernel[12:]))
	if offset+size > uint64(len(kernel)) {
		return errors.New("invalid kernel payload length")
	}
	z, err := gzip.NewReader(bytes.NewReader(kernel[offset : offset+size]))
	if err != nil {
		return err
	}
	image, err := io.ReadAll(z)
	z.Close()
	if err != nil {
		return err
	}
	busybox, err := exec.Command("bsdtar", "-xOf", filepath.Join(cache, "busybox.apk"), "bin/busybox.static").Output()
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
	if err = os.WriteFile(filepath.Join(output, "Image"), image, 0644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(output, "initrd.gz"), initrd, 0644)
}
