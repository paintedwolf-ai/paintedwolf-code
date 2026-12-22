"""Resilient stdlib-only HTTP download helpers with bounded transient retries."""

from __future__ import annotations

import datetime as dt
import email.utils
import errno
import hashlib
import http.client
import math
from pathlib import Path
import random
import socket
import ssl
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request

RETRYABLE_HTTP_STATUS = frozenset({408, 429, 500, 502, 503, 504})
DEFAULT_USER_AGENT = "painted-wolf-code/1"
PACKAGE_FILES = ("__init__.py", "download.py")
_CREDENTIAL_HEADERS = frozenset({"authorization", "proxy-authorization", "cookie"})


def package_payload() -> tuple[tuple[str, Path], ...]:
    """Return (relative_package_path, source_path) pairs for distributing ci_policy.download."""
    package_dir = Path(__file__).resolve().parent
    return tuple((f"ci_policy/{name}", package_dir / name) for name in PACKAGE_FILES)
_RETRYABLE_ERRNOS = frozenset(
    code
    for name in (
        "ECONNRESET",
        "ECONNABORTED",
        "EPIPE",
        "ETIMEDOUT",
        "ENETUNREACH",
        "EHOSTUNREACH",
        "ECONNREFUSED",
        "EAGAIN",
        "EWOULDBLOCK",
    )
    if (code := getattr(errno, name, None)) is not None
)
_RETRYABLE_DIRECT_ERRORS = (
    http.client.IncompleteRead,
    http.client.RemoteDisconnected,
    http.client.BadStatusLine,
    ConnectionResetError,
    ConnectionAbortedError,
    ConnectionRefusedError,
    BrokenPipeError,
    TimeoutError,
    socket.timeout,
)


def _origin(url: str) -> tuple[str, str, int | None]:
    parsed = urllib.parse.urlsplit(url)
    scheme = parsed.scheme.lower()
    host = (parsed.hostname or "").lower()
    port = parsed.port
    if port is None:
        port = 443 if scheme == "https" else (80 if scheme == "http" else None)
    return scheme, host, port


def _has_credential_headers(headers: dict[str, str] | None) -> bool:
    return bool(headers) and any(key.lower() in _CREDENTIAL_HEADERS for key in headers)


class _PolicyRedirectHandler(urllib.request.HTTPRedirectHandler):
    def __init__(self, *, no_redirect: bool = False, https_only: bool = False):
        super().__init__()
        self._no_redirect = no_redirect
        self._https_only = https_only

    def redirect_request(self, req, fp, code, msg, headers, newurl):
        if self._no_redirect:
            raise ValueError("download must not follow redirects")
        if self._https_only:
            parsed = urllib.parse.urlsplit(newurl)
            if parsed.scheme != "https" or not parsed.hostname:
                raise ValueError("download redirect requires HTTPS")
        redirected = super().redirect_request(req, fp, code, msg, headers, newurl)
        if redirected is not None and _origin(req.full_url) != _origin(newurl):
            for header in list(redirected.headers):
                if header.lower() in _CREDENTIAL_HEADERS:
                    del redirected.headers[header]
            for header in list(redirected.unredirected_hdrs):
                if header.lower() in _CREDENTIAL_HEADERS:
                    del redirected.unredirected_hdrs[header]
        return redirected


def _validate_url(url: str, *, https_only: bool) -> None:
    if https_only:
        parsed = urllib.parse.urlsplit(url)
        if parsed.scheme != "https" or not parsed.hostname:
            raise ValueError("download requires an HTTPS URL")


def _retry_after_seconds(headers, *, now=None) -> float | None:
    if headers is None:
        return None
    raw = headers.get("Retry-After")
    if not raw:
        return None
    value = raw.strip()
    try:
        seconds = float(value)
    except OverflowError:
        return math.inf
    except ValueError:
        seconds = None
    if seconds is not None:
        if math.isnan(seconds) or seconds < 0:
            return None
        return seconds
    try:
        when = email.utils.parsedate_to_datetime(value)
    except (TypeError, ValueError, OverflowError):
        return None
    if when.tzinfo is None:
        when = when.replace(tzinfo=dt.timezone.utc)
    current = now() if now is not None else dt.datetime.now(dt.timezone.utc)
    return max(0.0, (when - current).total_seconds())


def _is_retryable(error: BaseException) -> bool:
    if isinstance(error, urllib.error.HTTPError):
        return error.code in RETRYABLE_HTTP_STATUS
    if isinstance(error, urllib.error.URLError):
        return isinstance(error.reason, BaseException) and _is_retryable(error.reason)
    if isinstance(error, ssl.SSLError):
        return False
    if isinstance(error, socket.gaierror):
        return error.errno == socket.EAI_AGAIN
    if isinstance(error, _RETRYABLE_DIRECT_ERRORS):
        return True
    if isinstance(error, OSError):
        return error.errno in _RETRYABLE_ERRNOS
    return False


def _set_response_timeout(response, timeout: float) -> None:
    fp = getattr(response, "fp", None)
    raw = getattr(fp, "raw", None)
    sock = getattr(raw, "_sock", None)
    if sock is not None and hasattr(sock, "settimeout"):
        sock.settimeout(timeout)


def _request_headers(headers: dict[str, str] | None) -> dict[str, str]:
    merged = dict(headers) if headers else {}
    if not any(key.lower() == "user-agent" for key in merged):
        merged["User-Agent"] = DEFAULT_USER_AGENT
    return merged


def _open_response(url: str, *, headers, no_redirect: bool, https_only: bool, timeout: float, opener):
    target = urllib.request.Request(url, headers=_request_headers(headers))
    if opener is not None:
        return opener.open(target, timeout=timeout)
    if no_redirect or https_only or _has_credential_headers(headers):
        handler = _PolicyRedirectHandler(no_redirect=no_redirect, https_only=https_only)
        return urllib.request.build_opener(handler).open(target, timeout=timeout)
    return urllib.request.urlopen(target, timeout=timeout)


def _read_body(
    response,
    write_chunk,
    *,
    max_bytes: int | None,
    chunk_size: int,
    socket_timeout: float,
    deadline: float,
    monotonic,
) -> tuple[int, str]:
    read_once = getattr(response, "read1", None) or response.read
    digest = hashlib.sha256()
    total = 0
    while True:
        remaining = deadline - monotonic()
        if remaining <= 0:
            raise TimeoutError("download exceeded total timeout")
        _set_response_timeout(response, min(socket_timeout, remaining))
        chunk = read_once(chunk_size)
        if monotonic() > deadline:
            raise TimeoutError("download exceeded total timeout")
        if not chunk:
            break
        total += len(chunk)
        if max_bytes is not None and total > max_bytes:
            raise ValueError("download exceeds its size bound")
        digest.update(chunk)
        write_chunk(chunk)
    remaining_expected = getattr(response, "length", None)
    if isinstance(remaining_expected, int) and remaining_expected > 0:
        raise http.client.IncompleteRead(b"", remaining_expected)
    return total, digest.hexdigest()


def _run_with_retries(
    url: str,
    consume,
    *,
    headers=None,
    no_redirect: bool = False,
    https_only: bool = False,
    socket_timeout: float = 60.0,
    total_timeout: float = 600.0,
    max_attempts: int = 4,
    base_delay: float = 1.0,
    max_delay: float = 30.0,
    opener=None,
    open_response=None,
    sleep=time.sleep,
    monotonic=time.monotonic,
    now=None,
    jitter=None,
    on_response=None,
):
    if max_attempts < 1:
        raise ValueError("max_attempts must be at least 1")
    if open_response is None:
        _validate_url(url, https_only=https_only)
    deadline = monotonic() + total_timeout
    for attempt in range(1, max_attempts + 1):
        remaining = deadline - monotonic()
        if remaining <= 0:
            raise TimeoutError("download exceeded total timeout")
        attempt_timeout = min(socket_timeout, remaining)
        try:
            opened = (
                open_response(attempt_timeout)
                if open_response is not None
                else _open_response(
                    url,
                    headers=headers,
                    no_redirect=no_redirect,
                    https_only=https_only,
                    timeout=attempt_timeout,
                    opener=opener,
                )
            )
            with opened as response:
                if on_response is not None:
                    on_response(response)
                return consume(response, deadline)
        except Exception as error:
            if not _is_retryable(error) or attempt >= max_attempts:
                raise
            if isinstance(error, urllib.error.HTTPError):
                error.close()
            remaining = deadline - monotonic()
            if remaining <= 0:
                raise
            retry_after = _retry_after_seconds(error.headers, now=now) if isinstance(error, urllib.error.HTTPError) else None
            if retry_after is not None:
                if retry_after > remaining:
                    raise
                delay = retry_after
            else:
                raw_delay = min(max_delay, base_delay * (2 ** (attempt - 1)))
                delay = max(0.0, float(jitter(raw_delay))) if jitter is not None else raw_delay * (0.5 + 0.5 * random.random())
                if delay >= remaining:
                    raise
            if delay > 0:
                sleep(delay)


def download_file(
    url: str,
    destination: str | Path,
    *,
    max_bytes: int | None = None,
    sha256: str | None = None,
    headers: dict[str, str] | None = None,
    no_redirect: bool = False,
    https_only: bool = False,
    socket_timeout: float = 60.0,
    total_timeout: float = 600.0,
    max_attempts: int = 4,
    base_delay: float = 1.0,
    max_delay: float = 30.0,
    chunk_size: int = 1 << 20,
    opener=None,
    open_response=None,
    sleep=time.sleep,
    monotonic=time.monotonic,
    now=None,
    jitter=None,
    on_response=None,
) -> Path:
    dest = Path(destination)
    dest.parent.mkdir(parents=True, exist_ok=True)
    expected = sha256.lower() if sha256 is not None else None

    def consume(response, deadline: float) -> Path:
        fd, tmp_name = tempfile.mkstemp(prefix=f".{dest.name}.", suffix=".tmp", dir=dest.parent)
        tmp_path = Path(tmp_name)
        try:
            with open(fd, "wb") as output:
                _, actual = _read_body(
                    response,
                    output.write,
                    max_bytes=max_bytes,
                    chunk_size=chunk_size,
                    socket_timeout=socket_timeout,
                    deadline=deadline,
                    monotonic=monotonic,
                )
            if expected is not None and actual != expected:
                raise ValueError("download digest mismatch")
            tmp_path.replace(dest)
            return dest
        except BaseException:
            tmp_path.unlink(missing_ok=True)
            raise

    return _run_with_retries(
        url,
        consume,
        headers=headers,
        no_redirect=no_redirect,
        https_only=https_only,
        socket_timeout=socket_timeout,
        total_timeout=total_timeout,
        max_attempts=max_attempts,
        base_delay=base_delay,
        max_delay=max_delay,
        opener=opener,
        open_response=open_response,
        sleep=sleep,
        monotonic=monotonic,
        now=now,
        jitter=jitter,
        on_response=on_response,
    )


def fetch_bytes(
    url: str,
    *,
    max_bytes: int | None = None,
    sha256: str | None = None,
    headers: dict[str, str] | None = None,
    no_redirect: bool = False,
    https_only: bool = False,
    socket_timeout: float = 30.0,
    total_timeout: float = 120.0,
    max_attempts: int = 4,
    base_delay: float = 1.0,
    max_delay: float = 30.0,
    chunk_size: int = 1 << 20,
    opener=None,
    open_response=None,
    sleep=time.sleep,
    monotonic=time.monotonic,
    now=None,
    jitter=None,
    on_response=None,
) -> bytes:
    expected = sha256.lower() if sha256 is not None else None

    def consume(response, deadline: float) -> bytes:
        chunks: list[bytes] = []
        _, actual = _read_body(
            response,
            chunks.append,
            max_bytes=max_bytes,
            chunk_size=chunk_size,
            socket_timeout=socket_timeout,
            deadline=deadline,
            monotonic=monotonic,
        )
        if expected is not None and actual != expected:
            raise ValueError("download digest mismatch")
        return b"".join(chunks)

    return _run_with_retries(
        url,
        consume,
        headers=headers,
        no_redirect=no_redirect,
        https_only=https_only,
        socket_timeout=socket_timeout,
        total_timeout=total_timeout,
        max_attempts=max_attempts,
        base_delay=base_delay,
        max_delay=max_delay,
        opener=opener,
        open_response=open_response,
        sleep=sleep,
        monotonic=monotonic,
        now=now,
        jitter=jitter,
        on_response=on_response,
    )


def stream_digest(
    url: str,
    *,
    max_bytes: int | None = None,
    headers: dict[str, str] | None = None,
    no_redirect: bool = False,
    https_only: bool = False,
    socket_timeout: float = 60.0,
    total_timeout: float = 300.0,
    max_attempts: int = 4,
    base_delay: float = 1.0,
    max_delay: float = 30.0,
    chunk_size: int = 1 << 20,
    opener=None,
    open_response=None,
    sleep=time.sleep,
    monotonic=time.monotonic,
    now=None,
    jitter=None,
    on_response=None,
) -> tuple[int, str]:
    def consume(response, deadline: float) -> tuple[int, str]:
        return _read_body(
            response,
            lambda _chunk: None,
            max_bytes=max_bytes,
            chunk_size=chunk_size,
            socket_timeout=socket_timeout,
            deadline=deadline,
            monotonic=monotonic,
        )

    return _run_with_retries(
        url,
        consume,
        headers=headers,
        no_redirect=no_redirect,
        https_only=https_only,
        socket_timeout=socket_timeout,
        total_timeout=total_timeout,
        max_attempts=max_attempts,
        base_delay=base_delay,
        max_delay=max_delay,
        opener=opener,
        open_response=open_response,
        sleep=sleep,
        monotonic=monotonic,
        now=now,
        jitter=jitter,
        on_response=on_response,
    )
