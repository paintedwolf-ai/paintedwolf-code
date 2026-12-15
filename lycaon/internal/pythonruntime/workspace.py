"""Query the live workspace, saved investigations and connection-local TEMP tables."""
import base64
import json
import math


class Error(Exception):
    pass


class PartialResultError(Error):
    """The host cannot establish complete coverage, even for an empty result."""


def _request(action, **fields):
    try:
        payload = json.dumps(dict(action=action, **fields), ensure_ascii=False).encode()
        with open(_device, "r+b", buffering=0) as channel:
            if channel.write(payload) != len(payload):
                raise Error("incomplete request")
            channel.seek(0)
            result = json.loads(channel.read().decode())
    except (OSError, UnicodeError, json.JSONDecodeError):
        raise Error("workspace unavailable") from None
    if result.get("error") == "partial":
        raise PartialResultError("Incomplete analysis. Inspect coverage and diagnostics.")
    if result.get("error"):
        raise Error(result["error"])
    return result


def _encode(value):
    if value is None:
        return {"t": "n", "v": ""}
    if type(value) is int and -(2**63) <= value < 2**63:
        return {"t": "i", "v": str(value)}
    if type(value) is float and math.isfinite(value):
        return {"t": "f", "v": repr(value)}
    if type(value) is str:
        return {"t": "s", "v": value}
    if type(value) is bytes:
        return {"t": "b", "v": base64.b64encode(value).decode()}
    raise TypeError("unsupported SQLite parameter")


def _decode(cell):
    t, value = cell["t"], cell["v"]
    if t == "n":
        return None
    return {"i": int, "f": float, "b": base64.b64decode, "s": str}[t](value)


def roots():
    return tuple(_request("roots")["roots"])


def connect(root):
    return Connection(root)


class _Resource:
    def __enter__(self):
        return self

    def __exit__(self, exc_type, exc_value, traceback):
        self.close()


class Connection(_Resource):
    """One live cursor. Starting another operation closes the previous cursor."""

    def __init__(self, root):
        self._cursor = None
        self._id = _request("connect", root=root)["connection"]

    def _retire(self):
        if self._cursor is not None:
            cursor, self._cursor = self._cursor, None
            cursor.close()

    def detach(self, alias):
        self._retire()
        _request("detach", connection=self._id, alias=alias)

    def attach(self, root, alias):
        self._retire()
        _request("attach", connection=self._id, root=root, alias=alias)

    def execute(self, sql, parameters=()):
        if isinstance(parameters, dict):
            if not all(isinstance(k, str) for k in parameters):
                raise TypeError("expected named parameters")
            args = {"named": {k: _encode(v) for k, v in parameters.items()}}
        elif isinstance(parameters, (list, tuple)):
            args = {"values": [_encode(v) for v in parameters]}
        else:
            raise TypeError("expected a tuple, list or mapping")
        self._retire()
        self._cursor = Cursor(self._id, _request("execute", connection=self._id, sql=sql, **args))
        return self._cursor

    def close(self):
        if self._id:
            key, self._id = self._id, None
            if self._cursor is not None:
                self._cursor._closed, self._cursor._id = True, None
                self._cursor = None
            _request("close", connection=key)


class Cursor(_Resource):
    arraysize = 1

    def __init__(self, connection, result):
        self._id = result.get("cursor")
        self._connection = connection
        self._closed = False
        names = result.get("columns")
        self.description = tuple((name,) + (None,) * 6 for name in names) if names else None

    def close(self):
        self._closed = True
        if self._id:
            key, self._id = self._id, None
            _request("close_cursor", connection=self._connection, cursor=key)

    def __iter__(self):
        return self

    def __next__(self):
        row = self.fetchone()
        if row is None:
            raise StopIteration
        return row

    def fetchone(self):
        rows = self.fetchmany(1)
        return rows[0] if rows else None

    def fetchmany(self, size=None):
        if self._closed:
            raise Error("cursor closed")
        size = self.arraysize if size is None else size
        if type(size) is not int or size < 0:
            raise ValueError("expected nonnegative batch size")
        out = []
        while self._id and len(out) < size:
            try:
                reply = _request("fetch", connection=self._connection, cursor=self._id,
                                 count=min(32, size - len(out)))
            except Exception:
                self._closed, self._id = True, None
                raise
            out.extend(tuple(map(_decode, row)) for row in reply.get("rows", ()))
            if reply.get("done"):
                self._id = None
        return out

    def fetchall(self):
        return self.fetchmany(2**63 - 1)
