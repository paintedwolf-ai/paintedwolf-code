#!/usr/bin/python3
"""Forward native protocol frames and log allocation facts without model inputs or outputs."""
import ctypes
import json
import os
from pathlib import Path
import struct
import subprocess
import sys
import time

root = Path(__file__).resolve().parent
binary = str(root / "calibration-nativegen")
if "--inventory" in sys.argv or "--measure-only" in sys.argv:
    os.execv(binary, [binary, *sys.argv[1:]])

def frame(stream):
    length = stream.read(4)
    if len(length) != 4:
        return b""
    size, = struct.unpack("<I", length)
    if size > 8 << 20:
        raise ValueError("oversized frame")
    data = stream.read(size)
    if len(data) != size:
        raise EOFError("partial frame")
    return length + data

# The rusage_info_v0 prefix of libproc.h ends with physical footprint.
class Usage(ctypes.Structure):
    _fields_ = [("uuid", ctypes.c_char * 16)] + [(name, ctypes.c_uint64) for name in
        ("user", "system", "wakeups", "interrupt_wakeups", "pageins", "wired", "resident", "footprint", "start", "exit")]

libproc = ctypes.CDLL("/usr/lib/libproc.dylib")
proc = subprocess.Popen([binary, *sys.argv[1:]], stdin=subprocess.PIPE, stdout=subprocess.PIPE)
try:
    with (root / "metrics.jsonl").open("a", buffering=1) as record:
        while True:
            request = frame(sys.stdin.buffer)
            if not request:
                break
            cmd = json.loads(request[4:])["command"]
            proc.stdin.write(request)
            proc.stdin.flush()
            response = frame(proc.stdout)
            if not response:
                break
            reply = json.loads(response[4:])
            result = reply.get("result", {})
            observation = {"time": time.time(), "pid": proc.pid, "method": cmd["method"], "status": reply["status"],
                           "memory": reply.get("memory"), "plan": result.get("plan")}
            usage = Usage()
            if libproc.proc_pid_rusage(proc.pid, 0, ctypes.byref(usage)) == 0:
                observation["physical_footprint_bytes"] = usage.footprint
            if "context_tokens" in cmd:
                observation["window"] = cmd["context_tokens"]
            if "progress" in result:
                progress = result["progress"]
                for key in ("processed_prompt_tokens", "generated_tokens", "stop_reason"):
                    observation[key] = progress.get(key)
            record.write(json.dumps(observation) + "\n")
            sys.stdout.buffer.write(response)
            sys.stdout.buffer.flush()
            if cmd["method"] == "shutdown" and reply["status"] == "ok":
                break
finally:
    proc.stdin.close()
    exit_code = proc.wait()

if exit_code:
    sys.exit(exit_code if exit_code > 0 else 128 - exit_code)
