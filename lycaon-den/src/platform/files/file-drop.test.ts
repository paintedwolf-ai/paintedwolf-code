// @vitest-environment jsdom
import { describe, expect, it } from "vitest";
import { classifyDroppedItem, DROP_REJECT_MISSING, type DroppedItem } from "./file-drop.ts";
import { relativeUnderRoot } from "../../api/project-path.ts";

const roots = [
  { id: "root-a", path: "/proj", is_primary: true },
] as const;

describe("classifyDroppedItem", () => {
  it("web File → web-file", () => {
    const file = new File(["hi"], "note.txt", { type: "text/plain" });
    const item: DroppedItem = { source: "file", file };
    expect(classifyDroppedItem(item, "proj-1", roots, null, "linux")).toEqual({
      kind: "web-file",
      file,
    });
  });

  it("in-root folder → path-folder", () => {
    const item: DroppedItem = {
      source: "path",
      absolutePath: "/proj/src",
    };
    expect(
      classifyDroppedItem(item, "proj-1", roots, "folder", "linux"),
    ).toEqual({
      kind: "path-folder",
      projectId: "proj-1",
      rootId: "root-a",
      path: "src",
    });
  });

  it("in-root non-image file → path-file", () => {
    const item: DroppedItem = {
      source: "path",
      absolutePath: "/proj/src/main.go",
    };
    expect(classifyDroppedItem(item, "proj-1", roots, "file", "linux")).toEqual(
      {
        kind: "path-file",
        absolutePath: "/proj/src/main.go",
        projectId: "proj-1",
        rootId: "root-a",
        path: "src/main.go",
      },
    );
  });

  it("in-root image keeps a live path for host perception and editing", () => {
    expect(classifyDroppedItem({ source: "path", absolutePath: "/proj/assets/shot.png" }, "proj-1", roots, "file", "linux")).toEqual({
      kind: "path-file", projectId: "proj-1", rootId: "root-a", path: "assets/shot.png", absolutePath: "/proj/assets/shot.png",
    });
  });

  it("in-root screen recording → projected-file, so its frames reach the model", () => {
    const item: DroppedItem = { source: "path", absolutePath: "/proj/recordings/bug.mov" };
    expect(classifyDroppedItem(item, "proj-1", roots, "file", "linux")).toEqual({
      kind: "projected-file",
      absolutePath: "/proj/recordings/bug.mov",
      rootId: "root-a", projectId: "proj-1", path: "recordings/bug.mov",
    });
  });

  it("out-of-root regular file → external-file reference", () => {
    const item: DroppedItem = {
      source: "path",
      absolutePath: "/other/secret.png",
    };
    expect(classifyDroppedItem(item, "proj-1", roots, "file", "linux")).toEqual(
      {
        kind: "external-file",
        absolutePath: "/other/secret.png",
      },
    );
  });

  it("out-of-root folder → external-folder reference", () => {
    const item: DroppedItem = {
      source: "path",
      absolutePath: "/tmp/folder",
    };
    expect(
      classifyDroppedItem(item, "proj-1", roots, "folder", "linux"),
    ).toEqual({
      kind: "external-folder",
      absolutePath: "/tmp/folder",
    });
  });

  it("missing under root → reject", () => {
    const item: DroppedItem = {
      source: "path",
      absolutePath: "/proj/gone.txt",
    };
    expect(
      classifyDroppedItem(item, "proj-1", roots, "missing", "linux"),
    ).toEqual({
      kind: "reject",
      reason: DROP_REJECT_MISSING,
    });
  });

  it("sibling-prefix files are external imports, never project references", () => {
    const item: DroppedItem = {
      source: "path",
      absolutePath: "/proj-evil/a.txt",
    };
    expect(classifyDroppedItem(item, "proj-1", roots, "file", "linux")).toEqual(
      {
        kind: "external-file",
        absolutePath: "/proj-evil/a.txt",
      },
    );
  });

  it("preserves trailing whitespace on distinct POSIX sibling files and sibling roots", () => {
    expect(
      classifyDroppedItem(
        { source: "path", absolutePath: "/tmp/report " },
        "proj-1",
        roots,
        "file",
        "linux",
      ),
    ).toEqual({
      kind: "external-file",
      absolutePath: "/tmp/report ",
    });

    expect(
      classifyDroppedItem(
        { source: "path", absolutePath: "/proj/notes " },
        "proj-1",
        roots,
        "file",
        "linux",
      ),
    ).toEqual({
      kind: "path-file",
      projectId: "proj-1",
      rootId: "root-a",
      path: "notes ",
      absolutePath: "/proj/notes ",
    });

    // A sibling root with trailing space is distinct from /proj and stays external.
    expect(
      classifyDroppedItem(
        { source: "path", absolutePath: "/proj /secret.txt" },
        "proj-1",
        roots,
        "file",
        "linux",
      ),
    ).toEqual({
      kind: "external-file",
      absolutePath: "/proj /secret.txt",
    });

    // When /proj  is itself attached, it matches only its own root.
    const spaceRoots = [...roots, { id: "r2", path: "/proj " }];
    expect(
      classifyDroppedItem(
        { source: "path", absolutePath: "/proj /secret.txt" },
        "proj-1",
        spaceRoots,
        "file",
        "linux",
      ),
    ).toEqual({
      kind: "path-file",
      projectId: "proj-1",
      rootId: "r2",
      path: "secret.txt",
      absolutePath: "/proj /secret.txt",
    });
  });
});

describe("relativeUnderRoot", () => {
  it("strips root prefix with slash separators", () => {
    expect(relativeUnderRoot("/proj/a/b.ts", "/proj", "linux")).toBe("a/b.ts");
    expect(relativeUnderRoot("/proj", "/proj", "linux")).toBe(".");
    expect(relativeUnderRoot("/proj/notes ", "/proj", "linux")).toBe("notes ");
    expect(relativeUnderRoot("/proj /notes", "/proj", "linux")).toBeNull();
  });
});
