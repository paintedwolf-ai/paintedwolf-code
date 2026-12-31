import { describe, expect, it, vi } from "vitest";
import { windowSubject } from "./window-subject.ts";

describe("windowSubject", () => {
  it("accepts a complete durable session subject", () => {
    vi.stubGlobal("window", {
      location: {
        search: "?window_subject=session&project_id=project-1&session_id=session-1&view_id=4",
      },
    });
    expect(windowSubject()).toEqual({
      kind: "session",
      projectId: "project-1",
      sessionId: "session-1",
      viewId: "4",
    });
    vi.unstubAllGlobals();
  });

  it("requires root identity and a path for a file subject", () => {
    vi.stubGlobal("window", {
      location: {
        search: "?window_subject=file&project_id=project-1",
      },
    });
    expect(windowSubject()).toBeNull();
    vi.unstubAllGlobals();
  });

  it("parses the file identity and required view identity", () => {
    vi.stubGlobal("window", {
      location: {
        search: "?window_subject=file&project_id=project-1&root_id=root-1&path=src%2Fa.ts&file_id=file-1&view_id=7",
      },
    });
    expect(windowSubject()).toEqual({
      kind: "file",
      projectId: "project-1",
      rootId: "root-1",
      path: "src/a.ts",
      fileId: "file-1",
      viewId: "7",
    });
    vi.unstubAllGlobals();
  });

  it("preserves leading and trailing spaces in file subject paths", () => {
    vi.stubGlobal("window", {
      location: {
        search: "?window_subject=file&project_id=project-1&root_id=root-1&path=a%20&view_id=7",
      },
    });
    expect(windowSubject()).toEqual({
      kind: "file",
      projectId: "project-1",
      rootId: "root-1",
      path: "a ",
      viewId: "7",
    });
    vi.unstubAllGlobals();
  });

  it("preserves linked worktree checkout identity in file subjects", () => {
    vi.stubGlobal("window", {
      location: {
        search:
          "?window_subject=file&project_id=project-1&root_id=root-1&path=src%2Fa.ts&worktree_id=wt-linked&branch_id=worktree%3Awt-linked&view_id=9",
      },
    });
    expect(windowSubject()).toEqual({
      kind: "file",
      projectId: "project-1",
      rootId: "root-1",
      path: "src/a.ts",
      worktreeId: "wt-linked",
      branchId: "worktree:wt-linked",
      viewId: "9",
    });
    vi.unstubAllGlobals();
  });

  it("preserves empty branch_id for explicit main checkout file subjects", () => {
    vi.stubGlobal("window", {
      location: {
        search:
          "?window_subject=file&project_id=project-1&root_id=root-1&path=src%2Fa.ts&branch_id=&view_id=10",
      },
    });
    expect(windowSubject()).toEqual({
      kind: "file",
      projectId: "project-1",
      rootId: "root-1",
      path: "src/a.ts",
      branchId: "",
      viewId: "10",
    });
    vi.unstubAllGlobals();
  });

  it("accepts a project-scoped Context subject without a session", () => {
    vi.stubGlobal("window", {
      location: {
        search: "?window_subject=context&project_id=project-1&stage_id=files&view_id=8",
      },
    });
    expect(windowSubject()).toEqual({
      kind: "context",
      projectId: "project-1",
      stageId: "files",
      viewId: "8",
    });
    vi.unstubAllGlobals();
  });
});
