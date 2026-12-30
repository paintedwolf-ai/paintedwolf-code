import { beforeEach, describe, expect, it, vi } from "vitest";
import type { FindingLedgerEntry } from "../../api/types.ts";

const addToChat = vi.hoisted(() => vi.fn());
vi.mock("../../chat/composer/add-to-chat.ts", () => ({
  addToChat,
}));

import { fixFindingsPrompt, fixFindingsWithAgent } from "./fix-findings-with-agent.ts";

beforeEach(() => {
  addToChat.mockReset();
});

function entry(rule: string, path: string, line: number): FindingLedgerEntry {
  return {
    finding: {
      rule_id: rule,
      level: "high",
      message: `${rule} is unsafe here`,
      locations: [{ uri: path, start_line: line }],
      fingerprints: { primary: `fp-${rule}` },
      tool: { driver_id: "opengrep-sast", name: "opengrep" },
    },
    state: "open",
    scanner_id: "opengrep-sast",
    first_seen_at: "2026-09-01T10:00:00Z",
    last_seen_at: "2026-09-10T10:00:00Z",
    observations: 1,
  } as unknown as FindingLedgerEntry;
}

describe("fix findings with agent", () => {
  // The draft names each finding's line.
  it("names the location of a single finding", () => {
    const prompt = fixFindingsPrompt([entry("sql-concat", "internal/db/query.go", 12)]);
    expect(prompt).toContain("internal/db/query.go:12");
    expect(prompt).toContain("sql-concat");
  });

  it("lists every location when several were chosen", () => {
    const prompt = fixFindingsPrompt([
      entry("sql-concat", "internal/db/query.go", 12),
      entry("sql-concat", "internal/db/other.go", 40),
    ]);
    expect(prompt).toContain("2 findings from sql-concat");
    expect(prompt).toContain("- internal/db/query.go:12");
    expect(prompt).toContain("- internal/db/other.go:40");
  });

  it("says how many rules are involved when they differ", () => {
    const prompt = fixFindingsPrompt([
      entry("sql-concat", "a.go", 1),
      entry("weak-hash", "b.go", 2),
    ]);
    expect(prompt).toContain("2 security findings across 2 rules");
  });

  it("asks for a destination chat once and reuses it for every file", async () => {
    const destination = { projectId: "proj-1", sessionId: "chat-42" };
    addToChat.mockResolvedValue({ ok: true, destination });

    const res = await fixFindingsWithAgent({
      projectId: "proj-1",
      roots: [{ id: "r1", path: "/repo", is_primary: true }],
      entries: [
        entry("sql-concat", "a.go", 10),
        entry("weak-hash", "b.go", 20),
      ],
    });

    expect(res).toEqual({ ok: true });
    expect(addToChat).toHaveBeenCalledTimes(2);
    expect(addToChat.mock.calls[0]?.[1]).toEqual(
      expect.objectContaining({ destination: undefined, draftPrefill: expect.any(String) }),
    );
    expect(addToChat.mock.calls[1]?.[1]).toEqual(
      expect.objectContaining({ destination, draftPrefill: undefined }),
    );
  });

  it("stages each exact name once in the scanned root", async () => {
    const destination = { projectId: "p", sessionId: "chat" };
    addToChat.mockResolvedValue({ ok: true, destination });
    const paths = [" z", "z", "@other/file"];
    await fixFindingsWithAgent({
      projectId: "p",
      roots: [{ id: "lib", path: "/lib", label: "lib" }],
      entries: [...paths, "z"].map((path, i) => entry("rule", path, i + 1)),
    });
    expect(addToChat.mock.calls.map(([ref]) => [ref.rootId, ref.path])).toEqual(
      paths.map((path) => ["lib", path]),
    );
  });

  it("stops immediately when the user cancels choosing a destination chat", async () => {
    addToChat.mockResolvedValue({ ok: false, reason: "Canceled.", canceled: true });

    const res = await fixFindingsWithAgent({
      projectId: "proj-1",
      roots: [{ id: "r1", path: "/repo", is_primary: true }],
      entries: [
        entry("sql-concat", "a.go", 10),
        entry("weak-hash", "b.go", 20),
      ],
    });

    expect(res).toEqual({ ok: false, reason: "Canceled." });
    expect(addToChat).toHaveBeenCalledTimes(1);
  });
});
