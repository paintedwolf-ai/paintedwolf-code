package pythonruntime

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/limits"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

const (
	// DefaultGuestPackagesMount is the immutable bundled packages mount point.
	DefaultGuestPackagesMount = "/packages"
)

var scratchNames = [...]string{"TMPDIR", "TEMP", "TMP"}
var removedNames = [...]string{"PYTHONPATH", "PYTHONUSERBASE", "PYTHONSTARTUP"}

const bytecodeName = "PYTHONDONTWRITEBYTECODE"

// OwnsEnvironmentName reports names the isolated bootstrap clears or sets.
func OwnsEnvironmentName(name string) bool {
	return name == bytecodeName || slices.Contains(scratchNames[:], name) || slices.Contains(removedNames[:], name)
}

// BootstrapConfig configures the isolated CPython bootstrap preamble.
// Clean completion is established strictly by host/embedding lifecycle
// authority (clean _start return without proc_exit, zero stream errors, and
// zero unclosed workspace write descriptors) — no guest-visible completion
// nonce or marker is used.
type BootstrapConfig struct {
	Mode           ExecutionMode
	Code           string
	Script         string
	Module         string
	CLI            string
	ConsoleEntry   string
	CWD            string
	Args           []string
	PackagesMount  string
	ScratchMount   string
	ActivatePath   string
	HTTPBridgePath string
	DatabaseNames  string
}

// BuildBootstrapArgv returns the isolated CPython argv (`python3 -I -B -c <bootstrap>`)
// that initializes cwd, sys.path, scratch TMPDIR, executes the requested mode,
// runs atexit finalizers, flushes stdout/stderr, and returns normally through
// Py_FinalizeEx() -> _start without calling proc_exit.
func BuildBootstrapArgv(cfg BootstrapConfig) ([]string, error) {
	src, err := TrustedBootstrapSource(cfg)
	if err != nil {
		return nil, err
	}
	return []string{"python3", "-I", "-B", "-c", src}, nil
}

// TrustedBootstrapSource renders the trusted Python bootstrap preamble for cfg.
func TrustedBootstrapSource(cfg BootstrapConfig) (string, error) {
	inv := Invocation{
		DatabaseNames:  cfg.DatabaseNames,
		Mode:           cfg.Mode,
		Code:           cfg.Code,
		Script:         cfg.Script,
		Module:         cfg.Module,
		CLI:            cfg.CLI,
		ConsoleEntry:   cfg.ConsoleEntry,
		CWD:            cfg.CWD,
		Args:           cfg.Args,
		HTTPBridgePath: cfg.HTTPBridgePath,
	}
	if err := inv.Validate(); err != nil {
		return "", err
	}

	cwd := inv.CWD
	pkgMount := cfg.PackagesMount
	if strings.TrimSpace(pkgMount) == "" {
		pkgMount = DefaultGuestPackagesMount
	}
	scratch := cfg.ScratchMount
	activatePath := cfg.ActivatePath
	if strings.TrimSpace(activatePath) == "" {
		activatePath = GuestActivatePath
	}

	payload := struct {
		MaxBodyBytes   int      `json:"max_body_bytes"`
		Mode           string   `json:"mode"`
		Code           string   `json:"code"`
		Script         string   `json:"script"`
		Module         string   `json:"module"`
		CLI            string   `json:"cli"`
		ConsoleEntry   string   `json:"console_entry,omitempty"`
		CWD            string   `json:"cwd"`
		Args           []string `json:"args"`
		PackagesMount  string   `json:"packages_mount"`
		ScratchMount   string   `json:"scratch_mount"`
		DatabaseNames  string   `json:"database_names,omitempty"`
		ActivatePath   string   `json:"activate_path,omitempty"`
		LookedPath     string   `json:"looked_path"`
		HTTPBridgePath string   `json:"http_bridge_path,omitempty"`
	}{
		MaxBodyBytes:   limits.HTTPRequestBodyBytes,
		Mode:           string(cfg.Mode),
		Code:           cfg.Code,
		Script:         cfg.Script,
		Module:         cfg.Module,
		CLI:            cfg.CLI,
		ConsoleEntry:   cfg.ConsoleEntry,
		CWD:            cwd,
		Args:           cfg.Args,
		PackagesMount:  pkgMount,
		ScratchMount:   scratch,
		DatabaseNames:  inv.DatabaseNames,
		ActivatePath:   activatePath,
		LookedPath:     GuestControlBridgeMount + "/" + guestLookedDir,
		HTTPBridgePath: inv.HTTPBridgePath,
	}
	if payload.Args == nil {
		payload.Args = []string{}
	}
	rawCfg, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("encode bootstrap config: %w", err)
	}

	return fmt.Sprintf(trustedBootstrapTemplate, string(rawCfg), toolcontract.SecretReferenceTokenPattern.String(), strings.Join(removedNames[:], `", "`), strings.Join(scratchNames[:], `", "`), bytecodeName), nil
}

const trustedBootstrapTemplate = `import atexit, base64, builtins, io, json, os, runpy, sys

def _pw_install_http_bridge(bridge_path, max_body_bytes):
    _orig_import = builtins.__import__
    _patched = [False]

    def _call_bridge(payload_obj):
        raw_req = json.dumps(payload_obj).encode("utf-8")
        with open(bridge_path, "r+b", buffering=0) as _bfd:
            _bfd.write(raw_req)
            _bfd.seek(0)
            raw_resp = _bfd.read()
        if not raw_resp:
            return {"error": "empty host HTTP bridge response"}
        return json.loads(raw_resp.decode("utf-8"))

    def _patch_requests(req_mod):
        from requests.adapters import BaseAdapter
        from requests.exceptions import ContentDecodingError, RequestException, Timeout
        from requests.models import Response
        from requests.structures import CaseInsensitiveDict
        from requests.utils import get_encoding_from_headers
        from urllib3.exceptions import IncompleteRead, ProtocolError

        def _bridge_error(result):
            message = result.get("error")
            if message:
                if result.get("timeout"):
                    return Timeout(message)
                if result.get("decoding_error"):
                    return ContentDecodingError(message)
                return RequestException(message)

        class _PWStreamRaw(io.RawIOBase):
            def __init__(self, handle_id, length):
                self._handle_id = handle_id
                self._length = int(length) if length and length.isascii() and length.isdecimal() else 0
                self._wire_bytes = 0
                self._eof = False
                self._error = None

            def readable(self):
                return True

            def read1(self, size=-1):
                if self.closed:
                    if size is not None and size > 0 and not self._eof and self._wire_bytes < self._length:
                        error = IncompleteRead(self._wire_bytes, self._length - self._wire_bytes)
                        raise ProtocolError(f"Connection broken: {error!r}", error) from error
                    return b""
                if self._error:
                    raise self._error
                if self._eof or size == 0:
                    return b""
                count = 32768 if size is None or size < 0 else min(size, 32768)
                res = _call_bridge({"action": "read_chunk", "stream_handle_id": self._handle_id, "max_bytes": count})
                data = base64.b64decode(res.get("data_base64", ""))
                self._eof = res.get("eof", False)
                self._error = _bridge_error(res)
                if self._error and not data:
                    raise self._error
                return data

            def stream(self, amt=32768, decode_content=True):
                while not self.closed:
                    data = self.read1(amt)
                    if not data:
                        return
                    yield data

            def read(self, size=-1):
                if size is None or size < 0:
                    return b"".join(self.stream())
                data = bytearray()
                while len(data) < size:
                    chunk = self.read1(size - len(data))
                    if not chunk:
                        break
                    data.extend(chunk)
                return bytes(data)

            def __del__(self):
                # Abandoned responses belong to the host until run teardown.
                # IOBase's default finalizer would report an explicit close.
                super().close()

            def close(self):
                if not self.closed:
                    try:
                        result = _call_bridge({"action": "close_stream", "stream_handle_id": self._handle_id})
                        self._wire_bytes = result.get("wire_bytes", 0)
                    except Exception:
                        pass
                    super().close()

        class _PWHostMediatedAdapter(BaseAdapter):
            def send(self, request, stream=False, timeout=None, verify=True, cert=None, proxies=None):
                payload = {
                    "method": request.method or "GET",
                    "url": request.url,
                    "headers": {k: str(v) for k, v in (request.headers or {}).items()},
                    "stream": bool(stream),
                    "redirects": "safe" if getattr(request, "_pw_follow_redirects", True) else "none",
                }
                if request.body is not None:
                    if isinstance(request.body, bytes):
                        raw_body = request.body
                    elif isinstance(request.body, str):
                        raw_body = request.body.encode("utf-8")
                    else:
                        raise RequestException("Streamed upload bodies are not supported. Pass the body as bytes.")
                    if len(raw_body) > max_body_bytes:
                        payload["oversized_body"] = True
                    elif raw_body:
                        payload["body_base64"] = base64.b64encode(raw_body).decode("ascii")
                if isinstance(timeout, (int, float)) and timeout > 0:
                    payload["timeout_ms"] = int(timeout * 1000)
                elif isinstance(timeout, tuple) and timeout:
                    vals = [t for t in timeout if isinstance(t, (int, float)) and t > 0]
                    if vals:
                        payload["timeout_ms"] = int(max(vals) * 1000)

                resp_data = _call_bridge(payload)
                error = _bridge_error(resp_data)
                if error:
                    raise error

                resp = Response()
                resp.status_code = int(resp_data.get("status_code") or 0)
                resp.url = resp_data.get("final_url") or request.url
                resp.headers = CaseInsensitiveDict(resp_data.get("headers") or {})
                resp.encoding = get_encoding_from_headers(resp.headers)
                resp.request = request
                history = []
                for hop in resp_data.get("redirects") or []:
                    h = Response()
                    h.status_code = int(hop.get("status_code") or 302)
                    h.url = hop.get("from_url") or ""
                    h.request = request
                    h._content = b""
                    h._content_consumed = True
                    history.append(h)
                resp.history = history

                length = resp.headers.get("Content-Length")
                if request.method == "HEAD" or resp.status_code < 200 or resp.status_code in (204, 304):
                    length = None
                resp.raw = _PWStreamRaw(resp_data["stream_handle_id"], length)
                resp._content = False
                resp._content_consumed = False
                return resp

            def close(self):
                pass

        # requests rejects the colon in a reference before reaching its adapter.
        # Preserve the original header for the host's typed position refusal.
        import re
        _ref_name = re.compile(%[2]q)
        _validate_header = req_mod.models.check_header_validity

        def _pw_validate_header(header):
            name, value = header
            if isinstance(name, str):
                name = _ref_name.sub("reference", name)
            return _validate_header((name, value))

        req_mod.models.check_header_validity = _pw_validate_header
        _orig_init = req_mod.Session.__init__

        def _pw_session_init(self, *args, **kwargs):
            _orig_init(self, *args, **kwargs)
            adapter = _PWHostMediatedAdapter()
            self.mount("http://", adapter)
            self.mount("https://", adapter)

        _orig_send = req_mod.Session.send

        def _pw_send(self, request, **kwargs):
            request._pw_follow_redirects = kwargs.get("allow_redirects", True)
            kwargs["allow_redirects"] = False
            return _orig_send(self, request, **kwargs)

        req_mod.Session.__init__ = _pw_session_init
        req_mod.Session.send = _pw_send

    def _pw_import(name, globals=None, locals=None, fromlist=(), level=0):
        mod = _orig_import(name, globals, locals, fromlist, level)
        if not _patched[0] and (name == "requests" or name.startswith("requests.")):
            req_mod = sys.modules.get("requests")
            if req_mod is not None and hasattr(req_mod, "Session"):
                _patched[0] = True
                _patch_requests(req_mod)
        return mod

    builtins.__import__ = _pw_import

def _pw_pytest_args(args):
    items = list(args)
    has_capture = any(
        a == "-s" or a == "--capture" or a.startswith("--capture=")
        for a in items
    )
    has_no_fault = any(a == "no:faulthandler" or a == "-pno:faulthandler" for a in items)
    has_no_cache = any(a == "no:cacheprovider" or a == "-pno:cacheprovider" for a in items)
    prefix = []
    if not has_capture:
        prefix.append("--capture=sys")
    if not has_no_fault:
        prefix.extend(["-p", "no:faulthandler"])
    if not has_no_cache:
        prefix.extend(["-p", "no:cacheprovider"])
    return prefix + items

def _pw_install_pytest_defaults():
    _orig_import = builtins.__import__
    _patched = [False]

    def _patch_pytest(pytest_mod):
        _orig_main = pytest_mod.main

        def _pw_main(args=None, plugins=None):
            if args is None:
                norm = _pw_pytest_args([])
            elif isinstance(args, (str, bytes, os.PathLike)):
                norm = _pw_pytest_args([os.fspath(args)])
            else:
                norm = _pw_pytest_args(list(args))
            return _orig_main(norm, plugins=plugins)

        pytest_mod.main = _pw_main

    def _pw_import(name, globals=None, locals=None, fromlist=(), level=0):
        mod = _orig_import(name, globals, locals, fromlist, level)
        if not _patched[0] and (name == "pytest" or name.startswith("pytest.")):
            pytest_mod = sys.modules.get("pytest")
            if pytest_mod is not None and hasattr(pytest_mod, "main"):
                _patched[0] = True
                _patch_pytest(pytest_mod)
        return mod

    builtins.__import__ = _pw_import

def _pw_install_interruptible_sleep():
    import select, time

    def _pw_sleep(secs):
        secs = float(secs)
        if secs < 0:
            raise ValueError("sleep length must be non-negative")
        if secs == 0:
            return
        select.select([], [], [], secs)

    time.sleep = _pw_sleep

def _pw_install_database_paths(names_pattern):
    # Route managed namespace directory listings through the host bridge and
    # stop direct file operations on those operands with a typed host stop.
    import builtins, io, json, re, stat as _stat
    device = "/.pw_workspace/query"
    raw_open = builtins.open
    address = re.compile(rf"[@$](?:({names_pattern})/?|((?:{names_pattern})/.+))", re.DOTALL)
    variable = re.compile(names_pattern)

    class _Variables(dict):
        def __missing__(self, key):
            if variable.fullmatch(os.fsdecode(key)):
                return b"@" + os.fsencode(key)
            raise KeyError(key)

    # The variable reads as its address. If the host could not read which name
    # the databases have, each form of it does.
    if names_pattern.isidentifier():
        os.environ[names_pattern] = "@" + names_pattern
    else:
        os.environ._data = _Variables(os.environ._data)

    def managed(path):
        try:
            name = os.fsdecode(os.fspath(path))
        except TypeError:
            return None
        found = address.fullmatch(name)
        return "@" + (found[1] or found[2]) if found else None

    def request(**fields):
        payload = json.dumps(fields).encode()
        with raw_open(device, "r+b", buffering=0) as channel:
            channel.write(payload)
            channel.seek(0)
            return json.loads(channel.read().decode())

    def refuse(target, operation):
        err = request(action="protected", root=target, operation=operation).get("error")
        if err:
            raise OSError(err)
        raise PermissionError(1, "PYTHON_DATABASE_PROTECTED", target)

    def names(target):
        reply = request(action="list", root=target)
        err = reply.get("error")
        if err:
            raise OSError(err)
        listed = reply.get("names")
        if not isinstance(listed, list):
            raise OSError("workspace list unavailable")
        return list(listed)

    def entry(target):
        reply = request(action="stat", root=target)
        err = reply.get("error")
        if err:
            raise OSError(err)
        return reply.get("kind") or None

    class _Entry:
        def __init__(self, folder, name):
            self.name, self.path = name, os.path.join(folder, name)

        def is_dir(self, *, follow_symlinks=True):
            return False

        def is_file(self, *, follow_symlinks=True):
            return True

        def is_symlink(self):
            return False

        def is_junction(self):
            return False

        def inode(self):
            return 0

        def stat(self, *, follow_symlinks=True):
            return os.stat(self.path)

        def __fspath__(self):
            return self.path

    class _Listing:
        def __init__(self, target, folder):
            as_bytes = isinstance(folder, bytes)
            items = []
            for n in names(target):
                items.append(_Entry(folder, os.fsencode(n) if as_bytes else n))
            self._items = iter(items)

        def __iter__(self):
            return self

        def __next__(self):
            return next(self._items)

        def __enter__(self):
            return self

        def __exit__(self, *exc):
            self.close()

        def close(self):
            self._items = iter(())

    def wrap(original, operation, *params):
        def call(*args, **kwargs):
            for i, kw in params:
                val = args[i] if i < len(args) else kwargs.get(kw)
                if val is not None:
                    target = managed(val)
                    if target is not None:
                        refuse(target, operation)
            return original(*args, **kwargs)
        return call

    raw_listdir, raw_scandir, raw_stat, raw_lstat = os.listdir, os.scandir, os.stat, os.lstat

    def listdir(path="."):
        target = managed(path)
        if target is None:
            return raw_listdir(path)
        kind = entry(target)
        if kind is None:
            raise FileNotFoundError(2, "No such file or directory", path)
        if kind != "dir":
            raise NotADirectoryError(20, "Not a directory", path)
        listed = names(target)
        if isinstance(os.fspath(path), bytes):
            return [os.fsencode(n) for n in listed]
        return listed

    def scandir(path="."):
        target = managed(path)
        if target is None:
            return raw_scandir(path)
        kind = entry(target)
        if kind is None:
            raise FileNotFoundError(2, "No such file or directory", path)
        if kind != "dir":
            raise NotADirectoryError(20, "Not a directory", path)
        return _Listing(target, os.fspath(path))

    def stat_of(original):
        def call(*args, **kwargs):
            val = args[0] if args else kwargs.get("path")
            target = managed(val) if val is not None else None
            if target is None:
                return original(*args, **kwargs)
            kind = entry(target)
            if kind is None:
                raise FileNotFoundError(2, "No such file or directory", val)
            mode = (_stat.S_IFDIR | 0o500) if kind == "dir" else (_stat.S_IFREG | 0o400)
            return os.stat_result((mode, 0, 0, 1, 0, 0, 0, 0, 0, 0))
        return call

    os.listdir, os.scandir = listdir, scandir
    os.stat, os.lstat = stat_of(raw_stat), stat_of(raw_lstat)
    builtins.open = io.open = wrap(raw_open, "open", (0, "file"))
    os.open = wrap(os.open, "open", (0, "path"))
    os.remove = wrap(os.remove, "remove", (0, "path"))
    os.unlink = wrap(os.unlink, "remove", (0, "path"))
    os.rmdir = wrap(os.rmdir, "remove", (0, "path"))
    os.rename = wrap(os.rename, "rename", (0, "src"), (1, "dst"))
    os.replace = wrap(os.replace, "rename", (0, "src"), (1, "dst"))
    os.link = wrap(os.link, "link", (0, "src"), (1, "dst"))
    os.symlink = wrap(os.symlink, "link", (0, "src"), (1, "dst"))
    os.chmod = wrap(os.chmod, "chmod", (0, "path"))
    os.mkdir = wrap(os.mkdir, "mkdir", (0, "path"))

def _pw_install_outside_looks(looked_path, pkg_mount):
    # Tell the host when the submitted code itself asked for a path that is not
    # there. Libraries look for optional files all the time.
    library = ("<frozen ", "/usr/local/lib/", pkg_mount + "/")
    lookups = ("exists", "lexists", "isfile", "isdir", "islink")

    def note(path, caller):
        try:
            name = os.fsdecode(os.fspath(path))
        except TypeError:
            return
        while caller is not None:
            module = caller.f_globals.get("__name__") or ""
            if module.partition(".")[0] != "pathlib" and not (
                module in ("genericpath", "posixpath") and caller.f_code.co_name in lookups
            ):
                break
            caller = caller.f_back
        if caller is None or caller.f_code.co_filename.startswith(library):
            return
        try:
            raw_stat(looked_path + os.path.abspath(name))
        except (OSError, ValueError):
            pass

    def telling(original):
        def call(path, *args, **kwargs):
            try:
                return original(path, *args, **kwargs)
            except FileNotFoundError:
                if kwargs.get("dir_fd") is None:
                    note(path, sys._getframe(1))
                raise
        for able in (os.supports_dir_fd, os.supports_fd, os.supports_follow_symlinks):
            if original in able:
                able.add(call)
        return call

    raw_stat = os.stat
    os.stat, os.lstat = telling(os.stat), telling(os.lstat)

def _pw_bootstrap():
    cfg = json.loads(%[1]q)
    for _k in ("%[3]s",):
        os.environ.pop(_k, None)
    if cfg.get("database_names"):
        _pw_install_database_paths(cfg["database_names"])
    _pw_install_outside_looks(cfg["looked_path"], cfg["packages_mount"])
    scratch = cfg["scratch_mount"]
    for _k in ("%[4]s",):
        os.environ[_k] = scratch
    os.environ["%[5]s"] = "1"
    sys.dont_write_bytecode = True

    cwd = cfg["cwd"]
    mode = cfg["mode"]
    args = list(cfg["args"])
    pkg_mount = cfg["packages_mount"]

    base_path = [
        p for p in sys.path
        if p and (p == pkg_mount or p == "/usr/local/lib" or p.startswith("/usr/local/lib/"))
    ]
    if pkg_mount and pkg_mount not in base_path:
        base_path.append(pkg_mount)
    sys.path[:] = list(base_path)

    if cfg.get("http_bridge_path"):
        _pw_install_http_bridge(cfg["http_bridge_path"], cfg["max_body_bytes"])
    _pw_install_pytest_defaults()
    _pw_install_interruptible_sleep()

    import types as _pw_types
    _cli_entry = None
    if mode == "cli":
        import importlib, inspect
        sys.path[:] = [pkg_mount] + [p for p in base_path if p != pkg_mount]
        mod_name, attr = cfg["console_entry"].split(":")
        module = importlib.import_module(mod_name)
        origin = os.path.realpath(module.__file__)
        if os.path.commonpath((pkg_mount, origin)) != pkg_mount:
            raise ImportError("console script module is outside bundled packages")
        entry = module
        for part in attr.split("."):
            entry = getattr(entry, part)
        owner = inspect.getmodule(entry)
        owner_file = getattr(owner, "__file__", None)
        if not owner_file or os.path.commonpath((pkg_mount, os.path.realpath(owner_file))) != pkg_mount:
            raise ImportError("console script callable is outside bundled packages")
        _cli_entry = entry

    activate_path = cfg.get("activate_path")
    if activate_path:
        with open(activate_path, "rb") as _act:
            _act.read()

    if cwd:
        os.chdir(cwd)

    cwd_entry = [cwd] if cwd else []
    if mode == "script":
        script_path = cfg["script"]
        script_dir = os.path.dirname(os.path.abspath(script_path))
        sys.path[:] = [script_dir] + base_path
        sys.argv = [script_path] + args
    elif mode in ("module", "cli"):
        sys.path[:] = cwd_entry + base_path
        mod_name = cfg["module"] if mode == "module" else cfg["cli"]
        if mod_name == "pytest":
            args = _pw_pytest_args(args)
        sys.argv = [mod_name] + args
    elif mode == "stdin":
        sys.path[:] = cwd_entry + base_path
        sys.argv = ["-"] + args
    else:
        sys.path[:] = cwd_entry + base_path
        sys.argv = ["-c"] + args

    try:
        if mode == "code":
            _main = _pw_types.ModuleType("__main__")
            _main.__file__ = "<string>"
            _main.__package__ = None
            _main.__spec__ = None
            sys.modules["__main__"] = _main
            exec(compile(cfg["code"], "<string>", "exec"), _main.__dict__)
        elif mode == "stdin":
            src = sys.stdin.read()
            _main = _pw_types.ModuleType("__main__")
            _main.__file__ = "<stdin>"
            _main.__package__ = None
            _main.__spec__ = None
            sys.modules["__main__"] = _main
            exec(compile(src, "<stdin>", "exec"), _main.__dict__)
        elif mode == "script":
            script_path = cfg["script"]
            with open(script_path, "rb") as _f:
                src = _f.read()
            _main = _pw_types.ModuleType("__main__")
            _main.__file__ = script_path
            _main.__package__ = None
            _main.__spec__ = None
            sys.modules["__main__"] = _main
            exec(compile(src, script_path, "exec"), _main.__dict__)
        elif mode == "module":
            runpy.run_module(cfg["module"], run_name="__main__", alter_sys=True)
        elif mode == "cli":
            raise SystemExit(_cli_entry())
    except SystemExit as exc:
        if exc.code is not None and exc.code != 0:
            raise

    atexit._run_exitfuncs()
    sys.stdout.flush()
    sys.stderr.flush()

_pw_bootstrap()
`
