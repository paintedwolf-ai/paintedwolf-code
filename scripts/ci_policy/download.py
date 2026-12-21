"""Resilient stdlib-only HTTP download helpers with bounded transient retries."""

from __future__ import annotations

import datetime as dt
import email.utils
import hashlib
import http.client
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
_NON_RETRYABLE_OS_ERRORS = (ssl.SSLError, FileNotFoundError, PermissionError, IsADirectoryError)
_RETRYABLE_DIRECT_ERRORS = (
    http.client.IncompleteRead,
    http.client.RemoteDisconnected,
    http.client.BadStatusLine,
    ConnectionResetError,
    ConnectionAbortedError,
    BrokenPipeError,
    TimeoutError,
    socket.timeout,
)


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
        return super().redirect_request(req, fp, code, msg, headers, newurl)


def _validate_url(url: str, *, https_only: bool) -> None:
    if https_only:
        parsed = urllib.parse.urlsplit(url)
        if parsed.scheme != "https" or not parsed.hostname:
            raise ValueError("download requires an HTTPS URL")


def _retry_after_seconds(headers) -> float | None:
    if headers is None:
        return None
    raw = headers.get("Retry-After")
    if not raw:
        return None
    value = raw.strip()
    try:
        return max(0.0, float(value))
    except ValueError:
        pass
    try:
        when = email.utils.parsedate_to_datetime(value)
    except (TypeError, ValueError):
        return None
    if when.tzinfo is None:
        when = when.replace(tzinfo=dt.timezone.utc)
    return max(0.0, (when - dt.datetime.now(dt.timezone.utc)).total_seconds())


def _is_retryable(error: BaseException) -> bool:
    if isinstance(error, urllib.error.HTTPError):
        return error.code in RETRYABLE_HTTP_STATUS
    if isinstance(error, urllib.error.URLError):
        reason = error.reason
        if isinstance(reason, _NON_RETRYABLE_OS_ERRORS):
            return False
        return isinstance(reason, (_RETRYABLE_DIRECT_ERRORS, ConnectionError, socket.gaierror, OSError))
    if isinstance(error, _NON_RETRYABLE_OS_ERRORS):
        return False
    return isinstance(error, _RETRYABLE_DIRECT_ERRORS)


def _open_response(url: str, *, headers, no_redirect: bool, https_only: bool, timeout: float, opener):
    target = urllib.request.Request(url, headers=headers) if headers else url
    if opener is not None:
        return opener.open(target, timeout=timeout)
    if no_redirect or https_only:
        handler = _PolicyRedirectHandler(no_redirect=no_redirect, https_only=https_only)
        return urllib.request.build_opener(handler).open(target, timeout=timeout)
    return urllib.request.urlopen(target, timeout=timeout)


def _read_body(response, write_chunk, *, max_bytes: int | None, chunk_size: int, deadline: float, monotonic) -> tuple[int, str]:
    digest = hashlib.sha256()
    total = 0
    while True:
        if monotonic() > deadline:
            raise TimeoutError("download exceeded total timeout")
        try:
            chunk = response.read(chunk_size)
        except TypeError:
            chunk = response.read()
            if chunk:
                total += len(chunk)
                if max_bytes is not None and total > max_bytes:
                    raise ValueError("download exceeds its size bound")
                digest.update(chunk)
                write_chunk(chunk)
            break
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
    sleep=time.sleep,
    monotonic=time.monotonic,
    jitter=None,
    on_response=None,
):
    if max_attempts < 1:
        raise ValueError("max_attempts must be at least 1")
    _validate_url(url, https_only=https_only)
    deadline = monotonic() + total_timeout
    for attempt in range(1, max_attempts + 1):
        remaining = deadline - monotonic()
        if remaining <= 0:
            raise TimeoutError("download exceeded total timeout")
        attempt_timeout = min(socket_timeout, remaining)
        try:
            with _open_response(
                url,
                headers=headers,
                no_redirect=no_redirect,
                https_only=https_only,
                timeout=attempt_timeout,
                opener=opener,
            ) as response:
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
            retry_after = _retry_after_seconds(error.headers) if isinstance(error, urllib.error.HTTPError) else None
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
    sleep=time.sleep,
    monotonic=time.monotonic,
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
        sleep=sleep,
        monotonic=monotonic,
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
    sleep=time.sleep,
    monotonic=time.monotonic,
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
        sleep=sleep,
        monotonic=monotonic,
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
    sleep=time.sleep,
    monotonic=time.monotonic,
    jitter=None,
    on_response=None,
) -> tuple[int, str]:
    def consume(response, deadline: float) -> tuple[int, str]:
        return _read_body(
            response,
            lambda _chunk: None,
            max_bytes=max_bytes,
            chunk_size=chunk_size,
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
        sleep=sleep,
        monotonic=monotonic,
        jitter=jitter,
        on_response=on_response,
    )
