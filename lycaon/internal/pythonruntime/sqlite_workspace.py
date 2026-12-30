# Painted Wolf Code extension to CPython's original sqlite3.dbapi2 above.
"""Managed paths in the bundled CPython sqlite3 package.

The verified package includes this dispatch at assembly. Ordinary opens always go
through CPython. Reserved spellings go exclusively through the guest device.
The host puts _words, the text of each exception, in front of this module.
"""
import base64 as _base64
import json as _json
import math as _math
import os as _os
import re as _re
import warnings as _warnings
from collections import deque as _deque
from collections.abc import Sequence as _Sequence

from _sqlite3 import DatabaseError, ProgrammingError, Row, connect as _connect


class PartialResultError(DatabaseError):
    """The host cannot establish complete coverage, even for an empty result."""


class PartialResultWarning(UserWarning):
    """The rows are valid, but the host could not read every row there is."""


class HostRefusalError(DatabaseError):
    """Managed database refusal carrying the structured host code."""

    def __init__(self, message, host_code=""):
        super().__init__(message)
        self.host_code = host_code


_device = "/.pw_workspace/query"
# Assembly defines _namespace above from the host's own grammar.
_reserved = _re.compile(rf"[@$](?:{_namespace})(?:\Z|[/\\])")


def connect(database, *args, **kwargs):
    filename = _os.fspath(database)
    name = _os.fsdecode(filename)
    if name.startswith("file:"):
        from urllib.parse import unquote
        path = unquote(name[5:].split("?", 1)[0].split("#", 1)[0])
        path = path.split("\0", 1)[0].replace("\\", "/")
        if path.startswith("//localhost/"):
            path = path[len("//localhost"):]
        if _reserved.match(path.lstrip("/")):
            raise ProgrammingError(_words["uri"])
    if not _reserved.match(name):
        return _connect(filename, *args, **kwargs)
    if args or kwargs or type(filename) is not str:
        raise ProgrammingError(_words["options"])
    return _Connection(name)


def _request(action, **fields):
    try:
        payload = _json.dumps(dict(action=action, **fields), ensure_ascii=False).encode()
        with open(_device, "r+b", buffering=0) as channel:
            if channel.write(payload) != len(payload):
                raise DatabaseError(_words["request_cut"])
            channel.seek(0)
            result = _json.loads(channel.read().decode())
    except (OSError, UnicodeError, _json.JSONDecodeError):
        raise DatabaseError(_words["no_answer"]) from None
    if result.get("error") == "partial":
        raise PartialResultError(_words["partial"])
    if result.get("error"):
        code = result.get("code") or ""
        if code:
            raise HostRefusalError(result["error"], host_code=code)
        raise DatabaseError(_words[result["error"]])
    return result


def _encode(value):
    if value is None:
        return {"t": "n", "v": ""}
    if type(value) is int and -(2**63) <= value < 2**63:
        return {"t": "i", "v": str(value)}
    if type(value) is float and _math.isfinite(value):
        return {"t": "f", "v": repr(value)}
    if type(value) is str:
        return {"t": "s", "v": value}
    if type(value) is bytes:
        return {"t": "b", "v": _base64.b64encode(value).decode()}
    raise TypeError(_words["parameter"])


def _decode(cell):
    t, value = cell["t"], cell["v"]
    if t == "n":
        return None
    return {"i": int, "f": float, "b": _base64.b64decode, "s": str}[t](value)


class _Resource:
    def __getattr__(self, name):
        if not name.startswith("_") and hasattr(self._native_type, name):
            raise NotSupportedError(_words["operation"])
        raise AttributeError(name)

    def __enter__(self):
        return self

    def __exit__(self, exc_type, exc_value, traceback):
        self.close()


class _Connection(_Resource):
    """One live cursor. Starting another operation closes the previous cursor."""

    _native_type = Connection

    def __init__(self, root):
        self._cursor = None
        self.row_factory = None
        self._id = _request("connect", root=root)["connection"]

    def rollback(self):
        if not self._id:
            raise ProgrammingError(_words["closed_connection"])
        self._retire()
        _request("rollback", connection=self._id)

    def _retire(self):
        if self._cursor is not None:
            cursor, self._cursor = self._cursor, None
            cursor.close()

    def cursor(self):
        if not self._id:
            raise ProgrammingError(_words["closed_connection"])
        return _Cursor(self)

    def execute(self, sql, parameters=()):
        return self.cursor().execute(sql, parameters)

    def close(self):
        if self._id:
            key, self._id = self._id, None
            if self._cursor is not None:
                self._cursor._closed, self._cursor._id = True, None
                self._cursor = None
            _request("close", connection=key)


@_Sequence.register
class _Row:
    __slots__ = ("_description", "_values")

    def __init__(self, cursor, values):
        self._description = cursor.description
        self._values = values

    def __eq__(self, other):
        if not isinstance(other, _Row):
            return NotImplemented
        return self._description == other._description and self._values == other._values

    def __hash__(self):
        return hash(self._description) ^ hash(self._values)

    def __len__(self):
        return len(self._values)

    def __iter__(self):
        return iter(self._values)

    def keys(self):
        return [column[0] for column in self._description]

    def __getitem__(self, key):
        if isinstance(key, str):
            for i, column in enumerate(self._description):
                name = column[0]
                if key == name or (key.isascii() and name.isascii() and key.lower() == name.lower()):
                    return self._values[i]
            raise IndexError(_words["no_column"])
        return self._values[key]


class _Cursor(_Resource):
    _native_type = Cursor
    arraysize = 1

    def __init__(self, connection):
        self.connection = connection
        self.row_factory = connection.row_factory
        self._id = None
        self._closed = False
        self._received = _deque()
        self.description = None
        self.incomplete = False
        self._warned_reasons = set()

    def _note(self, reply):
        if not reply.get("incomplete"):
            return
        first = not self.incomplete
        self.incomplete = True
        fresh = []
        for reason in reply.get("incomplete_reasons", ()):
            if reason not in self._warned_reasons:
                self._warned_reasons.add(reason)
                fresh.append(reason)
        if fresh:
            reasons = ", ".join(fresh)
            _warnings.warn(f"Incomplete rows ({reasons}). A missing row does not prove absence.",
                           PartialResultWarning, skip_file_prefixes=(__file__,))
        elif first:
            _warnings.warn("Incomplete rows. A missing row does not prove absence. Read coverage for the reason.",
                           PartialResultWarning, skip_file_prefixes=(__file__,))

    def execute(self, sql, parameters=()):
        if self._closed or not self.connection._id:
            raise ProgrammingError(_words["closed_cursor"])
        if type(sql) is not str:
            raise TypeError(_words["sql_text"])
        if isinstance(parameters, dict):
            if not all(isinstance(k, str) for k in parameters):
                raise TypeError(_words["parameter_names"])
            args = {"named": {k: _encode(v) for k, v in parameters.items()}}
        elif isinstance(parameters, (list, tuple, _Row)):
            args = {"values": [_encode(v) for v in parameters]}
        else:
            raise TypeError(_words["parameter_list"])
        self.connection._retire()
        self._closed = False
        self._received.clear()
        self.description = None
        self.incomplete = False
        self._warned_reasons.clear()
        result = _request("execute", connection=self.connection._id, sql=sql, **args)
        self.connection._cursor = self
        self._id = result.get("cursor")
        names = result.get("columns")
        self.description = tuple((name,) + (None,) * 6 for name in names) if names else None
        self._note(result)
        return self

    def close(self):
        self._closed = True
        self._received.clear()
        if self._id:
            key, self._id = self._id, None
            _request("close_cursor", connection=self.connection._id, cursor=key)

    def __iter__(self):
        return self

    def __next__(self):
        if not self._receive(1):
            raise StopIteration
        return self._take()

    def _check(self):
        if self._closed or not self.connection._id:
            raise ProgrammingError(_words["closed_cursor"])

    def _receive(self, count):
        """Holds the next rows, asking the host for up to count. False after the last."""
        self._check()
        while self._id and not self._received:
            try:
                reply = _request("fetch", connection=self.connection._id, cursor=self._id, count=min(_fetch_limit, count))
            except Exception:
                self._closed, self._id = True, None
                raise
            self._received.extend(reply.get("rows", ()))
            if reply.get("done"):
                self._id = None
            self._note(reply)
        return bool(self._received)

    def _take(self):
        # As in CPython, a row leaves before its factory runs: a factory that
        # raises loses that row and no other.
        values = tuple(map(_decode, self._received.popleft()))
        factory = _Row if self.row_factory is Row else self.row_factory
        return values if factory is None else factory(self, values)

    def fetchone(self):
        return self._take() if self._receive(1) else None

    def fetchmany(self, size=None):
        self._check()
        size = self.arraysize if size is None else size
        if type(size) is not int or size < 0:
            raise ValueError(_words["batch_size"])
        out = []
        while len(out) < size and self._receive(size - len(out)):
            out.append(self._take())
        return out

    def fetchall(self):
        out = []
        while self._receive(_fetch_limit):
            out.append(self._take())
        return out
