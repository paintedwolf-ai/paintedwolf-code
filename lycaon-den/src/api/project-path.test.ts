import { describe, expect, it } from "vitest";
import { wireProject } from "./mocks/project-fixture.ts";
import {
  longestMatchingRoot,
  normalizeRepoRelativePath,
  relativeUnderRoot,
  resolveProjectFile,
} from "./project-path.ts";

describe("normalizeRepoRelativePath", () => {
  it("strips leading slashes", () => {
    expect(normalizeRepoRelativePath("/src/foo.ts")).toBe("src/foo.ts");
    expect(normalizeRepoRelativePath("  a/b  ")).toBe("a/b");
  });
});

describe("resolveProjectFile", () => {
  const twoRoots = {
    roots: [
      { id: "root-main", path: "/Users/me/repo", is_primary: true, label: "repo" },
      { id: "root-app", path: "/Users/me/app", is_primary: false, label: "App" },
    ],
  };

  it("resolves a host-qualified @label path under the labeled root", () => {
    expect(resolveProjectFile(twoRoots, "@app/src/a.ts", "macos")).toEqual({
      absolutePath: "/Users/me/app/src/a.ts",
      rootId: "root-app",
    });
    // The root itself, as a folder reference.
    expect(resolveProjectFile(twoRoots, "@app", "macos")).toEqual({
      absolutePath: "/Users/me/app",
      rootId: "root-app",
    });
  });

  it("rejects a label no root carries instead of guessing the primary root", () => {
    expect(resolveProjectFile(twoRoots, "@elsewhere/src/a.ts", "macos")).toEqual({
      error: "outside_roots",
    });
  });

  it("matches @label prefixes case-insensitively in either direction", () => {
    const lowerLabel = {
      roots: [
        { id: "root-main", path: "/Users/me/repo", is_primary: true, label: "repo" },
        { id: "root-app", path: "/Users/me/app", is_primary: false, label: "app" },
      ],
    };
    // Uppercase input against a lowercase stored label.
    expect(resolveProjectFile(lowerLabel, "@APP/src/a.ts", "macos")).toEqual({
      absolutePath: "/Users/me/app/src/a.ts",
      rootId: "root-app",
    });
    expect(resolveProjectFile(lowerLabel, "@APP", "macos")).toEqual({
      absolutePath: "/Users/me/app",
      rootId: "root-app",
    });
    // Mixed case against the existing mixed-case label.
    expect(resolveProjectFile(twoRoots, "@App/src/a.ts", "macos")).toEqual({
      absolutePath: "/Users/me/app/src/a.ts",
      rootId: "root-app",
    });
  });

  it("resolves a bare path under the session's active root when active ≠ primary", () => {
    expect(
      resolveProjectFile({ ...twoRoots, activeRootId: "root-app" }, "src/a.ts", "macos"),
    ).toEqual({
      absolutePath: "/Users/me/app/src/a.ts",
      rootId: "root-app",
    });
    // The active root itself, as a folder reference.
    expect(
      resolveProjectFile({ ...twoRoots, activeRootId: "root-app" }, ".", "macos"),
    ).toEqual({
      absolutePath: "/Users/me/app",
      rootId: "root-app",
    });
  });

  it("falls back to the primary root only when no active root is named", () => {
    for (const activeRootId of [undefined, "", "   "]) {
      expect(
        resolveProjectFile({ ...twoRoots, activeRootId }, "src/a.ts", "macos"),
      ).toEqual({
        absolutePath: "/Users/me/repo/src/a.ts",
        rootId: "root-main",
      });
    }
  });

  it("resolves nothing beneath an active root that is gone, but still a path that names its own root", () => {
    const gone = { ...twoRoots, activeRootId: "root-gone" };
    for (const path of ["src/a.ts", "."]) {
      expect(resolveProjectFile(gone, path, "macos")).toEqual({ error: "outside_roots" });
    }
    for (const path of ["@app/src/a.ts", "/Users/me/app/src/a.ts"]) {
      expect(resolveProjectFile(gone, path, "macos")).toEqual({
        absolutePath: "/Users/me/app/src/a.ts",
        rootId: "root-app",
      });
    }
  });

  it("fails closed when a bare path escapes the active root", () => {
    const nested = {
      roots: [
        { id: "outer", path: "/work/mono", is_primary: true },
        { id: "inner", path: "/work/mono/packages/app", is_primary: false },
      ],
      activeRootId: "inner",
    };
    expect(resolveProjectFile(nested, "../../../elsewhere.ts", "macos")).toEqual({
      error: "outside_roots",
    });
  });

  it("prefers a stored part root_id over the session's active root", () => {
    // Legacy message part pinned to root-app: the pin scopes resolution even
    // when the session's active root is a different one.
    expect(
      "error" in resolveProjectFile(
        { roots: twoRoots.roots.filter((r) => r.id === "root-app"), activeRootId: "root-main" },
        "/Users/me/app/src/a.ts",
      ),
    ).toBe(false);
    // The same path is not resolvable when pinned to the primary root.
    expect(
      "error" in resolveProjectFile(
        { roots: twoRoots.roots.filter((r) => r.id === "root-main"), activeRootId: "root-app" },
        "/Users/me/app/src/a.ts",
      ),
    ).toBe(true);
    // Unpinned legacy part: the bare path resolves under the active root.
    expect(
      "error" in resolveProjectFile(
        { roots: twoRoots.roots, activeRootId: "root-app" },
        "src/a.ts",
      ),
    ).toBe(false);
  });

  it("joins under the sole / primary root", () => {
    const project = wireProject("/Users/me/repo");
    const got = resolveProjectFile(project, "src/main.ts", "macos");
    expect(got).toEqual({
      absolutePath: "/Users/me/repo/src/main.ts",
      rootId: "proj-1-root",
    });
  });

  it.each([
    ["macos", "/Users/me/repo", "/Users/me/repo/src/a\\b.ts", "src/a\\b.ts"],
    ["linux", "/Users/me/repo", "/Users/me/repo/src/a\\b.ts", "src/a\\b.ts"],
    ["windows", "C:/Users/me/repo", "C:\\Users\\me\\repo\\src\\a\\b.ts", "src/a/b.ts"],
  ] as const)("reads a backslash as the %s host does", (platform, root, absolutePath, relative) => {
    expect(resolveProjectFile(wireProject(root), "src/a\\b.ts", platform)).toEqual({
      absolutePath,
      rootId: "proj-1-root",
    });
    expect(relativeUnderRoot(`${root}/src/a\\b.ts`, root, platform)).toBe(relative);
  });

  it("picks longest matching root for absolute paths (nested roots)", () => {
    const project = {
      roots: [
        { id: "outer", path: "/work/mono", is_primary: true },
        { id: "inner", path: "/work/mono/packages/app", is_primary: false },
      ],
    };
    const got = resolveProjectFile(
      project,
      "/work/mono/packages/app/src/x.ts",
      "macos",
    );
    expect(got).toEqual({
      absolutePath: "/work/mono/packages/app/src/x.ts",
      rootId: "inner",
    });
  });

  it("joins relative under primary then re-controls via longest prefix", () => {
    const project = {
      roots: [
        { id: "outer", path: "/work/mono", is_primary: true },
        { id: "inner", path: "/work/mono/packages/app", is_primary: false },
      ],
    };
    // Relative join under primary yields a path contained by the longer inner root.
    const got = resolveProjectFile(
      project,
      "packages/app/src/x.ts",
      "macos",
    );
    expect(got).toEqual({
      absolutePath: "/work/mono/packages/app/src/x.ts",
      rootId: "inner",
    });
  });

  it("fails closed when absolute path is outside all roots", () => {
    const project = wireProject("/Users/me/repo");
    const got = resolveProjectFile(project, "/tmp/elsewhere.ts", "macos");
    expect(got).toEqual({ error: "outside_roots" });
  });

  it("fails closed on empty path and empty roots", () => {
    expect(resolveProjectFile(wireProject("/r"), "  ", "macos")).toEqual({
      error: "empty_path",
    });
    expect(resolveProjectFile({ roots: [] }, "a.ts", "macos")).toEqual({
      error: "no_roots",
    });
  });

  it("rejects .. escape that leaves the root", () => {
    const project = wireProject("/Users/me/repo");
    const got = resolveProjectFile(project, "../../etc/passwd", "macos");
    expect(got).toEqual({ error: "outside_roots" });
  });

  it("joins under Windows drive roots", () => {
    const project = {
      roots: [
        { id: "win", path: "C:\\Users\\me\\repo", is_primary: true },
      ],
    };
    const got = resolveProjectFile(project, "src/a.ts", "windows");
    expect(got).toEqual({
      absolutePath: "C:\\Users\\me\\repo\\src\\a.ts",
      rootId: "win",
    });
  });

  it("always preserves trailing whitespace in paths while rejecting blank-only paths", () => {
    const project = wireProject("/Users/me/repo");
    expect(resolveProjectFile(project, "brief.pdf ", "macos")).toEqual({
      absolutePath: "/Users/me/repo/brief.pdf ",
      rootId: "proj-1-root",
    });
    expect(resolveProjectFile(project, "/Users/me/repo/brief.pdf ", "macos")).toEqual({
      absolutePath: "/Users/me/repo/brief.pdf ",
      rootId: "proj-1-root",
    });
    expect(resolveProjectFile(twoRoots, "@app/brief.pdf ", "macos")).toEqual({
      absolutePath: "/Users/me/app/brief.pdf ",
      rootId: "root-app",
    });
    expect(relativeUnderRoot("/Users/me/repo/brief.pdf ", "/Users/me/repo", "macos")).toBe("brief.pdf ");
    expect(longestMatchingRoot("/Users/me/repo/brief.pdf ", twoRoots.roots, "macos")?.id).toBe("root-main");
    expect(resolveProjectFile(project, "   ", "macos")).toEqual({
      error: "empty_path",
    });
  });

});

describe("longestMatchingRoot", () => {
  it("returns undefined when nothing matches", () => {
    expect(
      longestMatchingRoot("/a/b", [{ id: "x", path: "/z" }], "macos"),
    ).toBeUndefined();
  });
});
