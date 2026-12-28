import { afterEach, describe, expect, it, vi } from "vitest";
import type { SourceWalkResponse } from "../../api/types.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { walkEffectFixture } from "../walk/walk-fixtures.ts";
import { loadTurnDiffs, resetTurnDiffsForTests, turnDiffsBaseline } from "./turn-diffs.ts";
import type { TurnDiffsAddress } from "./diffs-address.ts";

const TARGET: TurnDiffsAddress = { kind: "turn", sessionId: "s1", turn: 4, messageId: "s1-user-4" };

function page(files: SourceWalkResponse["files"], next?: string): SourceWalkResponse {
  return { baseline: "turn:s1,4", files, turns: [], commands: [], git_changes: [], commit_available: true, next_cursor: next };
}

function fileFixture(path: string, ordinals: number[]): SourceWalkResponse["files"][number] {
  return {
    file_id: `file-${path}`, root_id: "r1", path,
    changed_since_presented: false, unpresented_agent_effects: 0,
    tip: { state: "content", sha256: "tip" }, head_match: "unknown",
    effects: ordinals.map((ordinal) => ({ ...walkEffectFixture(`${path}-${ordinal}`, 4, ordinal), file_id: `file-${path}`, path })),
  };
}

afterEach(() => resetTurnDiffsForTests());

describe("the turn's changed files", () => {
  it("asks for the same baseline the review lens resolves for a turn", () => {
    expect(turnDiffsBaseline(TARGET)).toBe("turn:s1,4");
  });

  it("reads every page and groups a file's writes across them", async () => {
    const pages = [
      page([fileFixture("a.go", [9])], "9"),
      page([fileFixture("a.go", [3]), fileFixture("b.go", [2])]),
    ];
    let at = 0;
    const list = vi.fn(async (_projectId: string, _opts?: { baseline?: string; cursor?: string; sessionId?: string; markUserEdits?: boolean }) => pages[at++]!);
    const client = stubClient({ listProjectSourceWalk: list });

    const diffs = await loadTurnDiffs(client, "p1", TARGET, true);

    expect(list).toHaveBeenCalledTimes(2);
    expect(list.mock.calls[0]![1]).toMatchObject({ baseline: "turn:s1,4", sessionId: "s1", markUserEdits: true });
    expect(list.mock.calls[1]![1]).toMatchObject({ cursor: "9" });
    expect(diffs.files.map((file) => file.path)).toEqual(["a.go", "b.go"]);
    expect(diffs.files[0]!.effects).toHaveLength(2);
    expect(diffs.truncated).toBe(false);
  });

  it("shares one read between the tab and its reopens, and drops it when source moves", async () => {
    const list = vi.fn(async () => page([fileFixture("a.go", [3])]));
    const client = stubClient({ listProjectSourceWalk: list });

    await loadTurnDiffs(client, "p1", TARGET, true);
    await loadTurnDiffs(client, "p1", TARGET, true);
    expect(list).toHaveBeenCalledTimes(1);

    const { invalidateTurnDiffs } = await import("./turn-diffs.ts");
    invalidateTurnDiffs("p1");
    await loadTurnDiffs(client, "p1", TARGET, true);
    expect(list).toHaveBeenCalledTimes(2);
  });

  it("marking the person's own writes selects a different read", async () => {
    const list = vi.fn(async () => page([fileFixture("a.go", [3])]));
    const client = stubClient({ listProjectSourceWalk: list });
    await loadTurnDiffs(client, "p1", TARGET, true);
    await loadTurnDiffs(client, "p1", TARGET, false);
    expect(list).toHaveBeenCalledTimes(2);
  });

  it("refuses a cursor that would not advance rather than paging forever", async () => {
    const list = vi.fn(async () => page([fileFixture("a.go", [9])], "9"));
    const client = stubClient({ listProjectSourceWalk: list });
    await expect(loadTurnDiffs(client, "p1", TARGET, true)).rejects.toThrow(/completely/);
  });

  it("refuses a multi-page cursor cycle rather than looping indefinitely", async () => {
    const pages = [
      page([fileFixture("a.go", [9])], "opaque-A"),
      page([fileFixture("b.go", [7])], "opaque-B"),
      page([fileFixture("a.go", [5])], "opaque-A"),
    ];
    let at = 0;
    const list = vi.fn(async () => {
      if (at >= 200) throw new Error("unbounded cursor cycle");
      return pages[at++ % pages.length]!;
    });
    const client = stubClient({ listProjectSourceWalk: list });
    await expect(loadTurnDiffs(client, "p1", TARGET, true)).rejects.toThrow(/completely/);
    expect(list).toHaveBeenCalledTimes(3);
  });

  it("bounds endless distinct cursors yielding one unique file at MAX_WALK_PAGES and marks truncated", async () => {
    let n = 0;
    const list = vi.fn(async () => {
      if (n >= 200) throw new Error("unbounded distinct cursors");
      return page([fileFixture("a.go", [1000 - n])], `opaque-${++n}`);
    });
    const client = stubClient({ listProjectSourceWalk: list });
    const diffs = await loadTurnDiffs(client, "p1", TARGET, true);
    expect(diffs.truncated).toBe(true);
    expect(diffs.files.map((f) => f.file_id)).toEqual(["file-a.go"]);
    expect(diffs.files.map((f) => f.path)).toEqual(["a.go"]);
    expect(list).toHaveBeenCalledTimes(20);
  });

  it("marks truncated when a terminal page pushes total unique files past the 500-file cap", async () => {
    const first499 = Array.from({ length: 499 }, (_, i) => fileFixture(`f${String(i).padStart(3, "0")}.go`, [1000 - i]));
    const lastTwo = [fileFixture("f499.go", [501]), fileFixture("f500.go", [500])];
    const pages = [page(first499, "page-2"), page(lastTwo)];
    let at = 0;
    const list = vi.fn(async () => pages[at++]!);
    const client = stubClient({ listProjectSourceWalk: list });

    const diffs = await loadTurnDiffs(client, "p1", TARGET, true);
    expect(list).toHaveBeenCalledTimes(2);
    expect(diffs.truncated).toBe(true);
    expect(diffs.files).toHaveLength(500);
    expect(diffs.files[0]!.file_id).toBe("file-f000.go");
    expect(diffs.files[499]!.file_id).toBe("file-f499.go");
    expect(diffs.files.some((f) => f.file_id === "file-f500.go")).toBe(false);
  });

  it("reports complete inventory when exactly 500 unique files finish without a next cursor", async () => {
    const first499 = Array.from({ length: 499 }, (_, i) => fileFixture(`f${String(i).padStart(3, "0")}.go`, [1000 - i]));
    const finalOne = [fileFixture("f499.go", [501])];
    const pages = [page(first499, "page-2"), page(finalOne)];
    let at = 0;
    const list = vi.fn(async () => pages[at++]!);
    const client = stubClient({ listProjectSourceWalk: list });

    const diffs = await loadTurnDiffs(client, "p1", TARGET, true);
    expect(list).toHaveBeenCalledTimes(2);
    expect(diffs.truncated).toBe(false);
    expect(diffs.files).toHaveLength(500);
    expect(diffs.files[0]!.file_id).toBe("file-f000.go");
    expect(diffs.files[499]!.file_id).toBe("file-f499.go");
  });
});
