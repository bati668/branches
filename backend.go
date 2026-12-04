package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

const defaultBackend = "arm64-tcg"

// Each profile fixes the guest ABI and the arguments QEMU uses to construct it.
type machineProfile struct {
	arch, accel, machine, cpu, console, block string
}

func machineFor(backend string) (machineProfile, bool) {
	switch backend {
	case defaultBackend:
		return machineProfile{"aarch64", "tcg", "virt-9.1,gic-version=2", "cortex-a72", "ttyAMA0", "virtio-blk-device"}, true
	case "amd64-tcg", "amd64-kvm":
		accel := "tcg"
		if backend == "amd64-kvm" {
			accel = "kvm"
		}
		return machineProfile{"x86_64", accel, "microvm,isa-serial=on", "qemu64", "ttyS0", "virtio-blk-device"}, true
	default:
		return machineProfile{}, false
	}
}

type vmRuntime struct{ backend, version string }
type observedVM struct {
	arch, version string
	kvm           bool
}

// The versioned ARM machine remains compatible with the original store format.
// microvm has no versioned machine ABI, so an x86 resume requires the saved QEMU version.
func (r vmRuntime) accepts(o observedVM, resume bool) bool {
	p, ok := machineFor(r.backend)
	if !ok || o.arch != p.arch || o.kvm != (p.accel == "kvm") || o.version == "" {
		return false
	}
	return !resume || r.backend == defaultBackend || r.version == o.version
}

func loadRuntime(db *sql.DB) (vmRuntime, error) {
	var schema int
	if err := db.QueryRow("PRAGMA user_version").Scan(&schema); err != nil {
		return vmRuntime{}, err
	}
	if schema == 1 {
		return vmRuntime{backend: defaultBackend}, nil
	}
	if schema != 2 {
		return vmRuntime{}, fmt.Errorf("unsupported store version: %d", schema)
	}
	var r vmRuntime
	if err := db.QueryRow("SELECT backend,qemu_version FROM vm_runtime WHERE id=1").Scan(&r.backend, &r.version); err != nil {
		return r, err
	}
	if _, ok := machineFor(r.backend); !ok || r.backend == defaultBackend || r.version == "" {
		return r, errors.New("invalid x86 checkpoint runtime")
	}
	return r, nil
}

func saveRuntime(db *sql.DB, r vmRuntime) error {
	if r.backend == defaultBackend {
		return nil
	}
	return transaction(db, func(tx *sql.Tx) error {
		if _, err := tx.Exec("CREATE TABLE vm_runtime (id INTEGER PRIMARY KEY CHECK(id=1), backend TEXT NOT NULL, qemu_version TEXT NOT NULL)"); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO vm_runtime VALUES (1,?,?)", r.backend, r.version); err != nil {
			return err
		}
		_, err := tx.Exec("PRAGMA user_version=2")
		return err
	})
}

func (v *vm) observe(version string) (observedVM, error) {
	var target struct {
		Arch string `json:"arch"`
	}
	raw, err := v.qmp("query-target", nil)
	if err != nil {
		return observedVM{}, err
	}
	if err := json.Unmarshal(raw, &target); err != nil {
		return observedVM{}, err
	}
	var kvm struct {
		Enabled *bool `json:"enabled"`
	}
	raw, err = v.qmp("query-kvm", nil)
	if err != nil {
		return observedVM{}, err
	}
	if err := json.Unmarshal(raw, &kvm); err != nil {
		return observedVM{}, err
	}
	if kvm.Enabled == nil {
		return observedVM{}, errors.New("missing QEMU KVM status")
	}
	return observedVM{arch: target.Arch, version: version, kvm: *kvm.Enabled}, nil
}
