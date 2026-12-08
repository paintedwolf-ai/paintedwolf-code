import { describe, expect, it } from "vitest";
import {
  RENDER_NEUTRAL_MESSAGE_KEYS,
  latestMessageSnapshot,
  messageLiveFieldsEqual,
  messagesEqual,
} from "./messages-equal.ts";
import type { Message } from "../../../api/types.ts";
import { readHostCorpus } from "../../../test/host-corpus.ts";

const assistant = (
  id: string,
  content: string,
  tool_calls?: Message["tool_calls"],
): Message => ({
  id,
  role: "assistant", origin: "model" as const, authority: "none" as const, trust_tier: "trusted" as const,
  content,
  created_at: "t",
  tool_calls,
});

describe("latestMessageSnapshot", () => {
  it("an absent tool_calls in the newer snapshot clears the batch", () => {
    // A commit snapshot without tool calls clears the pending batch.
    const existing: Message = {
      ...assistant("a1", "The web-researcher leg failed.", [
        { id: "call_progress", name: "update_progress", args: {} },
      ]),
      kind: "draft",
      draft_status: "live",
      seq: 443,
    };
    const commit: Message = {
      ...assistant("a1", "The web-researcher leg failed."),
      kind: "draft",
      draft_status: "committed",
      seq: 445,
    };
    const kept = latestMessageSnapshot(existing, commit);
    expect(kept).toBe(commit);
    expect(kept.tool_calls).toBeUndefined();
  });

  it("keeps the existing row when the incoming snapshot is strictly older", () => {
    const existing: Message = { ...assistant("a1", "newer"), seq: 10 };
    const stale: Message = { ...assistant("a1", "older"), seq: 9 };
    expect(latestMessageSnapshot(existing, stale)).toBe(existing);
  });

  it("adopts an equal-seq snapshot (idempotent re-send)", () => {
    const existing: Message = { ...assistant("a1", "row"), seq: 7 };
    const resend: Message = { ...assistant("a1", "row"), seq: 7 };
    expect(latestMessageSnapshot(existing, resend)).toBe(resend);
  });

  it("adopts an unsequenced snapshot when the row has never been seq'd", () => {
    // Live deltas can update a row without a durable sequence.
    const existing: Message = assistant("a1", "row");
    const unsequenced: Message = assistant("a1", "replacement");
    expect(latestMessageSnapshot(existing, unsequenced)).toBe(unsequenced);
  });

  it("adopts an unsequenced delta while the existing row is still streaming", () => {
    // Checkpointed rows continue accepting live deltas until completion.
    const existing: Message = {
      ...assistant("a1", "row"),
      seq: 7,
      status: "streaming",
    };
    const unsequenced: Message = { ...assistant("a1", "replacement"), status: "streaming" };
    expect(latestMessageSnapshot(existing, unsequenced)).toBe(unsequenced);
  });

  it("rejects an unsequenced delta once the row is a seq'd, finalized snapshot", () => {
    // Unsequenced live deltas cannot replace a settled durable row.
    const existing: Message = {
      ...assistant("a1", "the fix landed"),
      seq: 7,
      status: "complete",
    };
    const staleProjection: Message = assistant("a1", "the fix lan");
    expect(latestMessageSnapshot(existing, staleProjection)).toBe(existing);
  });

  it("a genuinely higher-seq durable write wins even over a finalized row", () => {
    const existing: Message = {
      ...assistant("a1", "the fix landed"),
      seq: 7,
      status: "complete",
    };
    const nextDurableWrite: Message = { ...assistant("a1", "edited"), seq: 8 };
    expect(latestMessageSnapshot(existing, nextDurableWrite)).toBe(nextDurableWrite);
  });

  it("replaces every field wholesale — absent means gone", () => {
    const existing: Message = {
      ...assistant("a1", "the fix landed"),
      seq: 3,
      workflow_run_id: "0ea26756-a763-4c2a-b933-fa6b64064a20",
      grounding: {
        traced: true,
        checks: [
          { id: "path_citations", label: "Path citations", status: "passed" as const },
        ],
      },
    };
    const snapshot: Message = { ...assistant("a1", "the fix landed"), seq: 4 };
    const kept = latestMessageSnapshot(existing, snapshot);
    expect(kept.workflow_run_id).toBeUndefined();
    expect(kept.grounding).toBeUndefined();
  });
});

/** Every message row the host answered or published in its conformance sweep. */
function corpusMessages(): Message[] {
  const corpus = readHostCorpus();
  const rows: Message[] = [];
  for (const exchange of corpus.exchanges) {
    const transcript = (exchange.body as { transcript?: { messages?: Message[] } } | undefined)?.transcript;
    rows.push(...(transcript?.messages ?? []));
  }
  for (const envelope of corpus.events) {
    if (envelope.topic === "message") rows.push(envelope.data.message);
  }
  return rows;
}

type Path = readonly (string | number)[];

/** Every position inside a value, the value itself first. */
function pathsWithin(value: unknown, path: Path = []): Path[] {
  const paths: Path[] = [path];
  if (Array.isArray(value)) {
    value.forEach((item, index) => paths.push(...pathsWithin(item, [...path, index])));
  } else if (value !== null && typeof value === "object") {
    for (const [key, item] of Object.entries(value)) paths.push(...pathsWithin(item, [...path, key]));
  }
  return paths;
}

/** A value of the same shape that differs from the given one. */
function changed(value: unknown): unknown {
  if (typeof value === "string") return `${value}+`;
  if (typeof value === "number") return value + 1;
  if (typeof value === "boolean") return !value;
  if (Array.isArray(value)) return [...value, null];
  if (value !== null && typeof value === "object") return { ...value, changed: true };
  return "changed";
}

function withoutKey(message: Message, key: string): Message {
  const { [key]: _removed, ...rest } = message as Record<string, unknown>;
  return rest as Message;
}

function withChange(message: Message, path: Path): Message {
  const copy = structuredClone(message) as Record<string | number, unknown>;
  let parent: Record<string | number, unknown> = copy;
  for (const step of path.slice(0, -1)) parent = parent[step] as Record<string | number, unknown>;
  const last = path[path.length - 1]!;
  parent[last] = changed(parent[last]);
  return copy as unknown as Message;
}

const renderNeutral = new Set<string>(Object.keys(RENDER_NEUTRAL_MESSAGE_KEYS));
const messages = corpusMessages();

describe("messageLiveFieldsEqual", () => {
  it("keeps a deep copy of every message equal", () => {
    expect(messages.length).toBeGreaterThan(0);
    for (const message of messages) {
      expect(messageLiveFieldsEqual(message, structuredClone(message))).toBe(true);
    }
  });

  it("detects a change anywhere inside every compared key", () => {
    for (const message of messages) {
      for (const [key, value] of Object.entries(message)) {
        if (renderNeutral.has(key)) continue;
        for (const inner of pathsWithin(value)) {
          const path = [key, ...inner];
          const patched = withChange(message, path);
          expect(messageLiveFieldsEqual(message, patched), path.join(".")).toBe(false);
          expect(messageLiveFieldsEqual(patched, message), path.join(".")).toBe(false);
        }
      }
    }
  });

  it("detects every compared key leaving or arriving", () => {
    for (const message of messages) {
      for (const key of Object.keys(message)) {
        if (renderNeutral.has(key)) continue;
        const without = withoutKey(message, key);
        expect(messageLiveFieldsEqual(message, without), key).toBe(false);
        expect(messageLiveFieldsEqual(without, message), key).toBe(false);
      }
    }
  });

  it("compares a key the wire has not declared yet", () => {
    for (const message of messages) {
      const extended = { ...message, ["undeclared_field"]: {} } as Message;
      expect(messageLiveFieldsEqual(message, extended)).toBe(false);
    }
  });

  it("ignores every declared render-neutral key", () => {
    for (const message of messages) {
      for (const key of renderNeutral) {
        const patched = { ...message, [key]: changed((message as Record<string, unknown>)[key] ?? 0) };
        expect(messageLiveFieldsEqual(message, patched as Message), key).toBe(true);
      }
    }
  });

  it("treats undefined and null as an absent key", () => {
    for (const message of messages) {
      for (const key of Object.keys(message)) {
        const without = withoutKey(message, key);
        for (const omitted of [undefined, null]) {
          const spelled = { ...without, [key]: omitted } as Message;
          expect(messageLiveFieldsEqual(without, spelled), key).toBe(true);
        }
      }
    }
  });
});

describe("messagesEqual", () => {
  const rows = messages.filter((message, index) =>
    messages.findIndex(other => other.id === message.id) === index);

  it("keeps a deep copy of the rows equal", () => {
    expect(messagesEqual(rows, structuredClone(rows))).toBe(true);
  });

  it("detects a changed, missing, added or reordered row", () => {
    for (let index = 0; index < rows.length; index++) {
      const changedRow = rows.slice();
      changedRow[index] = withChange(rows[index]!, ["content"]);
      expect(messagesEqual(rows, changedRow)).toBe(false);
      expect(messagesEqual(rows, rows.filter((_, other) => other !== index))).toBe(false);
    }
    expect(messagesEqual(rows, [...rows, rows[0]!])).toBe(false);
    expect(messagesEqual(rows, rows.slice().reverse())).toBe(rows.length < 2);
  });
});
