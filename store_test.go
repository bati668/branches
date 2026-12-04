package main

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func execSQL(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}
func mustHead(t *testing.T, db *sql.DB, name string) head {
	t.Helper()
	h, err := lookup(db, name)
	if err != nil {
		t.Fatal(err)
	}
	return h
}
func TestLegacyStore(t *testing.T) {
	dir := t.TempDir()
	legacy, err := sql.Open("sqlite3", filepath.Join(dir, "heads.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	execSQL(t, legacy, originalSchema)
	execSQL(t, legacy, "INSERT INTO branches(name,image) VALUES ('main','root.qcow2'),('prior','root.qcow2')")
	db, err := openStore(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	old := mustHead(t, db, "prior")
	if old.image != "root.qcow2" || old.revision != 0 || old.base.Valid {
		t.Fatal("legacy head changed", old)
	}
	if err = fork(db, "main", []string{"child"}); err != nil {
		t.Fatal(err)
	}
	c, err := commitTurn(context.Background(), db, mustHead(t, db, "child"), "tested.qcow2")
	if err != nil {
		t.Fatal(err)
	}
	execSQL(t, legacy, "UPDATE branches SET image='newer.qcow2' WHERE name='main'")
	if mustHead(t, db, "main").revision != 1 {
		t.Fatal("legacy update ignored")
	}
	if _, err = adopt(db, "main", "child", c.receipt()); err == nil {
		t.Fatal("overwrote legacy writer")
	}
}
func TestLeanConformance(t *testing.T) {
	if os.Getenv("BRANCHES_LEAN") == "" {
		t.Skip("set BRANCHES_LEAN=1 with the pinned Lean on PATH")
	}
	data, err := exec.Command("lean", "-DwarningAsError=true", "--run", "formal/Adopt.lean").CombinedOutput()
	if err != nil {
		t.Fatalf("Lean: %v\n%s", err, data)
	}
	db, err := openStore(t.TempDir(), "10.qcow2")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	passed, rejected := 0, 0
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 6 {
			t.Fatal("unexpected Lean case", line)
		}
		execSQL(t, db, "DELETE FROM branches")
		execSQL(t, db, "INSERT INTO branches(id,name,image,revision) VALUES(1,'main','10.qcow2',2)")
		child := "main"
		if f[0] != "1" {
			child = "child"
			var base any
			if f[3] != "-" {
				base = f[3]
			}
			execSQL(t, db, "INSERT INTO branches(id,name,revision,image,fork_base) VALUES(?,?,?,?,?)", f[0], child, f[1], f[2]+".qcow2", base)
		}
		p, c := mustHead(t, db, "main"), mustHead(t, db, child)
		result, err := adopt(db, "main", child, f[4])
		after := mustHead(t, db, "main")
		if f[5] == "-" {
			rejected++
			var rejection adoptionRejected
			if !errors.As(err, &rejection) || after != p {
				t.Fatalf("rejection disagrees: %s", line)
			}
		} else {
			passed++
			if err != nil || result.receipt() != f[5] || after != result || after.base != p.base {
				t.Fatalf("acceptance disagrees: %s (%v)", line, err)
			}
		}
		if child != "main" && mustHead(t, db, child) != c {
			t.Fatal("rewrote candidate")
		}
	}
	if passed == 0 || rejected == 0 {
		t.Fatal("missing positive or negative reference cases")
	}
	t.Logf("%d Lean/SQLite cases agreed", passed+rejected)
}
