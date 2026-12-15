"""Exercise EGL device query and kernel DRM/NVIDIA device corroboration."""
from __future__ import annotations

import ctypes
import os
from pathlib import Path
import stat
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from scripts.linux_release import graphics_device


class GraphicsDeviceTests(unittest.TestCase):
    def test_drm_device_checks_character_mode_and_sysfs_subsystem(self):
        self.assertFalse(graphics_device.drm_device(SimpleNamespace(st_mode=stat.S_IFREG | 0o644, st_rdev=0)))
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            drm_subsys = root / "drm"
            drm_subsys.mkdir()
            sysdev = root / "226:128"
            sysdev.mkdir()
            (sysdev / "subsystem").symlink_to(drm_subsys)
            (sysdev / "device").mkdir()
            info = SimpleNamespace(st_mode=stat.S_IFCHR | 0o660, st_rdev=os.makedev(226, 128))
            original_path = graphics_device.Path

            def fake_path(arg):
                if arg == "/sys/dev/char":
                    return root
                return original_path(arg)

            with patch.object(graphics_device, "Path", side_effect=fake_path):
                self.assertTrue(graphics_device.drm_device(info))
                (sysdev / "device").rmdir()
                self.assertFalse(graphics_device.drm_device(info))

    def test_nvidia_devices_corroborates_proc_minor_against_char_node(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            gpu0 = root / "0000:01:00.0"
            gpu0.mkdir()
            (gpu0 / "information").write_text("Model: Fixture GPU\nDevice Minor: 0\n")
            gpu_bad = root / "0000:02:00.0"
            gpu_bad.mkdir()
            (gpu_bad / "information").write_text("Model: Broken\nDevice Minor: not-an-int\n")
            dev_stat = SimpleNamespace(st_mode=stat.S_IFCHR | 0o666, st_rdev=os.makedev(195, 0))
            original_path = graphics_device.Path

            class FakeDevPath:
                def stat(self):
                    return dev_stat

            def fake_path(arg):
                if arg == "/proc/driver/nvidia/gpus":
                    return root
                if arg == "/dev/nvidia0":
                    return FakeDevPath()
                return original_path(arg)

            with patch.object(graphics_device, "Path", side_effect=fake_path):
                self.assertEqual(graphics_device.nvidia_devices(), {dev_stat.st_rdev})

    def _run_observe(self, session_type, *, extensions=b"", strings=None, cuda_id=None,
                     display=1, init_ok=1, query_device_ok=1, device_handle=42, missing_fn=None):
        terminated = []
        strings = dict(strings or {})
        strings.setdefault(0x3055, extensions)

        def egl_get_platform_display(platform, native, attribs):
            return display

        def egl_initialize(dpy, major, minor):
            return init_ok

        def egl_query_display_attrib(dpy, attr, out_ptr):
            if query_device_ok:
                out_ptr._obj.value = device_handle
            return query_device_ok

        def egl_query_device_string(dev, attr):
            return strings.get(attr)

        def egl_query_device_attrib(dev, attr, out_ptr):
            if cuda_id is None:
                return 0
            out_ptr._obj.value = cuda_id
            return 1

        def egl_terminate(dpy):
            terminated.append(dpy)
            return 1

        dispatch = {
            b"eglGetPlatformDisplay": egl_get_platform_display,
            b"eglInitialize": egl_initialize,
            b"eglQueryDisplayAttribEXT": egl_query_display_attrib,
            b"eglQueryDeviceStringEXT": egl_query_device_string,
            b"eglQueryDeviceAttribEXT": egl_query_device_attrib,
            b"eglTerminate": egl_terminate,
        }

        class FakeEGL:
            def __init__(self):
                self.eglGetProcAddress = SimpleNamespace(argtypes=None, restype=None)

            def get_proc(self, name):
                if missing_fn and name == missing_fn:
                    return 0
                return name

        fake_egl = FakeEGL()
        fake_egl.eglGetProcAddress = lambda name: fake_egl.get_proc(name)
        fake_egl.eglGetProcAddress.argtypes = None
        fake_egl.eglGetProcAddress.restype = None

        with patch.dict(os.environ, {"XDG_SESSION_TYPE": session_type}, clear=False), \
                patch.object(ctypes, "CDLL", return_value=fake_egl), \
                patch.object(ctypes, "CFUNCTYPE", side_effect=lambda *_a: (lambda addr: dispatch[addr])):
            return graphics_device.observe(), terminated

    def test_observe_classifies_software_drm_cuda_and_refuses_invalid_states(self):
        observed, terminated = self._run_observe("wayland", extensions=b"EGL_MESA_device_software")
        self.assertEqual(observed, {"kind": "software", "device": "EGL_MESA_device_software"})
        self.assertEqual(terminated, [1])

        with patch.object(os, "stat", return_value=SimpleNamespace(st_mode=stat.S_IFCHR, st_rdev=0)), \
                patch.object(graphics_device, "drm_device", return_value=True):
            observed, terminated = self._run_observe(
                "x11",
                extensions=b"EGL_EXT_device_drm_render_node",
                strings={0x3377: b"/dev/dri/renderD128"},
            )
        self.assertEqual(observed, {"kind": "hardware", "device": "/dev/dri/renderD128"})
        self.assertEqual(terminated, [1])

        observed, terminated = self._run_observe("x11", extensions=b"EGL_NV_device_cuda", cuda_id=0)
        self.assertEqual(observed, {"kind": "hardware", "device": "CUDA:0"})
        self.assertEqual(terminated, [1])

        with self.assertRaisesRegex(ValueError, "unknown"):
            self._run_observe("tty")
        with self.assertRaisesRegex(ValueError, "missing EGL function"):
            self._run_observe("x11", missing_fn=b"eglGetPlatformDisplay")
        with self.assertRaisesRegex(ValueError, "unavailable"):
            self._run_observe("x11", display=0)
        with self.assertRaisesRegex(ValueError, "omitted its device"):
            self._run_observe("x11", query_device_ok=0)
        with self.assertRaisesRegex(ValueError, "no corroborated"):
            self._run_observe("x11", extensions=b"EGL_EXT_device_unknown")


if __name__ == "__main__":
    unittest.main()
