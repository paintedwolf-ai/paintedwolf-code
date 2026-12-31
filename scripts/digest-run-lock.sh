#!/usr/bin/env bash
# OS-released file lock (flock) held on an open descriptor so a dead holder
# releases automatically and two waiters can never both take the lock.

digest_acquire_lock() {
  local lockdir="$1"
  local timeout="${2:-${DIGEST_LOCK_TIMEOUT:-600}}"
  local lockfile="${lockdir}.flock"
  mkdir -p "$(dirname "${lockfile}")"
  exec 9>>"${lockfile}"
  if ! python3 - "${timeout}" "${lockfile}" "$$" <<'PYLOCK'
import fcntl
import os
import sys
import time

timeout = float(sys.argv[1])
lockfile = sys.argv[2]
owner_pid = sys.argv[3]
deadline = time.monotonic() + max(0.0, timeout)

while True:
    try:
        fcntl.flock(9, fcntl.LOCK_EX | fcntl.LOCK_NB)
        break
    except BlockingIOError:
        if time.monotonic() >= deadline:
            holder = "?"
            try:
                with open(lockfile, encoding="utf-8") as fh:
                    text = fh.read().strip()
                    if text:
                        holder = text
            except OSError:
                pass
            print(f"digest lock timeout: {lockfile}", file=sys.stderr)
            print(f"digest lock held by pid {holder}", file=sys.stderr)
            raise SystemExit(1)
        time.sleep(min(0.05, max(0.0, deadline - time.monotonic())))

try:
    os.ftruncate(9, 0)
    os.lseek(9, 0, os.SEEK_SET)
    os.write(9, f"{owner_pid}\n".encode("ascii"))
except OSError:
    pass
PYLOCK
  then
    exec 9>&- 2>/dev/null || true
    return 1
  fi
  mkdir -p "${lockdir}"
  printf '%s\n' "$$" >"${lockdir}/pid"
  export DIGEST_LOCK_DIR="${lockdir}"
}

digest_release_lock() {
  if [[ -n "${DIGEST_LOCK_DIR:-}" ]]; then
    rm -f "${DIGEST_LOCK_DIR}/pid" 2>/dev/null || true
    rmdir "${DIGEST_LOCK_DIR}" 2>/dev/null || rm -rf "${DIGEST_LOCK_DIR}" 2>/dev/null || true
    # Unlock explicitly on the shared open file description so a surviving child
    # that inherited descriptor 9 cannot keep the lock held after release.
    python3 -c 'import fcntl; fcntl.flock(9, fcntl.LOCK_UN)' 2>/dev/null || true
    exec 9>&- 2>/dev/null || true
    unset DIGEST_LOCK_DIR
  fi
}
