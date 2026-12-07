import { describe, expect, it } from "vitest";
import type { ViewContext } from "../../api/types.ts";
import { fitName, viewPlaces } from "./view-places.ts";

const nothing: ViewContext = { editors: [], diffs: [], findings: [] };

describe("viewPlaces", () => {
  it("keeps the agent's order and opens each place where it was", () => {
    const places = viewPlaces({
      editors: [
        { root_id: "a", path: "src/login.go", display_path: "src/login.go", unsaved: true, selection: { start_line: 42, end_line: 88, cursor: false } },
        { root_id: "b", path: "guide.md", display_path: "@docs/guide.md", unsaved: false, selection: { start_line: 7, end_line: 7, cursor: true } },
        { root_id: "a", path: "main.go", display_path: "main.go", unsaved: false, selection: { start_line: 3, end_line: 3, cursor: false } },
      ],
      diffs: [{ root_id: "a", path: "refresh.go", display_path: "refresh.go" }],
      folder: { root_id: "a", path: "src/auth", display_path: "src/auth" },
      search: { query: "LegacyToken", hit: { root_id: "a", path: "src/token.go", display_path: "src/token.go", line: 12 } },
      findings: [
        { fingerprint: "a", rule_id: "go.sqli", level: "high", location: { root_id: "a", path: "src/db.go", display_path: "src/db.go" } },
        { fingerprint: "b", rule_id: "deps.vuln", level: "critical" },
      ],
    });
    expect(places.map(({ name, lines, icon }) => [icon, name, lines])).toEqual([
      ["file", "login.go", ":42–88"],
      ["file", "guide.md", undefined],
      ["file", "main.go", ":3"],
      ["diff", "refresh.go", undefined],
      ["folder", "auth", undefined],
      ["search", "“LegacyToken”", undefined],
      ["shield", "go.sqli", undefined],
      ["shield", "deps.vuln", undefined],
    ]);
    expect(places.map((place) => place.target)).toEqual([
      { rootId: "a", path: "src/login.go", entryKind: "file", startLine: 42, endLine: 88 },
      { rootId: "b", path: "guide.md", entryKind: "file", startLine: 7, endLine: undefined },
      { rootId: "a", path: "main.go", entryKind: "file", startLine: 3, endLine: 3 },
      { rootId: "a", path: "refresh.go", entryKind: "file" },
      { rootId: "a", path: "src/auth", entryKind: "folder" },
      { rootId: "a", path: "src/token.go", entryKind: "file", startLine: 12 },
      { rootId: "a", path: "src/db.go", entryKind: "file", startLine: undefined },
      undefined,
    ]);
  });

  it("names an outside file without its host folders and opens it by identity", () => {
    const path = "private/scratch/board.json";
    const [place] = viewPlaces({ ...nothing, editors: [{ root_id: "outside", path, display_path: `/${path}`, file_id: "file", unsaved: false }] });
    expect(place!.name).toBe("board.json");
    expect(`${place!.tip} ${place!.detail}`).not.toContain("scratch");
    expect(place!.target).toMatchObject({ rootId: "outside", path, fileId: "file" });
  });

  it("offers no way to open an outside place that has no identity", () => {
    const [place] = viewPlaces({ ...nothing, diffs: [{ root_id: "outside", path: "a/b.txt", display_path: "/a/b.txt" }] });
    expect(place!.target).toBeUndefined();
  });

  it("has no places for an empty view", () => {
    expect(viewPlaces(nothing)).toEqual([]);
  });

  it("inserts worker files after editors and qualifies worker folders (WW07 / D16)", () => {
    const places = viewPlaces({
      editors: [{ root_id: "r1", path: "src/config.ts", display_path: "src/config.ts", unsaved: false }],
      worker_files: [
        {
          workspace_key: "ws-a",
          worker_name: "worker-a",
          root_id: "r1",
          path: "src/config.ts",
          display_path: "src/config.ts",
          selection: { start_line: 4, end_line: 9, cursor: false },
        },
        {
          workspace_key: "ws-b",
          worker_name: "worker-b",
          root_id: "r2",
          path: "src/config.ts",
          display_path: "@R2/src/config.ts",
          selection: { start_line: 13, end_line: 13, cursor: true },
        },
      ],
      diffs: [{ root_id: "r1", path: "src/diff.ts", display_path: "src/diff.ts" }],
      folder: {
        root_id: "r1",
        path: "src/api",
        display_path: "src/api",
        workspace_key: "ws-a",
        worker_name: "worker-a",
      },
      findings: [],
    });

    expect(places.map(({ icon, name, lines }) => [icon, name, lines])).toEqual([
      ["file", "config.ts", undefined],
      ["file", "worker-a · src/config.ts", ":4–9"],
      ["file", "worker-b · @R2/src/config.ts", undefined],
      ["diff", "diff.ts", undefined],
      ["folder", "worker-a · src/api", undefined],
    ]);
    expect(places[1]!.target).toEqual({
      rootId: "r1",
      path: "src/config.ts",
      workspaceKey: "ws-a",
      workerName: "worker-a",
      entryKind: "file",
      startLine: 4,
      endLine: 9,
    });
    expect(places[2]!.target).toEqual({
      rootId: "r2",
      path: "src/config.ts",
      workspaceKey: "ws-b",
      workerName: "worker-b",
      entryKind: "file",
      startLine: 13,
      endLine: undefined,
    });
    expect(places[4]!.target).toEqual({
      rootId: "r1",
      path: "src/api",
      workspaceKey: "ws-a",
      workerName: "worker-a",
      entryKind: "folder",
    });
  });
});

describe("fitName", () => {
  const measure = (text: string) => text.length;

  it.each([
    ["settings-controller.test.tsx", 18, "test.tsx"],
    ["a-long-document-name.md", 12, "md"],
    ["a_long_name_without_an_extension", 16, "xtension"],
  ])("cuts the middle of %s to %d", (name, width, ending) => {
    const fitted = fitName(name, width, measure);
    expect(measure(fitted)).toBeLessThanOrEqual(width);
    expect(fitted.endsWith(`…${ending}`)).toBe(true);
    expect(name.startsWith(fitted.slice(0, fitted.indexOf("…")))).toBe(true);
    expect(fitted).not.toMatch(/[-._]…/);
  });

  it("leaves a name that fits whole", () => {
    expect(fitName("README.md", 9, measure)).toBe("README.md");
  });

  it("keeps a start and the ending when nothing fits", () => {
    expect(fitName("controller.test.tsx", 0, measure)).toBe("c…test.tsx");
  });
});
