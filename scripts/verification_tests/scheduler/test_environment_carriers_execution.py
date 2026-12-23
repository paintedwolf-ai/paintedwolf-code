"""Finding owned processes by environment across process image changes."""

import contextlib
import ctypes
import os
from pathlib import Path
import subprocess
import sys
import unittest
from unittest import mock

from verification_lifecycle import custody

ENTRY = "PW_TEST_PACKAGE_OWNER=1-abc"


def arguments(*environment):
    """A KERN_PROCARGS2 record: argc, executable path, argv, then the environment."""
    return ((1).to_bytes(4, "little") + b"/bin/sleep\0\0\0sleep\0"
            + b"".join(item.encode() + b"\0" for item in environment))


class FakeLibc:
    """sysctl answers for each pid: a record, or how its lookup fails."""

    def __init__(self, records):
        self.records = records

    def sysctl(self, mib, length, buffer, size, new, new_length):
        record = self.records.get(mib[2])
        if record in ("size-error", "empty") or (record == "read-error" and buffer is not None):
            return 0 if record == "empty" else -1
        if record is None:
            return -1
        if record == "read-error":
            size._obj.value = 64
            return 0
        if buffer is not None:
            ctypes.memmove(buffer, record, len(record))
        size._obj.value = len(record)
        return 0


@unittest.skipUnless(sys.platform == "linux", "Linux process environments")
class LinuxCarriersTests(unittest.TestCase):
    def test_only_complete_environment_records_authorize_custody(self):
        marker = os.fsencode(ENTRY)
        for prefix in (b"", b"HOME=/tmp\0"):
            for record in (marker, marker + b"0", b"X" + marker):
                data = prefix + record + b"\0"
                for end in range(len(prefix), len(data) + 1):
                    with mock.patch.object(Path, "read_bytes", return_value=data[:end]):
                        self.assertEqual(custody.carries(os.getpid(), ENTRY),
                                         record == marker and end == len(data), data[:end])

    def test_custody_survives_an_exec_between_open_and_read(self):
        before = "import os, sys; os.read(0, 1); os.execv(sys.executable, [sys.executable, *sys.argv[1:]])"
        after = "import os; os.write(1, b'ready'); os.read(0, 1)"
        command = [sys.executable, "-c", before, "-c", after]
        key, value = ENTRY.split("=")
        with subprocess.Popen(command, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                              env={**os.environ, key: value}) as child:
            path = Path(f"/proc/{child.pid}/environ")
            read = Path.read_bytes

            opened = False

            def read_during_exec(target):
                nonlocal opened
                if target != path or opened:
                    return read(target)
                opened = True
                with target.open("rb") as old:
                    child.stdin.write(b"x")
                    child.stdin.flush()
                    self.assertEqual(child.stdout.read(5), b"ready")
                    return old.read()

            with mock.patch.object(Path, "read_bytes", read_during_exec):
                self.assertIn(child.pid, custody.carriers(ENTRY))
            self.assertTrue(opened)
            self.assertTrue(custody.carries(child.pid, ENTRY))
            self.assertFalse(custody.carries(child.pid, ENTRY + "0"))


class DarwinCarriersTests(unittest.TestCase):
    @contextlib.contextmanager
    def darwin(self, libc, snapshot=()):
        with mock.patch.object(Path, "is_file", lambda path: False), \
                mock.patch.object(custody.sys, "platform", "darwin"), \
                mock.patch.object(custody, "_darwin_libc", return_value=libc), \
                mock.patch.object(custody, "_darwin_process_snapshot", return_value={pid: {} for pid in snapshot}):
            yield

    def test_only_a_process_whose_environment_holds_the_entry_carries_it(self):
        libc = FakeLibc({11: arguments("HOME=/x", ENTRY), 12: arguments("HOME=/x", ENTRY + "0"),
                         13: arguments(), 14: "size-error", 15: "empty", 16: "read-error"})
        with self.darwin(libc, snapshot=(11, 12, 13, 14, 15, 16)):
            self.assertEqual(custody.carriers(ENTRY), {11})
            self.assertTrue(custody.carries(11, ENTRY))
            for pid in (12, 13, 14, 15, 16):
                self.assertFalse(custody.carries(pid, ENTRY), pid)

    def test_without_the_process_interfaces_the_search_refuses(self):
        with self.darwin(None):
            with self.assertRaises(OSError):
                custody.carriers(ENTRY)
            self.assertFalse(custody.carries(11, ENTRY))
        with mock.patch.object(Path, "is_file", lambda path: False), \
                mock.patch.object(custody.sys, "platform", "linux"):
            with self.assertRaises(OSError):
                custody.carriers(ENTRY)


if __name__ == "__main__":
    unittest.main()
