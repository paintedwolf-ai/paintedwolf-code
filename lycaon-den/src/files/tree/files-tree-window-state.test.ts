import { createRoot, flush } from "solid-js";
import { afterEach, describe, expect, it } from "vitest";
import { setLayoutViewportWidth } from "../../shell/workspace-layout.ts";
import { createFilesTreeLayout } from "./files-tree-layout.ts";
import {
  filesTreeClaimed,
  filesTreeCollapsed,
  filesTreeStartsCollapsed,
  resetFilesTreeWindowStateForTests,
  setFilesTreeCollapsed,
} from "./files-tree-window-state.ts";

afterEach(resetFilesTreeWindowStateForTests);

describe("files tree window state", () => {
  it("starts detached file windows with the navigator closed", () => {
    expect(
      filesTreeStartsCollapsed({
        kind: "file",
        projectId: "p1",
        rootId: "r1",
        path: "src/main.ts",
        viewId: "v1",
      }),
    ).toBe(true);
    expect(
      filesTreeStartsCollapsed({
        kind: "session",
        projectId: "p1",
        sessionId: "s1",
        viewId: "v1",
      }),
    ).toBe(false);
  });

  it("keeps the navigator visibility in the current window only", () => {
    expect(filesTreeCollapsed()).toBe(false);
    setFilesTreeCollapsed(true);
    flush();
    expect(filesTreeCollapsed()).toBe(true);
  });

  it("keeps an explicit Show claim until the next resize clears it", () => {
    setLayoutViewportWidth(1200);
    flush();
    createRoot((dispose) => {
      try {
        const layout = createFilesTreeLayout(() => undefined);
        flush();
        expect(filesTreeClaimed()).toBe(false);
        layout.showFilesTree();
        flush();
        expect(filesTreeCollapsed()).toBe(false);
        expect(filesTreeClaimed()).toBe(true);
        // Same viewport width keeps the claim active.
        setLayoutViewportWidth(1200);
        flush();
        expect(filesTreeClaimed()).toBe(true);
        // Transitioning viewport width through layout releases the claim.
        setLayoutViewportWidth(960);
        flush();
        expect(filesTreeClaimed()).toBe(false);
      } finally {
        dispose();
      }
    });
  });
});
