"""Run offline Linux tool calls on durable, lazily forked VM branches."""
import argparse
from contextlib import closing, contextmanager
from dataclasses import dataclass
import fcntl
import json
import os
from pathlib import Path
from typing import Optional
import re
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import time
import uuid

from vm import machine


def checkpoint():
    return uuid.uuid4().hex + ".qcow2"


def db(store):
    # mode=rw avoids creating an empty database on a typo.
    conn = sqlite3.connect((store / "heads.db").as_uri() + "?mode=rw", uri=True,
                           isolation_level="IMMEDIATE", timeout=10)
    try:
        migrate(conn)
    except BaseException:
        conn.close()
        raise
    return conn


def migrate(conn):
    version = conn.execute("PRAGMA user_version").fetchone()[0]
    if version == 1:
        return
    with conn:
        conn.execute("BEGIN IMMEDIATE")
        version = conn.execute("PRAGMA user_version").fetchone()[0]
        if version == 0:
            conn.execute("ALTER TABLE branches ADD COLUMN revision INTEGER NOT NULL DEFAULT 0")
            conn.execute("ALTER TABLE branches ADD COLUMN fork_base TEXT")
            # Earlier CLI versions only update the image. Count those writes as new generations.
            conn.execute("""CREATE TRIGGER legacy_revision AFTER UPDATE OF image ON branches
                WHEN OLD.image <> NEW.image AND OLD.revision = NEW.revision
                BEGIN UPDATE branches SET revision = OLD.revision + 1 WHERE id = NEW.id; END""")
            conn.execute("PRAGMA user_version=1")
        elif version != 1:
            raise ValueError(f"unsupported store version: {version}")


@dataclass(frozen=True)
class Head:
    id: int
    revision: int
    image: str
    fork_base: Optional[str]

    @property
    def receipt(self):
        return f"{self.id}:{self.revision}:{self.image}"


def head(conn, branch):
    row = conn.execute("SELECT id, revision, image, fork_base FROM branches WHERE name=?",
                       (branch,)).fetchone()
    if not row:
        raise ValueError(f"unknown branch: {branch}")
    return Head(*row)


def adopt(conn, target_name, candidate_name, receipt):
    with conn:
        conn.execute("BEGIN IMMEDIATE")
        target = head(conn, target_name)
        candidate = head(conn, candidate_name)
        if receipt != candidate.receipt:
            raise ValueError("candidate changed since review")
        if candidate.id == target.id or candidate.fork_base != target.receipt:
            raise ValueError("candidate was not forked from the current target head")
        if candidate.revision == 0:
            raise ValueError("candidate has no committed turn")
        conn.execute("UPDATE branches SET image=?, revision=revision+1 WHERE id=?",
                     (candidate.image, target.id))
        adopted = head(conn, target_name)
    return adopted.receipt


def valid_name(name):
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_.-]{0,95}", name):
        raise argparse.ArgumentTypeError(f"invalid branch name: {name}")
    return name


def sync(path):
    fd = os.open(path, os.O_RDONLY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def initialize(args):
    store = args.store
    if store.exists():
        raise ValueError(f"store already exists: {store}")
    store.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=store.parent) as staging:
        work = Path(staging) / "store"
        work.mkdir(mode=0o700)
        shutil.copyfile(args.kernel, work / "Image")
        shutil.copyfile(args.initrd, work / "initrd.gz")
        disk = work / checkpoint()
        subprocess.run(["qemu-img", "create", "-q", "-f", "qcow2", str(disk), "32M"], check=True)
        with machine(work, disk, False, args.timeout) as guest:
            guest.qmp("stop")
            guest.snapshot_command("savevm branch")
        (work / "locks").mkdir()
        (work / "locks" / "gc").touch()
        for i in range(args.max_active):
            (work / "locks" / f"slot-{i}").touch()
        with closing(sqlite3.connect(work / "heads.db")) as conn, conn:
            conn.execute("CREATE TABLE branches (id INTEGER PRIMARY KEY AUTOINCREMENT,"
                         " name TEXT NOT NULL UNIQUE, image TEXT NOT NULL)")
            conn.execute("INSERT INTO branches(name, image) VALUES ('main', ?)", (disk.name,))
        with closing(sqlite3.connect(work / "heads.db")) as conn:
            migrate(conn)
        for file in work.iterdir():
            sync(file)
        sync(work)
        work.rename(store)
        sync(store.parent)


def fork(args):
    start = time.perf_counter()
    with closing(db(args.store)) as conn, conn:
        conn.execute("BEGIN IMMEDIATE")
        source = head(conn, args.source)
        conn.executemany("INSERT INTO branches(name, image, fork_base) VALUES (?, ?, ?)",
                         [(n, source.image, source.receipt) for n in args.names])
    return {"forked": len(args.names), "transaction_ms": millis(start)}


def copy_image(source, target):
    command = ["cp", "-c"] if sys.platform == "darwin" else ["cp", "--reflink=auto"]
    subprocess.run(command + [str(source), str(target)], check=True)


def millis(start):
    return round((time.perf_counter() - start) * 1000, 2)


@contextmanager
def lease(store):
    # One host file lock per execution slot. Sleeping branches own no slot.
    for path in sorted((store / "locks").glob("slot-*")):
        with path.open() as slot:
            try:
                fcntl.flock(slot, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                continue
            yield slot.fileno()
            return
    raise RuntimeError("all execution slots are busy; retry later")


@contextmanager
def image_lock(store, mode):
    with (store / "locks" / "gc").open() as lock:
        fcntl.flock(lock, mode)
        yield lock.fileno()


def collect(store):
    with image_lock(store, fcntl.LOCK_EX), closing(db(store)) as conn:
        live = {row[0] for row in conn.execute("SELECT DISTINCT image FROM branches")}
        count = 0
        for path in store.glob("*.qcow2"):
            if re.fullmatch(r"[0-9a-f]{32}\.qcow2", path.name) and path.name not in live:
                path.unlink()
                count += 1
        return count


def turn(args):
    store = args.store
    start = time.perf_counter()
    with lease(store) as slot, image_lock(store, fcntl.LOCK_SH) as lock, closing(db(store)) as conn:
        previous = head(conn, args.name)
        image = store / checkpoint()
        published = False
        try:
            copy_image(store / previous.image, image)
            with machine(store, image, True, args.timeout, (slot, lock)) as guest:
                status, output = guest.execute(args.command)
                response_ms = millis(start)
                if status == 0:
                    guest.qmp("stop")
                    guest.snapshot_command("delvm branch")
                    guest.snapshot_command("savevm branch")
            if status == 0:
                sync(image)
                sync(store)
                with conn:
                    updated = conn.execute(
                        "UPDATE branches SET image=?, revision=revision+1 "
                        "WHERE id=? AND revision=? AND image=?",
                        (image.name, previous.id, previous.revision, previous.image))
                    if updated.rowcount != 1:
                        raise RuntimeError("branch changed during this turn; retry from its new head")
                    committed_head = head(conn, args.name)
                published = True
            sys.stdout.buffer.write(output)
            sys.stdout.buffer.flush()
            if args.metrics:
                report = {"guest_response_ms": response_ms, "turn_total_ms": millis(start),
                          "committed": published,
                          "receipt": committed_head.receipt if published else None}
                print(json.dumps(report), file=sys.stderr)
            return status
        finally:
            if not published and not conn.execute("SELECT 1 FROM branches WHERE image=? LIMIT 1",
                                                  (image.name,)).fetchone():
                image.unlink(missing_ok=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--store", type=Path, default=Path(".branches"))
    parser.add_argument("--timeout", type=int, default=60, help="VM operation deadline in seconds")
    commands = parser.add_subparsers(dest="action", required=True)
    init = commands.add_parser("init")
    init.add_argument("--kernel", type=Path, required=True)
    init.add_argument("--initrd", type=Path, required=True)
    init.add_argument("--max-active", type=int, default=4, help="maximum simultaneous turns")
    branch = commands.add_parser("fork")
    branch.add_argument("source", type=valid_name)
    branch.add_argument("names", type=valid_name, nargs="+")
    run = commands.add_parser("turn")
    run.add_argument("--metrics", action="store_true")
    run.add_argument("name", type=valid_name)
    run.add_argument("command")
    inspect = commands.add_parser("head", help="print the current generation receipt")
    inspect.add_argument("name", type=valid_name)
    accept = commands.add_parser("adopt", help="adopt a reviewed child checkpoint")
    accept.add_argument("target", type=valid_name)
    accept.add_argument("candidate", type=valid_name)
    accept.add_argument("--at", required=True, metavar="RECEIPT")
    drop = commands.add_parser("drop", help="discard branch names")
    drop.add_argument("names", type=valid_name, nargs="+")
    commands.add_parser("list")
    commands.add_parser("gc", help="delete images no branch references")
    args = parser.parse_args()
    args.store = args.store.resolve()
    if args.timeout < 1:
        parser.error("--timeout must be positive")
    if args.action == "init" and not 1 <= args.max_active <= 256:
        parser.error("--max-active must be between 1 and 256")
    try:
        if args.action == "init":
            initialize(args)
        elif args.action == "fork":
            print(json.dumps(fork(args)))
        elif args.action == "turn":
            return turn(args)
        elif args.action == "head":
            with closing(db(args.store)) as conn:
                print(head(conn, args.name).receipt)
        elif args.action == "adopt":
            with closing(db(args.store)) as conn:
                print(adopt(conn, args.target, args.candidate, args.at))
        elif args.action == "drop":
            with closing(db(args.store)) as conn, conn:
                conn.execute("BEGIN IMMEDIATE")
                for name in args.names:
                    if not conn.execute("DELETE FROM branches WHERE name=?", (name,)).rowcount:
                        raise ValueError(f"unknown branch: {name}")
        elif args.action == "gc":
            print(json.dumps({"deleted": collect(args.store)}))
        else:
            with closing(db(args.store)) as conn:
                for name, image in conn.execute("SELECT name, image FROM branches ORDER BY name"):
                    print(f"{name}\t{image}")
    except (OSError, RuntimeError, ValueError, sqlite3.Error, subprocess.SubprocessError) as err:
        print(f"agent-branches: {err}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
