import { describe, expect, it } from "vitest";
import { filterProjects, nextIndex } from "./project-launcher-model.ts";
import type { ProjectSummary } from "./project-summary.ts";

const summaries: ProjectSummary[] = [
  {
    id: "p1",
    displayName: "Alpha",
    folders: ["/repo/alpha"],
    primaryFolder: "/repo/alpha",
    folderLabel: "/repo/alpha",
    sessionCount: 2,
    chatCountLabel: "2 chats",
    lastActivityLabel: "1h ago",
    lastActivityAtMs: null,
    starred: false,
    isDraft: false,
    coverArtifactId: null,
    coverRootSessionId: null,
  },
  {
    id: "p2",
    displayName: "Beta",
    folders: ["/repo/beta"],
    primaryFolder: "/repo/beta",
    folderLabel: "/repo/beta",
    sessionCount: 1,
    chatCountLabel: "1 chat",
    lastActivityLabel: "new",
    lastActivityAtMs: null,
    starred: false,
    isDraft: false,
    coverArtifactId: null,
    coverRootSessionId: null,
  },
];

describe("project-launcher-model", () => {
  it("filters by name and folder path", () => {
    expect(filterProjects(summaries, "alp").map((p) => p.id)).toEqual(["p1"]);
    expect(filterProjects(summaries, "repo/beta").map((p) => p.id)).toEqual(["p2"]);
  });

  it("matches name subsequences, ranking substrings first", () => {
    // "ba" is not a substring of "Alpha" but no subsequence either; "aa" is a
    // subsequence of Alpha (A..a) and nothing in Beta.
    expect(filterProjects(summaries, "aa").map((p) => p.id)).toEqual(["p1"]);
    // Both contain "a"; Alpha has it at position 0 → substring rank ties break
    // by match position, so Beta ("a" at index 3) sorts after Alpha.
    expect(filterProjects(summaries, "a").map((p) => p.id)).toEqual(["p1", "p2"]);

    // Even when a subsequence match appears earlier in input order, a substring match wins;
    // folder-only matches still find a project whose display name does not match.
    const ordered: ProjectSummary[] = [
      { ...summaries[0]!, id: "subseq", displayName: "A_b_c", folders: ["/work/other"], primaryFolder: "/work/other", folderLabel: "/work/other" },
      { ...summaries[1]!, id: "substr", displayName: "zzabc", folders: ["/work/distinct-dir"], primaryFolder: "/work/distinct-dir", folderLabel: "/work/distinct-dir" },
    ];
    expect(filterProjects(ordered, "abc").map((p) => p.id)).toEqual(["substr", "subseq"]);
    expect(filterProjects(ordered, "distinct-dir").map((p) => p.id)).toEqual(["substr"]);
  });

  it("keeps caller order (recent-first) on an empty query", () => {
    expect(filterProjects(summaries, "  ").map((p) => p.id)).toEqual(["p1", "p2"]);
  });

  it("wraps keyboard index", () => {
    expect(nextIndex(1, 2, 1)).toBe(0);
    expect(nextIndex(0, 2, -1)).toBe(1);
  });
});
