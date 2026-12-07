import { createSignal } from "solid-js";
import { parseInstant } from "../time/time-copy.ts";

/**
 * The seen stamp a chat's "New" line compares rows against, captured when the
 * chat becomes readable and held for the visit. Readable requires window
 * focus, so a stamp younger than the absence threshold draws no line.
 */
export const UNREAD_ABSENCE_MS = 5 * 60_000;

const boundaries = new Map<string, number>();
const readThrough = new Map<string, number>();
const presentedRowInstants = new Map<string, number>();
const [boundaryRevision, setBoundaryRevision] = createSignal(0);
const [presentedRevision, setPresentedRevision] = createSignal(0);
const notifyBoundaryChange = () => setBoundaryRevision(revision => revision + 1);
const notifyPresentedChange = () => setPresentedRevision(revision => revision + 1);

/** Epoch ms of the stamp rows are compared against; null when there is no line to draw. */
export function unreadSince(sessionId: string | null | undefined): number | null {
  const id = sessionId?.trim();
  if (!id) return null;
  boundaryRevision();
  return boundaries.get(id) ?? null;
}

/** Publishes the newest displayed row anchor instant from transcript presentation. */
export function notePresentedRowInstant(
  sessionId: string | null | undefined,
  at: number | null,
): void {
  const id = sessionId?.trim();
  if (!id) return;
  if (at === null || !Number.isFinite(at)) {
    if (presentedRowInstants.delete(id)) notifyPresentedChange();
    return;
  }
  if (presentedRowInstants.get(id) !== at) {
    presentedRowInstants.set(id, at);
    notifyPresentedChange();
  }
}

/** Latest displayed row anchor instant published for a session; null when absent. */
export function presentedRowInstant(sessionId: string | null | undefined): number | null {
  const id = sessionId?.trim();
  if (!id) return null;
  presentedRevision();
  return presentedRowInstants.get(id) ?? null;
}

/** Records the newest transcript row instant shown while the session was readable. */
export function noteReadThrough(sessionId: string, at: number): void {
  const id = sessionId.trim();
  if (!id || !Number.isFinite(at)) return;
  const previous = readThrough.get(id);
  if (previous === undefined || at > previous) {
    readThrough.set(id, at);
  }
}

/** Records the previous read position; a chat never read, or read recently, has no line. */
export function captureUnreadBoundary(
  sessionId: string,
  seenAt: string | null | undefined,
  now: number,
): void {
  const id = sessionId.trim();
  if (!id) return;
  const seen = parseInstant(seenAt);
  const read = readThrough.get(id) ?? null;
  const at =
    seen !== null && read !== null ? Math.max(seen, read) : (seen ?? read);
  if (at === null || now - at < UNREAD_ABSENCE_MS) {
    if (boundaries.delete(id)) notifyBoundaryChange();
  } else if (boundaries.get(id) !== at) {
    boundaries.set(id, at);
    notifyBoundaryChange();
  }
}

/** Removes the line, such as when the person sends a prompt. */
export function clearUnreadBoundary(sessionId: string | null | undefined): void {
  const id = sessionId?.trim();
  if (id && boundaries.delete(id)) notifyBoundaryChange();
}

/** Reset module state between test cases. */
export function resetUnreadBoundariesForTests(): void {
  boundaries.clear();
  readThrough.clear();
  presentedRowInstants.clear();
  notifyBoundaryChange();
  notifyPresentedChange();
}
