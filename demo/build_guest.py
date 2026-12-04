"""Build the example ARM64 Linux guest from two pinned Alpine downloads."""
import argparse
import gzip
import hashlib
import io
from pathlib import Path
import struct
import subprocess
import tempfile

ALPINE = "https://dl-cdn.alpinelinux.org/alpine/v3.22/"
ASSETS = {
    "kernel": ("releases/aarch64/netboot/vmlinuz-virt",
               "ebf299aa6829b15166008db24b076ac0a8b3e778c72ed66be488742aaf05d741"),
    "busybox.apk": ("main/aarch64/busybox-static-1.37.0-r21.apk",
                    "0abd6363fa000084690b08e3df5500c3ea890a641d6807666c06ad2b0fa60541"),
}


def initramfs(busybox):
    init = Path(__file__).with_name("guest-init").read_bytes()
    entries = [(path, 0o040755, b"") for path in ("bin", "dev", "proc", "sys", "tmp")]
    entries.extend([("bin/busybox", 0o100755, busybox), ("init", 0o100755, init),
                    ("TRAILER!!!", 0, b"")])
    archive = io.BytesIO()
    for ino, (name, mode, data) in enumerate(entries, 1):
        fields = (ino, mode, 0, 0, 1, 0, len(data), 0, 0, 0, 0, len(name) + 1, 0)
        archive.write(("070701" + "".join(f"{n:08x}" for n in fields)).encode())
        archive.write(name.encode() + b"\0")
        archive.write(b"\0" * (-archive.tell() % 4))
        archive.write(data)
        archive.write(b"\0" * (-archive.tell() % 4))
    return gzip.compress(archive.getvalue(), mtime=0)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output", type=Path)
    parser.add_argument("--cache", type=Path, help="directory of verified or downloadable inputs")
    args = parser.parse_args()
    args.output.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory() as tmp:
        cache = args.cache or Path(tmp)
        cache.mkdir(parents=True, exist_ok=True)
        for name, (url, digest) in ASSETS.items():
            target = cache / name
            if not target.exists():
                subprocess.run(["curl", "-fsSL", ALPINE + url, "-o", str(target)], check=True)
            if hashlib.sha256(target.read_bytes()).hexdigest() != digest:
                raise SystemExit(f"Unexpected SHA-256 for {target}. Use the pinned Alpine artifact.")
        kernel = (cache / "kernel").read_bytes()
        offset, size = struct.unpack_from("<II", kernel, 8)
        image = gzip.decompress(kernel[offset:offset + size])
        busybox = subprocess.check_output(["bsdtar", "-xOf", str(cache / "busybox.apk"),
                                           "bin/busybox.static"])
        (args.output / "Image").write_bytes(image)
        (args.output / "initrd.gz").write_bytes(initramfs(busybox))


if __name__ == "__main__":
    main()
