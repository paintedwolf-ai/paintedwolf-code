"""Identify the active EGL display's device through EGL_EXT_device_query."""
from __future__ import annotations

import ctypes
import json
import os
from pathlib import Path
import stat


def drm_device(info):
    if not stat.S_ISCHR(info.st_mode):
        return False
    sysdev = Path("/sys/dev/char") / f"{os.major(info.st_rdev)}:{os.minor(info.st_rdev)}"
    return (sysdev / "subsystem").resolve().name == "drm" and (sysdev / "device").exists()


def nvidia_devices():
    """Kernel device numbers for physical GPUs bound to the NVIDIA driver."""
    devices = set()
    for info in Path("/proc/driver/nvidia/gpus").glob("*/information"):
        try:
            fields = dict(line.split(":", 1) for line in info.read_text().splitlines() if ":" in line)
            minor = int(fields["Device Minor"])
            node = Path(f"/dev/nvidia{minor}").stat()
            if stat.S_ISCHR(node.st_mode) and os.minor(node.st_rdev) == minor:
                devices.add(node.st_rdev)
        except (KeyError, OSError, ValueError):
            continue
    return devices


def observe():
    egl = ctypes.CDLL("libEGL.so.1")
    handle, integer = ctypes.c_void_p, ctypes.c_int
    egl.eglGetProcAddress.argtypes = [ctypes.c_char_p]
    egl.eglGetProcAddress.restype = handle

    def function(name, result, *arguments):
        address = egl.eglGetProcAddress(name.encode())
        if not address:
            raise ValueError(f"missing EGL function {name}")
        return ctypes.CFUNCTYPE(result, *arguments)(address)

    # Select the active desktop API. A surfaceless implementation is insufficient.
    platforms = {"x11": 0x31D5, "wayland": 0x31D8}
    selected = os.environ.get("XDG_SESSION_TYPE", "").lower()
    if selected not in platforms:
        raise ValueError("graphical session platform is unknown")
    display = function("eglGetPlatformDisplay", handle, integer, handle, handle)(platforms[selected], None, None)
    if not display or not function("eglInitialize", integer, handle, handle, handle)(display, None, None):
        raise ValueError("active desktop EGL display unavailable")
    try:
        device = ctypes.c_ssize_t()
        query = function("eglQueryDisplayAttribEXT", integer, handle, integer, ctypes.POINTER(ctypes.c_ssize_t))
        if not query(display, 0x322C, ctypes.byref(device)) or not device.value:  # EGL_DEVICE_EXT
            raise ValueError("EGL display omitted its device")
        string = function("eglQueryDeviceStringEXT", ctypes.c_char_p, handle, integer)
        extensions = set((string(device.value, 0x3055) or b"").split())  # EGL_EXTENSIONS
        if b"EGL_MESA_device_software" in extensions:
            return {"kind": "software", "device": "EGL_MESA_device_software"}
        for extension, attribute in ((b"EGL_EXT_device_drm_render_node", 0x3377), (b"EGL_EXT_device_drm", 0x3233)):
            if extension in extensions:
                path = string(device.value, attribute)
                if path and drm_device(os.stat(path)):
                    return {"kind": "hardware", "device": os.fsdecode(path)}
        if b"EGL_NV_device_cuda" in extensions:
            cuda = ctypes.c_ssize_t()
            query_cuda = function("eglQueryDeviceAttribEXT", integer, handle, integer, ctypes.POINTER(ctypes.c_ssize_t))
            if query_cuda(device.value, 0x323A, ctypes.byref(cuda)) and cuda.value >= 0:
                return {"kind": "hardware", "device": f"CUDA:{cuda.value}"}
        raise ValueError("active EGL display has no corroborated hardware or software identity")
    finally:
        function("eglTerminate", integer, handle)(display)


if __name__ == "__main__":
    try:
        print(json.dumps(observe()))
    except (OSError, ValueError) as error:
        raise SystemExit(str(error)) from error
