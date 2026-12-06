import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { Show } from "solid-js";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { render, screen, waitFor } from "@solidjs/testing-library";
import type { SourceBrowseTarget } from "../../api/http-capabilities/source.ts";
import type { SourceWatchCoverage } from "../../api/types.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { createFilesWorkspace } from "./files-workspace.ts";
import { applySourceChangesEvent } from "./source-events.ts";
import { resetSourceRefreshForTests, setSourceRefresh, SOURCE_REFRESH_IDLE_MS } from "./source-refresh.ts";
import { PROJECT, ROOTS, resetProjectFilesViewTest, sourceWorkspace } from "../components/project-files-view-test-harness.ts";

type FileBuffer = Parameters<ReturnType<typeof createFilesWorkspace>["observationNoticeFor"]>[0];

function makeBuffer(rootId: string): FileBuffer {
  return {
    key: `${rootId}:dir_000/item.txt`,
    rootId,
    path: "dir_000/item.txt",
    kind: "file",
    content: "hello\n",
    savedContent: "hello\n",
    dirty: false,
    absent: false,
    loading: false,
    saving: false,
    stale: false,
    readOnly: false,
  } as unknown as FileBuffer;
}

describe("watch coverage notification via workspace resync", () => {
  beforeEach(() => {
    resetProjectFilesViewTest();
    resetSourceRefreshForTests();
  });

  it("refreshes watch coverage on project resync, renders role=status watch-limit notice, isolates other projects, and clears on recovery", async () => {
    const rootId = ROOTS[0]!.id;
    let currentWatch: SourceWatchCoverage = { state: "live", recursive: false, unwatched_directories: 0 };
    const getSourceWorkspace = vi.fn(async () => ({
      ...sourceWorkspace("ws-watch", ROOTS),
      roots: ROOTS.map((root) => ({
        id: root.id,
        path: root.path,
        branch_id: "main",
        watch: currentWatch,
      })),
    }));
    const client = stubClient({
      ...getLycaonClient()!,
      getSourceWorkspace,
      browseProjectSource: async (_project: string, input: SourceBrowseTarget = {}) => ({
        workspace_id: "ws-watch",
        root_id: input.rootId ?? rootId,
        dir: input.dir ?? ".",
        watch_complete: currentWatch.state === "live",
        entries: [],
      }),
    });

    const buf = makeBuffer(rootId);
    const mounted = render(() => {
      const workspace = createFilesWorkspace({
        projectId: PROJECT,
        roots: () => ROOTS,
        client: () => client,
        chatSessionId: () => undefined,
        reachable: () => true,
        restoreHotExit: () => false,
      });
      setSourceRefresh(PROJECT, async ({ watchCoverage }) => {
        if (watchCoverage) await workspace.refreshWatchCoverage();
      });
      const notice = () => workspace.observationNoticeFor(buf);
      return (
        <div>
          <Show when={notice()}>
            {(text) => <span role="status" data-testid="files-editor-status-note">{text()}</span>}
          </Show>
        </div>
      );
    });

    await waitFor(() => expect(getSourceWorkspace).toHaveBeenCalledTimes(1));
    expect(screen.queryByRole("status")).toBeNull();

    vi.useFakeTimers();
    try {
      // Unrelated project resync must NOT refresh watch coverage on PROJECT.
      applySourceChangesEvent({
        project_id: "other-project",
        workspace_id: "ws-other",
        workspace_kind: "project",
        resync: true,
        changes: [],
      });
      await vi.advanceTimersByTimeAsync(SOURCE_REFRESH_IDLE_MS);
      expect(getSourceWorkspace).toHaveBeenCalledTimes(1);
      expect(screen.queryByRole("status")).toBeNull();

      // Backend publishes resync after root/seeding hits fs.inotify.max_user_watches.
      currentWatch = { state: "partial", recursive: false, unwatched_directories: 56, watch_limit_reached: true };
      applySourceChangesEvent({
        project_id: PROJECT,
        workspace_id: "ws-watch",
        workspace_kind: "project",
        resync: true,
        changes: [],
      });
      await vi.advanceTimersByTimeAsync(SOURCE_REFRESH_IDLE_MS);
      await Promise.resolve();
      await Promise.resolve();

      expect(getSourceWorkspace).toHaveBeenCalledTimes(2);
      expect(screen.getByRole("status").textContent).toContain("fs.inotify.max_user_watches");

      // Backend publishes resync after watch capacity is restored.
      currentWatch = { state: "live", recursive: false, unwatched_directories: 0, watch_limit_reached: false };
      applySourceChangesEvent({
        project_id: PROJECT,
        workspace_id: "ws-watch",
        workspace_kind: "project",
        resync: true,
        changes: [],
      });
      await vi.advanceTimersByTimeAsync(SOURCE_REFRESH_IDLE_MS);
      await Promise.resolve();
      await Promise.resolve();

      expect(getSourceWorkspace).toHaveBeenCalledTimes(3);
      expect(screen.queryByRole("status")).toBeNull();
    } finally {
      vi.useRealTimers();
      resetSourceRefreshForTests();
      mounted.unmount();
    }
  });

  it("keeps actionable watch-limit status note visible in narrow max-620 editor band while hiding secondary details", () => {
    const css = readFileSync(resolve(process.cwd(), "src/styling/files/editor-utilities.css"), "utf8");
    const editorTsx = readFileSync(resolve(process.cwd(), "src/files/editor/FilesEditor.tsx"), "utf8");

    expect(css).toContain('.den-files-editor[data-editor-band~="max-620"]');
    expect(css).toContain(".den-files-editor__status-detail:not(.den-files-editor__status-detail--actionable)");
    expect(editorTsx).toContain("den-files-editor__status-detail--actionable");
    expect(editorTsx).toContain('data-testid="files-editor-status-note"');
  });
});
