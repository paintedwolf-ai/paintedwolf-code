import { afterEach, describe, expect, it } from "vitest";
import type { Message } from "../api/types.ts";
import { buildTranscriptTimeRows } from "../chat/transcript/presentation/transcript-time-rows.ts";
import type { DisplayTranscriptItem } from "../chat/transcript/projection/transcript-item-model.ts";
import { createCalendarTimeFormat } from "../time/calendar-time.ts";
import {
  UNREAD_ABSENCE_MS,
  captureUnreadBoundary,
  clearUnreadBoundary,
  notePresentedRowInstant,
  noteReadThrough,
  presentedRowInstant,
  resetUnreadBoundariesForTests,
  unreadSince,
} from "./unread-boundary.ts";

afterEach(resetUnreadBoundariesForTests);

const at = (iso: string) => Date.parse(iso);

describe("unread boundary", () => {
  it("holds the stamp from the previous look until the next one replaces it", () => {
    captureUnreadBoundary("s1", "2026-09-12T19:00:00Z", at("2026-09-12T21:00:00Z"));
    expect(unreadSince("s1")).toBe(at("2026-09-12T19:00:00Z"));
    captureUnreadBoundary("s1", "2026-09-12T22:00:00Z", at("2026-09-13T08:00:00Z"));
    expect(unreadSince("s1")).toBe(at("2026-09-12T22:00:00Z"));
    expect(unreadSince("s2")).toBeNull();
  });

  it("draws no line after a glance away", () => {
    captureUnreadBoundary("s1", "2026-09-12T19:00:00Z", at("2026-09-12T21:00:00Z"));
    const seen = at("2026-09-12T21:30:00Z");
    captureUnreadBoundary("s1", "2026-09-12T21:30:00Z", seen + UNREAD_ABSENCE_MS - 1);
    expect(unreadSince("s1")).toBeNull();
    captureUnreadBoundary("s1", "2026-09-12T21:30:00Z", seen + UNREAD_ABSENCE_MS);
    expect(unreadSince("s1")).toBe(seen);
  });

  it("clears the line once the person writes back", () => {
    captureUnreadBoundary("s1", "2026-09-12T19:00:00Z", at("2026-09-12T21:00:00Z"));
    clearUnreadBoundary("s1");
    expect(unreadSince("s1")).toBeNull();
  });

  it("draws no line for a chat that has never been read", () => {
    captureUnreadBoundary("s1", "2026-09-12T19:00:00Z", at("2026-09-12T21:00:00Z"));
    captureUnreadBoundary("s1", undefined, at("2026-09-12T21:00:00Z"));
    expect(unreadSince("s1")).toBeNull();
  });

  it("moves read-through only forward and ignores invalid inputs", () => {
    const t1 = at("2026-09-12T19:00:00Z");
    const t2 = at("2026-09-12T19:05:00Z");
    noteReadThrough("   ", t2);
    noteReadThrough("s1", Number.NaN);
    noteReadThrough("s1", Number.POSITIVE_INFINITY);
    captureUnreadBoundary("s1", undefined, t2 + UNREAD_ABSENCE_MS);
    expect(unreadSince("s1")).toBeNull();

    noteReadThrough("s1", t2);
    noteReadThrough("s1", t1);
    captureUnreadBoundary("s1", undefined, t2 + UNREAD_ABSENCE_MS);
    expect(unreadSince("s1")).toBe(t2);
  });

  it("publishes and clears presented row anchor instants per session", () => {
    const t1 = at("2026-09-12T19:00:00Z");
    const t2 = at("2026-09-12T19:02:00Z");
    expect(presentedRowInstant("s1")).toBeNull();
    notePresentedRowInstant("   ", t1);
    notePresentedRowInstant("s1", t1);
    expect(presentedRowInstant("s1")).toBe(t1);
    notePresentedRowInstant("s1", t1);
    expect(presentedRowInstant("s1")).toBe(t1);
    notePresentedRowInstant("s1", t2);
    expect(presentedRowInstant("s1")).toBe(t2);
    notePresentedRowInstant("s1", null);
    expect(presentedRowInstant("s1")).toBeNull();
  });

  it("uses the later of seen_at and read-through for both absence test and boundary", () => {
    const tRead = at("2026-09-12T19:04:00Z");
    noteReadThrough("s1", tRead);

    // Absence test uses tRead, not the older tSeen.
    captureUnreadBoundary("s1", "2026-09-12T19:00:00Z", tRead + UNREAD_ABSENCE_MS - 1);
    expect(unreadSince("s1")).toBeNull();

    // Boundary uses tRead when it is later than seen_at.
    captureUnreadBoundary("s1", "2026-09-12T19:00:00Z", tRead + UNREAD_ABSENCE_MS);
    expect(unreadSince("s1")).toBe(tRead);

    // Boundary uses seen_at when seen_at is later than read-through.
    const tLaterSeen = at("2026-09-12T19:10:00Z");
    captureUnreadBoundary("s1", "2026-09-12T19:10:00Z", tLaterSeen + UNREAD_ABSENCE_MS);
    expect(unreadSince("s1")).toBe(tLaterSeen);
  });

  it("satisfies I16 over generated visits of readable and post-leave rows", () => {
    const calendar = createCalendarTimeFormat({ locale: "en-US", timeZone: "America/Los_Angeles" });

    function mulberry32(seed: number): () => number {
      let state = seed >>> 0;
      return () => {
        state = (state + 0x6d2b79f5) >>> 0;
        let t = Math.imul(state ^ (state >>> 15), 1 | state);
        t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
        return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
      };
    }

    const base = at("2026-09-12T18:00:00Z");
    for (let seed = 1; seed <= 100; seed++) {
      resetUnreadBoundariesForTests();
      const rand = mulberry32(seed * 7919);
      const sessionId = `session-${seed}`;

      const hasSeenAt = rand() < 0.85;
      const seenAtMs = hasSeenAt ? base + Math.floor(rand() * 120_000) : null;
      const seenAtIso = seenAtMs !== null ? new Date(seenAtMs).toISOString() : undefined;

      // Rows that arrive while the session is readable (including possible timestamp skew).
      const readableCount = Math.floor(rand() * 12) + 1;
      const readableMessages: Message[] = [];
      let maxReadableMs: number | null = null;
      let cursor = base;
      for (let i = 0; i < readableCount; i++) {
        cursor += Math.floor(rand() * 30_000) + 1_000;
        const skewed = rand() < 0.15 ? Math.max(base, cursor - Math.floor(rand() * 15_000)) : cursor;
        if (maxReadableMs === null || skewed > maxReadableMs) maxReadableMs = skewed;
        noteReadThrough(sessionId, skewed);
        readableMessages.push({
          id: `r-${i}`,
          ord: i + 1,
          created_at: new Date(skewed).toISOString(),
          role: i % 2 === 0 ? "user" : "assistant",
          content: `r-${i}`,
          origin: i % 2 === 0 ? "user" : "model",
          authority: i % 2 === 0 ? "user" : "model",
          trust_tier: "trusted",
        } as Message);
      }

      const expectedBoundary =
        seenAtMs !== null && maxReadableMs !== null
          ? Math.max(seenAtMs, maxReadableMs)
          : (seenAtMs ?? maxReadableMs)!;

      // Rows that arrive after the session stopped being readable.
      const unreadCount = Math.floor(rand() * 8) + 1;
      const unreadMessages: Message[] = [];
      let afterCursor = expectedBoundary;
      for (let j = 0; j < unreadCount; j++) {
        afterCursor += Math.floor(rand() * 20_000) + 1_000;
        unreadMessages.push({
          id: `u-${j}`,
          ord: readableCount + j + 1,
          created_at: new Date(afterCursor).toISOString(),
          role: j % 2 === 0 ? "assistant" : "user",
          content: `u-${j}`,
          origin: j % 2 === 0 ? "model" : "user",
          authority: j % 2 === 0 ? "model" : "user",
          trust_tier: "trusted",
        } as Message);
      }

      // Absence test below threshold produces no unread boundary.
      captureUnreadBoundary(sessionId, seenAtIso, expectedBoundary + UNREAD_ABSENCE_MS - 1);
      expect(unreadSince(sessionId)).toBeNull();

      // Next visit after absence threshold captures the exact later instant.
      captureUnreadBoundary(sessionId, seenAtIso, expectedBoundary + UNREAD_ABSENCE_MS);
      const boundary = unreadSince(sessionId);
      expect(boundary).toBe(expectedBoundary);

      // Verify transcript-time-rows places the "New" line before the first post-leave row
      // and keeps every row that arrived while readable on the read side.
      const allMessages = [...readableMessages, ...unreadMessages];
      const items: DisplayTranscriptItem[] = allMessages.map((msg) =>
        msg.role === "user"
          ? { kind: "user", key: msg.id, text: msg.content }
          : { kind: "assistant", key: msg.id, text: msg.content },
      );
      const withTime = buildTranscriptTimeRows(items, {
        messageById: new Map(allMessages.map((msg) => [msg.id, msg])),
        turnClocks: {},
        unreadSince: boundary,
        dayKey: calendar.dayKey,
      }).items;
      const markerIndex = withTime.findIndex((item) => item.kind === "unread_marker");
      expect(markerIndex).toBeGreaterThan(-1);
      const firstUnreadIndex = withTime.findIndex((item) => item.key === "u-0");
      expect(markerIndex).toBeLessThan(firstUnreadIndex);
      for (const msg of readableMessages) {
        const msgIndex = withTime.findIndex((item) => item.key === msg.id);
        expect(msgIndex).toBeLessThan(markerIndex);
      }
    }
  });
});
