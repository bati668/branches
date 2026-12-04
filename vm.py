"""A single private, offline ARM64 VM. Commands enter through its serial console."""
import base64
from contextlib import contextmanager
import json
import os
from pathlib import Path
import secrets
import socket
import subprocess
import sys
import threading
import time

OUTPUT_LIMIT = 1048576
FRAME_LIMIT = 2 * OUTPUT_LIMIT


class Lines:
    def __init__(self, channel):
        self.channel = channel
        self.buffer = bytearray()

    def read(self, deadline):
        while b"\n" not in self.buffer:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise TimeoutError("VM response deadline expired")
            self.channel.settimeout(remaining)
            chunk = self.channel.recv(65536)
            if not chunk:
                raise RuntimeError("VM disconnected")
            self.buffer.extend(chunk)
            if len(self.buffer) > FRAME_LIMIT:
                raise RuntimeError("VM response is too large")
        line, _, rest = self.buffer.partition(b"\n")
        self.buffer = rest
        return line.rstrip(b"\r")


class Guest:
    def __init__(self, serial, monitor, deadline):
        self.serial = serial
        self.console = Lines(serial)
        self.monitor = monitor
        self.replies = Lines(monitor)
        self.deadline = deadline

    def qmp(self, command, arguments=None):
        request = {"execute": command, "arguments": arguments or {}}
        self.monitor.sendall(json.dumps(request).encode() + b"\n")
        while True:
            reply = json.loads(self.replies.read(self.deadline))
            if "error" in reply:
                raise RuntimeError(reply["error"]["desc"])
            if "return" in reply:
                return reply["return"]

    def snapshot_command(self, command):
        message = self.qmp("human-monitor-command", {"command-line": command})
        if message.strip():
            raise RuntimeError(message.strip())

    def boot(self):
        while self.console.read(self.deadline) != b"AB_READY":
            pass

    def execute(self, script):
        payload = base64.b64encode(script.encode())
        if len(payload) > 65536:
            raise ValueError("command exceeds the 64 KiB encoded limit")
        token = secrets.token_hex(16).encode()
        self.serial.settimeout(max(0.001, self.deadline - time.monotonic()))
        self.serial.sendall(token + b" " + payload + b"\n")
        prefix = b"AB_RESULT " + token + b" "
        while True:
            response = self.console.read(self.deadline)
            if response.startswith(prefix):
                status, output = response[len(prefix):].split(b" ", 1)
                return int(status), base64.b64decode(output, validate=True)


@contextmanager
def machine(store, disk, resume, timeout, lease_fds=()):
    serial, serial_fd = socket.socketpair()
    monitor, monitor_fd = socket.socketpair()
    try:
        command = [
            "qemu-system-aarch64", "-machine", "virt-9.1,gic-version=2", "-accel", "tcg",
            "-cpu", "cortex-a72", "-m", "192M", "-smp", "1", "-nodefaults",
            "-display", "none", "-nic", "none", "-no-reboot", "-S",
            "-kernel", "Image", "-initrd", "initrd.gz",
            "-append", "console=ttyAMA0 quiet panic=-1 rdinit=/init",
            "-drive", f"if=none,id=state,format=qcow2,file={disk.name}",
            "-device", "virtio-blk-device,drive=state",
            "-chardev", f"socket,id=serial,fd={serial_fd.fileno()}", "-serial", "chardev:serial",
            "-chardev", f"socket,id=management,fd={monitor_fd.fileno()}",
            "-mon", "chardev=management,mode=control",
        ]
        fds = (serial_fd.fileno(), monitor_fd.fileno(), *lease_fds)
        supervisor = [sys.executable, str(Path(__file__).resolve()), ",".join(map(str, fds))]
        with subprocess.Popen(supervisor + command, cwd=store, stdin=subprocess.PIPE,
                              pass_fds=fds) as proc:
            serial_fd.close()
            monitor_fd.close()
            try:
                guest = Guest(serial, monitor, time.monotonic() + timeout)
                greeting = json.loads(guest.replies.read(guest.deadline))
                if "QMP" not in greeting:
                    raise RuntimeError("unexpected QMP greeting")
                guest.qmp("qmp_capabilities")
                if resume:
                    guest.snapshot_command("loadvm branch")
                guest.qmp("cont")
                if not resume:
                    guest.boot()
                yield guest
                guest.qmp("quit")
                proc.wait(timeout=5)
                if proc.returncode:
                    raise RuntimeError(f"QEMU exited with status {proc.returncode}")
            finally:
                if proc.poll() is None:
                    proc.stdin.close()
                    proc.wait(timeout=10)
    finally:
        for channel in serial, serial_fd, monitor, monitor_fd:
            channel.close()


def supervise():
    """The CLI owns the pipe writer. Its death must release the VM and its locks."""
    fds = tuple(map(int, sys.argv[1].split(",")))
    with subprocess.Popen(sys.argv[2:], stdin=subprocess.DEVNULL, pass_fds=fds) as qemu:
        for fd in fds:
            os.close(fd)

        def stop_on_disconnect():
            os.read(0, 1)
            if qemu.poll() is None:
                qemu.kill()

        threading.Thread(target=stop_on_disconnect, daemon=True).start()
        return qemu.wait()


if __name__ == "__main__":
    sys.exit(supervise())
