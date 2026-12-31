import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { createSignal, flush } from "solid-js";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { render, screen, waitFor } from "@solidjs/testing-library";
import "../../test/document-outbox-fixture.ts";
import type { SourceBrowseTarget } from "../../api/http-capabilities/source.ts";
import type { SourceWatchCoverage } from "../../api/types.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { ResidentPresenceProvider } from "../../ui/resident-presence-context.tsx";
import { FilesEditor } from "../editor/FilesEditor.tsx";
import { createFilesReviewScope } from "../review/files-review-scope.ts";
import { setSidebarScope } from "../review/review-pane.ts";
import { createFilesWorkspace } from "./files-workspace.ts";
import { applySourceChangesEvent } from "./source-events.ts";
import { resetSourceRefreshForTests, SOURCE_REFRESH_IDLE_MS } from "./source-refresh.ts";
import {
  PROJECT,
  ROOTS,
  editorProps,
  loadedBuffer,
  resetProjectFilesViewTest,
  sourceWorkspace,
} from "../components/project-files-view-test-harness.ts";

describe("watch coverage notification via workspace resync", () => {
  beforeEach(() => {
    resetProjectFilesViewTest();
    resetSourceRefreshForTests();
  });

  it("delivers enrollment and seeding limit + recovery transitions to a subscribed Files view with project isolation", async () => {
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
      listProjectSourceWalk: async () => ({
        baseline: "commit",
        files: [],
        git_changes: [],
        commands: [],
        turns: [],
        commit_available: false,
      }),
      browseProjectSource: async (_project: string, input: SourceBrowseTarget = {}) => ({
        workspace_id: "ws-watch",
        root_id: input.rootId ?? rootId,
        dir: input.dir ?? ".",
        watch_complete: currentWatch.state === "live",
        entries: [],
      }),
    });
    const appStore = { state: { currentSession: undefined } } as unknown as AppStore;
    setSidebarScope(PROJECT, { kind: "commit" });

    const buf = loadedBuffer({ path: "dir_000/item.txt", content: "hello\n" });
    const workerBuf = loadedBuffer({
      path: "dir_000/item.txt",
      content: "hello\n",
      jobId: "worker-job-1",
    });
    let lastWorkerNotice: string | null = null;
    function SubscribedFilesView() {
      const workspace = createFilesWorkspace({
        projectId: PROJECT,
        roots: () => ROOTS,
        client: () => client,
        chatSessionId: () => undefined,
        reachable: () => true,
        restoreHotExit: () => false,
      });
      createFilesReviewScope({
        projectId: () => PROJECT,
        client: () => client,
        appStore,
        chatSessionId: () => undefined,
        sessionScoped: () => false,
        refreshWatchCoverage: workspace.refreshWatchCoverage,
      });
      const notice = () => {
        lastWorkerNotice = workspace.observationNoticeFor(workerBuf);
        return workspace.observationNoticeFor(buf);
      };
      return (
        <FilesEditor
          {...editorProps(buf)}
          observationNotice={notice()}
        />
      );
    }

    const mounted = render(() => (
      <ResidentPresenceProvider presence="active">
        <SubscribedFilesView />
      </ResidentPresenceProvider>
    ));

    await waitFor(() => expect(getSourceWorkspace).toHaveBeenCalledTimes(1));
    expect(screen.queryByTestId("files-editor-status-note")).toBeNull();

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
      expect(screen.queryByTestId("files-editor-status-note")).toBeNull();

      // Enrollment hits fs.inotify.max_user_watches (live -> limited).
      currentWatch = { state: "partial", recursive: false, unwatched_directories: 1, watch_limit_reached: true };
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
      const limitedNote = screen.getByTestId("files-editor-status-note");
      expect(limitedNote.textContent).toContain("fs.inotify.max_user_watches");
      expect(limitedNote.classList.contains("den-files-editor__status-detail--actionable")).toBe(true);
      expect(limitedNote.getAttribute("data-tip")).toContain("fs.inotify.max_user_watches");
      expect(lastWorkerNotice).toBeNull();

      // Background seeding hits additional unwatched directories (1 -> 56).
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

      expect(getSourceWorkspace).toHaveBeenCalledTimes(3);
      expect(screen.getByTestId("files-editor-status-note").textContent).toContain("fs.inotify.max_user_watches");
      expect(lastWorkerNotice).toBeNull();

      // Recovery back to live clears the watch-limit notice.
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

      expect(getSourceWorkspace).toHaveBeenCalledTimes(4);
      expect(screen.queryByTestId("files-editor-status-note")).toBeNull();
    } finally {
      vi.useRealTimers();
      resetSourceRefreshForTests();
      mounted.unmount();
    }
  });

  it("keeps actionable watch-limit status note visible and ellipsized in narrow max-620 editor band while hiding secondary details", () => {
    const buf = loadedBuffer({ path: "dir_000/item.txt", content: "hello\n" });
    const watchNotice =
      "Live updates hit the OS watch limit (fs.inotify.max_user_watches); some folders are not watched.";
    const [updatedNote, setUpdatedNote] = createSignal(false);
    const [definitionNotice, setDefinitionNotice] = createSignal<string | null>(null);
    const [observationNotice, setObservationNotice] = createSignal<string | null>(watchNotice);

    const mounted = render(() => (
      <FilesEditor
        {...editorProps(buf)}
        updatedNote={updatedNote()}
        definitionNotice={definitionNotice()}
        observationNotice={observationNotice()}
      />
    ));
    try {
      const editorEl = screen.getByTestId("files-editor");
      const note = screen.getByTestId("files-editor-status-note");

      // Actionable watch notice carries the actionable modifier and data-tip (no native title).
      expect(note.textContent).toBe(watchNotice);
      expect(note.classList.contains("den-files-editor__status-detail")).toBe(true);
      expect(note.classList.contains("den-files-editor__status-detail--actionable")).toBe(true);
      expect(note.getAttribute("data-tip")).toBe(watchNotice);
      expect(note.hasAttribute("title")).toBe(false);

      // Competing definition notice takes precedence without the actionable modifier or watch tip.
      setDefinitionNotice("No definition found");
      flush();
      const defNote = screen.getByTestId("files-editor-status-note");
      expect(defNote.textContent).toBe("No definition found");
      expect(defNote.classList.contains("den-files-editor__status-detail--actionable")).toBe(false);
      expect(defNote.getAttribute("data-tip")).toBeNull();

      // Competing updated note takes precedence without the actionable modifier or watch tip.
      setUpdatedNote(true);
      flush();
      const updNote = screen.getByTestId("files-editor-status-note");
      expect(updNote.textContent).toBe("Updated to latest");
      expect(updNote.classList.contains("den-files-editor__status-detail--actionable")).toBe(false);
      expect(updNote.getAttribute("data-tip")).toBeNull();

      // Clearing competing notices restores the actionable watch notice.
      setUpdatedNote(false);
      setDefinitionNotice(null);
      flush();
      const restored = screen.getByTestId("files-editor-status-note");
      expect(restored.textContent).toBe(watchNotice);
      expect(restored.classList.contains("den-files-editor__status-detail--actionable")).toBe(true);
      expect(restored.getAttribute("data-tip")).toBe(watchNotice);

      // Narrow max-620 CSS rule keeps actionable watch notes visible/ellipsized while hiding secondary details.
      const css = readFileSync(resolve(process.cwd(), "src/styling/files/editor-utilities.css"), "utf8");
      expect(css).toContain('.den-files-editor[data-editor-band~="max-620"]');
      expect(css).toContain(".den-files-editor__status-detail:not(.den-files-editor__status-detail--actionable)");
      expect(css).toContain("text-overflow: ellipsis");
      expect(editorEl.classList.contains("den-files-editor")).toBe(true);

      setObservationNotice(null);
      flush();
      expect(screen.queryByTestId("files-editor-status-note")).toBeNull();
    } finally {
      mounted.unmount();
    }
  });
});
