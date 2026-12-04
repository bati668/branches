package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
)

const defaultBackend = "arm64-tcg"

// Each profile fixes the guest ABI and the arguments QEMU uses to construct it.
type machineProfile struct {
	arch, accel, machine, cpu, console string
}

func machineFor(backend string) (machineProfile, bool) {
	switch backend {
	case defaultBackend:
		return machineProfile{"aarch64", "tcg", "virt-9.1,gic-version=2", "cortex-a72", "ttyAMA0"}, true
	case "amd64-tcg", "amd64-kvm":
		accel := "tcg"
		if backend == "amd64-kvm" {
			accel = "kvm"
		}
		return machineProfile{"x86_64", accel, "microvm,isa-serial=on", "qemu64", "ttyS0"}, true
	default:
		return machineProfile{}, false
	}
}

const defaultMemoryMiB int64 = 192

func validMemoryMiB(n int64) bool { return n > 0 && n <= math.MaxInt64>>20 }

type vmRuntime struct {
	backend, version string
	memoryMiB        int64
	virtioExport     bool
}
type observedVM struct {
	arch, version string
	kvm           bool
	baseMemory    int64
}

// The versioned ARM machine remains compatible with the original store format.
// microvm has no versioned machine ABI, so an x86 resume requires the saved QEMU version.
func (r vmRuntime) accepts(o observedVM, resume bool) bool {
	p, ok := machineFor(r.backend)
	if !ok || !validMemoryMiB(r.memoryMiB) || o.baseMemory != r.memoryMiB<<20 ||
		o.arch != p.arch || o.kvm != (p.accel == "kvm") || o.version == "" {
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
		return vmRuntime{backend: defaultBackend, memoryMiB: defaultMemoryMiB}, nil
	}
	r := vmRuntime{memoryMiB: defaultMemoryMiB}
	var err error
	switch schema {
	case 2:
		err = db.QueryRow("SELECT backend,qemu_version FROM vm_runtime WHERE id=1").Scan(&r.backend, &r.version)
	case 3, 4:
		r.virtioExport = schema == 4
		err = db.QueryRow("SELECT backend,qemu_version,memory_mib FROM vm_runtime WHERE id=1").Scan(&r.backend, &r.version, &r.memoryMiB)
	default:
		return r, fmt.Errorf("unsupported store version: %d", schema)
	}
	if err != nil {
		return r, err
	}
	if _, ok := machineFor(r.backend); !ok || (schema == 2 && r.backend == defaultBackend) || r.version == "" || !validMemoryMiB(r.memoryMiB) {
		return r, errors.New("invalid checkpoint runtime")
	}
	return r, nil
}

func saveRuntime(db *sql.DB, r vmRuntime) error {
	if r.backend == defaultBackend && r.memoryMiB == defaultMemoryMiB && !r.virtioExport {
		return nil
	}
	return transaction(db, func(tx *sql.Tx) error {
		if r.memoryMiB != defaultMemoryMiB || r.virtioExport {
			if _, err := tx.Exec("CREATE TABLE vm_runtime (id INTEGER PRIMARY KEY CHECK(id=1), backend TEXT NOT NULL, qemu_version TEXT NOT NULL, memory_mib INTEGER NOT NULL CHECK(memory_mib > 0))"); err != nil {
				return err
			}
			if _, err := tx.Exec("INSERT INTO vm_runtime VALUES (1,?,?,?)", r.backend, r.version, r.memoryMiB); err != nil {
				return err
			}
			version := "PRAGMA user_version=3"
			if r.virtioExport {
				version = "PRAGMA user_version=4"
			}
			_, err := tx.Exec(version)
			return err
		}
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
	var memory struct {
		Base int64 `json:"base-memory"`
	}
	raw, err = v.qmp("query-memory-size-summary", nil)
	if err != nil {
		return observedVM{}, err
	}
	if err := json.Unmarshal(raw, &memory); err != nil {
		return observedVM{}, err
	}
	return observedVM{arch: target.Arch, version: version, kvm: *kvm.Enabled, baseMemory: memory.Base}, nil
}
