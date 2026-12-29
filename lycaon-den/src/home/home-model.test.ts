import { describe, expect, it } from "vitest";
import type { ProjectSummary } from "../project/project-summary.ts";
import {
  draftCount,
  projectsForSection,
  sortProjectSummaries,
} from "./home-model.ts";

function summary(over: Partial<ProjectSummary> & { id: string }): ProjectSummary {
  return {
    id: over.id,
    displayName: over.displayName ?? over.id,
    folders: [],
    primaryFolder: null,
    folderLabel: "No folder",
    sessionCount: 0,
    chatCountLabel: "0 chats",
    lastActivityLabel: "new",
    lastActivityAtMs: over.lastActivityAtMs ?? null,
    starred: over.starred ?? false,
    isDraft: over.isDraft ?? false,
    coverArtifactId: over.coverArtifactId ?? null,
    coverRootSessionId: over.coverRootSessionId ?? null,
  };
}

const rows: ProjectSummary[] = [
  summary({ id: "saved" }),
  summary({ id: "starred-saved", starred: true }),
  summary({ id: "draft", isDraft: true }),
  summary({ id: "starred-draft", isDraft: true, starred: true }),
];

describe("projectsForSection", () => {
  it("keeps drafts out of recents, includes them in all, and honors stars across project states", () => {
    expect(projectsForSection(rows, "recents").map((r) => r.id)).toEqual([
      "saved",
      "starred-saved",
    ]);
    expect(projectsForSection(rows, "all").map((r) => r.id)).toEqual([
      "saved",
      "starred-saved",
      "draft",
      "starred-draft",
    ]);
    expect(projectsForSection(rows, "starred").map((r) => r.id)).toEqual([
      "starred-saved",
      "starred-draft",
    ]);
  });

  it("shows only drafts in the drafts section", () => {
    expect(projectsForSection(rows, "drafts").map((r) => r.id)).toEqual([
      "draft",
      "starred-draft",
    ]);
  });
});

describe("draftCount", () => {
  it("counts only draft projects", () => {
    expect(draftCount(rows)).toBe(2);
  });
});

describe("sortProjectSummaries", () => {
  it("sorts by name ascending and descending with id tiebreaker on duplicate names", () => {
    const list = [
      summary({ id: "b-2", displayName: "Beta" }),
      summary({ id: "b-1", displayName: "beta" }),
      summary({ id: "a", displayName: "Alpha" }),
      summary({ id: "c", displayName: "Charlie" }),
    ];
    for (const input of [list, [...list].reverse()]) {
      expect(sortProjectSummaries(input, "name", "asc").map((r) => r.id)).toEqual([
        "a",
        "b-1",
        "b-2",
        "c",
      ]);
      expect(sortProjectSummaries(input, "name", "desc").map((r) => r.id)).toEqual([
        "c",
        "b-1",
        "b-2",
        "a",
      ]);
    }
  });

  it("sorts by updated with displayName and id tiebreakers across equal activity and reversed input", () => {
    const list = [
      summary({ id: "zero-b", displayName: "Zero", lastActivityAtMs: 0 }),
      summary({ id: "null-a", displayName: "Null", lastActivityAtMs: null }),
      summary({ id: "mid-b2", displayName: "Beta", lastActivityAtMs: 200 }),
      summary({ id: "mid-b1", displayName: "beta", lastActivityAtMs: 200 }),
      summary({ id: "mid-a", displayName: "Alpha", lastActivityAtMs: 200 }),
      summary({ id: "new", displayName: "Newest", lastActivityAtMs: 300 }),
    ];
    for (const input of [list, [...list].reverse()]) {
      expect(sortProjectSummaries(input, "updated", "desc").map((r) => r.id)).toEqual([
        "new",
        "mid-a",
        "mid-b1",
        "mid-b2",
        "null-a",
        "zero-b",
      ]);
      expect(sortProjectSummaries(input, "updated", "asc").map((r) => r.id)).toEqual([
        "null-a",
        "zero-b",
        "mid-a",
        "mid-b1",
        "mid-b2",
        "new",
      ]);
    }
  });
});
