import type { BackendConnection } from "../platform/connection/backend.ts";

// Sessions belong to one host connection. Keep a single shared cancellation
// signal for all readers of that session, including a remounted view.
const connections = new WeakMap<BackendConnection, Map<string, AbortController>>();

function lifetime(connection: BackendConnection, sessionId: string): AbortController {
  let sessions = connections.get(connection);
  if (!sessions) {
    sessions = new Map();
    connections.set(connection, sessions);
  }
  let current = sessions.get(sessionId);
  if (!current) {
    current = new AbortController();
    sessions.set(sessionId, current);
  }
  return current;
}

export function confirmDeletedSession(connection: BackendConnection, sessionId: string): void {
  lifetime(connection, sessionId).abort(new DOMException("The chat was deleted.", "AbortError"));
}

export function sessionRequest(connection: BackendConnection, path: string, method: string) {
  const match = /^\/v1\/sessions\/([^/?]+)(\/[^?]*)?(?:\?|$)/.exec(path);
  if (!match?.[1]) return;
  const current = lifetime(connection, match[1]);
  current.signal.throwIfAborted();
  return { id: match[1], deleting: method === "DELETE" && !match[2], signal: current.signal };
}
