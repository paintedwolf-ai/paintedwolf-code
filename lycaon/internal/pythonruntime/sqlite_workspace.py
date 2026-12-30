from collections.abc import Sequence as _Sequence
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
import weakref as _weakref
from collections import deque as _deque

from _sqlite3 import (
    DatabaseError,
    IntegrityError,
    LEGACY_TRANSACTION_CONTROL,
    OperationalError,
    ProgrammingError,
    Row,
    connect as _connect,
)


class PartialResultError(DatabaseError):
    """The host cannot establish complete coverage, even for an empty result."""


class PartialResultWarning(UserWarning):
    """The rows are valid, but the host could not read every row there is."""


class ReadOnlyError(OperationalError):
    """The managed database is read-only for this invocation."""


class QuotaExceededError(OperationalError):
    """The managed database exceeded its host budget or quota."""


_device = "/.pw_workspace/query"
_isolation_levels = {"": "", "DEFERRED": "DEFERRED", "IMMEDIATE": "IMMEDIATE", "EXCLUSIVE": "EXCLUSIVE"}


def _validate_isolation(value):
    if value is None:
        return None
    if isinstance(value, str):
        key = value.upper()
        if key in _isolation_levels:
            return _isolation_levels[key]
        raise ValueError("invalid value for isolation_level")
    raise TypeError("isolation_level must be str or None")


def _validate_autocommit(value):
    if value is True or value is False:
        return value
    if type(value) is int and value == LEGACY_TRANSACTION_CONTROL:
        return LEGACY_TRANSACTION_CONTROL
    raise ValueError("autocommit must be True, False, or sqlite3.LEGACY_TRANSACTION_CONTROL")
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
    if args or type(filename) is not str or any(k not in ("isolation_level", "autocommit") for k in kwargs):
        raise ProgrammingError(_words["options"])
    iso = _validate_isolation(kwargs.get("isolation_level", ""))
    ac = _validate_autocommit(kwargs.get("autocommit", LEGACY_TRANSACTION_CONTROL))
    return _Connection(name, isolation_level=iso, autocommit=ac)


_error_classes = {
    "read_only": ReadOnlyError,
    "limit": QuotaExceededError,
    "integrity": IntegrityError,
    "unsupported": ProgrammingError,
}


def _raise_host_error(result):
    kind = result.get("error_class")
    if kind == "partial" or result.get("error") == "partial":
        raise PartialResultError(_words["partial"])
    code = result.get("code") or ""
    exc = _error_classes.get(kind, OperationalError)(_words.get(result["error"], result["error"]))
    exc.host_code = code or result["error"]
    raise exc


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
    if result.get("error"):
        _raise_host_error(result)
    return result


def _encode(value):
    if value is None:
        return {"t": "n", "v": ""}
    if isinstance(value, int) and -(2**63) <= int(value) < 2**63:
        return {"t": "i", "v": str(int(value))}
    if isinstance(value, float) and _math.isfinite(value):
        return {"t": "f", "v": repr(float(value))}
    if isinstance(value, str):
        return {"t": "s", "v": str(value)}
    if isinstance(value, (bytes, bytearray, memoryview)):
        return {"t": "b", "v": _base64.b64encode(bytes(value)).decode()}
    raise TypeError(_words["parameter"])


def _encode_params(parameters):
    if isinstance(parameters, dict):
        if not all(isinstance(k, str) for k in parameters):
            raise TypeError("expected named parameters")
        return {"named": {k: _encode(v) for k, v in parameters.items()}}
    if isinstance(parameters, (list, tuple)):
        return {"values": [_encode(v) for v in parameters]}
    raise TypeError("expected a tuple, list or mapping")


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

    def __init__(self, root, isolation_level="", autocommit=LEGACY_TRANSACTION_CONTROL):
        self._cursor_ref = None
        self.row_factory = None
        self._isolation_level = isolation_level
        self._autocommit = autocommit
        self._in_transaction = False
        reply = _request("connect", root=root)
        self._id = reply["connection"]
        self._in_transaction = bool(reply.get("in_transaction", False))
        if self._autocommit is False:
            self._call("begin", connection=self._id)

    def _live_cursor(self):
        return self._cursor_ref() if self._cursor_ref is not None else None

    def _call(self, action, **fields):
        try:
            payload = _json.dumps(dict(action=action, **fields), ensure_ascii=False).encode()
            with open(_device, "r+b", buffering=0) as channel:
                if channel.write(payload) != len(payload):
                    raise DatabaseError("incomplete request")
                channel.seek(0)
                result = _json.loads(channel.read().decode())
        except (OSError, UnicodeError, _json.JSONDecodeError):
            raise DatabaseError("workspace unavailable") from None
        if "in_transaction" in result:
            self._in_transaction = bool(result["in_transaction"])
        if result.get("error"):
            _raise_host_error(result)
        return result

    def _begin_fields(self):
        if self._autocommit == LEGACY_TRANSACTION_CONTROL and self._isolation_level is not None:
            if self._isolation_level:
                return {"begin": True, "isolation": self._isolation_level}
            return {"begin": True}
        return {}

    @property
    def in_transaction(self):
        return bool(self._id and self._in_transaction)

    @property
    def isolation_level(self):
        return self._isolation_level

    @isolation_level.setter
    def isolation_level(self, value):
        iso = _validate_isolation(value)
        self._isolation_level = iso
        if self._autocommit == LEGACY_TRANSACTION_CONTROL and iso is None and self._id and self._in_transaction:
            self.commit()

    @property
    def autocommit(self):
        return self._autocommit

    def _has_live_dml_cursor(self):
        cursor = self._live_cursor()
        return cursor is not None and bool(cursor._id) and cursor.rowcount == 0

    @autocommit.setter
    def autocommit(self, value):
        ac = _validate_autocommit(value)
        if not self._id:
            raise ProgrammingError("closed connection")
        prev = self._autocommit
        self._autocommit = ac
        if ac is True and prev is not True and self._in_transaction:
            if self._has_live_dml_cursor():
                self._call("commit", connection=self._id)
                return
            self._retire()
            self._call("commit", connection=self._id)
        elif ac is False and prev is not False and not self._in_transaction:
            self._retire()
            self._call("begin", connection=self._id)

    def __enter__(self):
        return self

    def __exit__(self, exc_type, exc_value, traceback):
        if exc_type is None and exc_value is None and traceback is None:
            try:
                self.commit()
            except Exception:
                self.rollback()
                raise
        else:
            self.rollback()
        return False

    def commit(self):
        if not self._id:
            raise ProgrammingError("closed connection")
        if self._autocommit is True:
            return
        if self._has_live_dml_cursor():
            self._call("commit", connection=self._id)
            return
        self._retire()
        self._call("commit", connection=self._id)
        if self._autocommit is False:
            self._call("begin", connection=self._id)

    def rollback(self):
        if not self._id:
            raise ProgrammingError(_words["closed_connection"])
        if self._autocommit is True:
            return
        self._retire()
        self._call("rollback", connection=self._id)
        if self._autocommit is False:
            self._call("begin", connection=self._id)

    def _retire(self):
        cursor = self._live_cursor()
        self._cursor_ref = None
        if cursor is not None:
            cursor.close()

    def cursor(self):
        if not self._id:
            raise ProgrammingError(_words["closed_connection"])
        return _Cursor(self)

    def execute(self, sql, parameters=()):
        return self.cursor().execute(sql, parameters)

    def executemany(self, sql, parameters):
        return self.cursor().executemany(sql, parameters)

    def close(self):
        if self._id:
            key, self._id = self._id, None
            self._in_transaction = False
            cursor = self._live_cursor()
            self._cursor_ref = None
            if cursor is not None:
                cursor._closed, cursor._id = True, None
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
        self.rowcount = -1
        self.lastrowid = None
        self.incomplete = False

    def _note(self, reply):
        if reply.get("incomplete") and not self.incomplete:
            self.incomplete = True
            _warnings.warn(_words["incomplete_rows"],
                           PartialResultWarning, skip_file_prefixes=(__file__,))

    def __del__(self):
        if getattr(self, "_id", None):
            try:
                self.close()
            except Exception:
                pass

    def execute(self, sql, parameters=()):
        if self._closed or not self.connection._id:
            raise ProgrammingError(_words["closed_cursor"])
        if type(sql) is not str:
            raise TypeError(_words["sql_text"])
        args = _encode_params(parameters)
        self.connection._retire()
        self._closed = False
        self._received.clear()
        self.description = None
        self.rowcount = -1
        self.incomplete = False
        result = self.connection._call(
            "execute",
            connection=self.connection._id,
            sql=sql,
            **self.connection._begin_fields(),
            **args,
        )
        self._id = result.get("cursor")
        if self._id:
            self.connection._cursor_ref = _weakref.ref(self)
        names = result.get("columns")
        self.description = tuple((name,) + (None,) * 6 for name in names) if names else None
        self.rowcount = result.get("rowcount", -1)
        if "lastrowid" in result:
            self.lastrowid = result["lastrowid"]
        self._note(result)
        return self

    def executemany(self, sql, seq_of_parameters):
        if self._closed or not self.connection._id:
            raise ProgrammingError("closed cursor")
        if type(sql) is not str:
            raise TypeError("expected SQL string")
        it = iter(seq_of_parameters)
        self.connection._retire()
        self._closed = False
        self._received.clear()
        self.description = None
        self.rowcount = -1
        begin_fields = self.connection._begin_fields()
        self.connection._call("many_open", connection=self.connection._id, sql=sql, **begin_fields)
        total = 0
        try:
            for item in it:
                args = _encode_params(item)
                reply = self.connection._call("many_step", connection=self.connection._id, **args)
                total += reply.get("rowcount", 0)
        finally:
            if self.connection._id:
                try:
                    self.connection._call("many_close", connection=self.connection._id)
                except Exception:
                    pass
        self.rowcount = total
        return self

    def close(self):
        self._closed = True
        self._received.clear()
        if self.connection._live_cursor() is self:
            self.connection._cursor_ref = None
        if self._id:
            key, self._id = self._id, None
            if self.connection._id:
                self.connection._call("close_cursor", connection=self.connection._id, cursor=key)

    def __iter__(self):
        return self

    def __next__(self):
        if not self._receive(1):
            raise StopIteration
        return self._take()

    def _check(self):
        if self._closed or not self.connection._id:
            raise ProgrammingError(_words["closed_cursor"])

    def _finish(self):
        self._id = None
        if self.connection._live_cursor() is self:
            self.connection._cursor_ref = None

    def _receive(self, count):
        """Holds the next rows, asking the host for up to count. False after the last."""
        self._check()
        while self._id and not self._received:
            try:
                reply = self.connection._call(
                    "fetch", connection=self.connection._id, cursor=self._id, count=min(_fetch_limit, count)
                )
            except Exception:
                self._closed = True
                self._finish()
                raise
            self._received.extend(reply.get("rows", ()))
            if reply.get("done"):
                self._finish()
                self.rowcount = reply.get("rowcount", self.rowcount)
                self.lastrowid = reply.get("lastrowid", self.lastrowid)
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
