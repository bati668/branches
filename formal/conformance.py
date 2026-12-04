"""Compare the production SQLite transition with the executable Lean specification."""
from contextlib import closing
from pathlib import Path
import sqlite3
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))
from branches import adopt, db, head, migrate


def database():
    conn = sqlite3.connect(":memory:")
    conn.execute("CREATE TABLE branches (id INTEGER PRIMARY KEY AUTOINCREMENT, "
                 "name TEXT NOT NULL UNIQUE, image TEXT NOT NULL)")
    conn.execute("INSERT INTO branches(name, image) VALUES ('main', '10.qcow2')")
    conn.commit()
    migrate(conn)
    migrate(conn)
    if head(conn, "main").fork_base is not None:
        raise RuntimeError("migration invented historical parentage")
    with conn:
        conn.execute("UPDATE branches SET revision=2 WHERE id=1")
    return conn


def compare(line):
    cid, rev, image, base, review, expected = line.split("\t")
    with closing(database()) as conn:
        candidate = "main" if cid == "1" else "child"
        if candidate != "main":
            with conn:
                conn.execute("INSERT INTO branches(id,name,image,revision,fork_base) VALUES (?,?,?,?,?)",
                             (int(cid), candidate, image + ".qcow2", int(rev), None if base == "-" else base))
        before = head(conn, "main")
        child_before = head(conn, candidate)
        try:
            actual = adopt(conn, "main", candidate, review)
        except ValueError:
            actual = "-"
        after = head(conn, "main")
        if actual != expected or after.receipt != (before.receipt if expected == "-" else expected):
            raise RuntimeError(f"SQLite transition disagrees with Lean: {line}")
        if after.fork_base != before.fork_base or (candidate != "main" and head(conn, candidate) != child_before):
            raise RuntimeError("adoption changed branch ancestry or child state")


def check_old_store():
    with tempfile.TemporaryDirectory() as tmp:
        store = Path(tmp)
        with closing(sqlite3.connect(store / "heads.db")) as old, old:
            old.execute("CREATE TABLE branches (id INTEGER PRIMARY KEY AUTOINCREMENT, "
                        "name TEXT NOT NULL UNIQUE, image TEXT NOT NULL)")
            old.executemany("INSERT INTO branches(name, image) VALUES (?, ?)",
                            [("main", "root.qcow2"), ("prior", "root.qcow2")])
        with closing(db(store)) as new, new:
            prior = head(new, "prior")
            if prior.image != "root.qcow2" or prior.revision != 0 or prior.fork_base is not None:
                raise RuntimeError("opening a legacy store changed its checkpoint or invented lineage")
            parent = head(new, "main")
            new.execute("INSERT INTO branches(name,image,revision,fork_base) VALUES (?,?,?,?)",
                        ("candidate", "tested.qcow2", 1, parent.receipt))
            receipt = head(new, "candidate").receipt
        with closing(sqlite3.connect(store / "heads.db")) as old, old:
            old.execute("UPDATE branches SET image='newer.qcow2' WHERE name='main'")
        with closing(db(store)) as new:
            if head(new, "main").revision != 1:
                raise RuntimeError("legacy writer did not advance the parent generation")
            try:
                adopt(new, "main", "candidate", receipt)
            except ValueError:
                return
            raise RuntimeError("adoption overwrote a legacy writer")


def main():
    cases = subprocess.check_output(["lean", "-DwarningAsError=true", "--run", "formal/Adopt.lean"],
                                    cwd=ROOT, text=True).splitlines()
    if not cases or not any(line.endswith("-") for line in cases) or not any(
            not line.endswith("-") for line in cases):
        raise RuntimeError("model produced no positive or no negative cases")
    check_old_store()
    for line in cases:
        compare(line)
    print(f"{len(cases)} Lean/SQLite cases agreed")


if __name__ == "__main__":
    main()
