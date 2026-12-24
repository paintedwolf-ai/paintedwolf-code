import { flush } from "solid-js";
import { assertNamedControl } from "../../test/controls.ts";
import {
  setupGlobalSearchViewTests,
  searchMock,
  replacePreviewMock,
  replaceApplyMock,
  reportSearchErrorMock,
  sourceReadMock,
} from "./global-search-test-harness.ts";

import {
  describe,
  expect,
  it,
  vi,
} from "vitest";
import {
  fireEvent,
  render,
  screen,
  waitFor,
} from "@solidjs/testing-library";
import { createAppStore } from "../../store/app-state.ts";
import { GlobalSearchView } from "./GlobalSearchView.tsx";
import { openFilesBuffer, resetProjectFilesForTests } from "../../files/documents/project-files-buffer-lifecycle.ts";
import { applyFilesBufferEditorDocument, applyFilesBufferLoad } from "../../files/documents/project-files-buffer-io.ts";
import { projectFilesState } from "../../files/documents/files-buffer-state.ts";

describe("GlobalSearchView", () => {
  setupGlobalSearchViewTests();

  it("shows replace preview selection and disables apply-all when truncated", async () => {
    replacePreviewMock.mockResolvedValue({
      state: "limited", issues: [{ executor: "code", reason: "result_limit" }], truncated: true,
      files: [
        {
          root_id: "r1",
          path: "a.ts",
          sha256: "aa",
          hunks: [
            { line: 1, before: "foo", after: "bar" },
            { line: 2, before: "foo2", after: "bar2" },
          ],
        },
      ],
    });
    render(() => (
      <GlobalSearchView
        projects={[]}
        originProjectId="proj-a"
        originName="Alpha"
        seed="foo"
        appStore={createAppStore()}
        onNavigate={vi.fn()}
      />
    ));
    await waitFor(() => expect(searchMock).toHaveBeenCalled());
    fireEvent.click(screen.getByTestId("search-toggle-replace"));
    await waitFor(() =>
      expect(screen.getByTestId("search-replace-preview")).toBeTruthy(),
    );
    await waitFor(() =>
      expect(screen.getByTestId("search-replace-truncated")).toBeTruthy(),
    );
    expect(
      (screen.getByTestId("search-replace-apply") as HTMLButtonElement).disabled,
    ).toBe(true);
    expect(screen.getByTestId("search-replace-file-apply")).toBeTruthy();
    const hunkChecks = screen.getAllByTestId("search-replace-hunk-check");
    fireEvent.click(hunkChecks[0]!);
    expect(
      (screen.getByTestId("search-replace-apply") as HTMLButtonElement).disabled,
    ).toBe(true);
  });

  it("waits for complete discovery before enabling replacement", async () => {
    vi.useFakeTimers();
    replacePreviewMock.mockResolvedValueOnce({ state: "preparing", files: [], truncated: false,
      issues: [{ executor: "code", reason: "catalog_incomplete", count: 1 }] });
    replacePreviewMock.mockResolvedValue({ state: "ready", issues: [], truncated: false,
      files: [{ root_id: "r1", path: "late.ts", sha256: "aa", hunks: [{ line: 1, before: "foo", after: "bar" }] }] });
    render(() => <GlobalSearchView projects={[]} originProjectId="proj-a" originName="Alpha"
      seed="foo" replaceModeRequested appStore={createAppStore()} onNavigate={vi.fn()} />);
    await vi.advanceTimersByTimeAsync(300);
    expect(assertNamedControl(screen.getByTestId("cancel-preparation"), "button")).toBeTruthy();
    expect(screen.queryByTestId("search-replace-empty")).toBeNull();
    expect((screen.getByTestId("search-replace-apply") as HTMLButtonElement).disabled).toBe(true);
    await vi.advanceTimersByTimeAsync(750);
    expect(replacePreviewMock).toHaveBeenCalledTimes(2);
    expect(screen.getByText("late.ts")).toBeTruthy();
    expect((screen.getByTestId("search-replace-apply") as HTMLButtonElement).disabled).toBe(false);
    expect(screen.queryByTestId("cancel-preparation")).toBeNull();
  });

  it("cancels pending preparation and rejects its late response until explicitly retried", async () => {
    vi.useFakeTimers();
    let finish!: (value: unknown) => void;
    replacePreviewMock.mockImplementationOnce(() => new Promise(resolve => { finish = resolve; }));
    render(() => <GlobalSearchView projects={[]} originProjectId="proj-a" originName="Alpha"
      seed="foo" replaceModeRequested appStore={createAppStore()} onNavigate={vi.fn()} />);
    await vi.advanceTimersByTimeAsync(300);
    const signal = replacePreviewMock.mock.calls[0]?.[1];
    fireEvent.click(assertNamedControl(screen.getByTestId("cancel-preparation"), "button"));
    expect(signal).toMatchObject({ aborted: true });
    finish({ state: "preparing", files: [], truncated: false,
      issues: [{ executor: "code", reason: "catalog_warming" }] });
    await vi.advanceTimersByTimeAsync(10000);
    expect(replacePreviewMock).toHaveBeenCalledTimes(1);
    fireEvent.click(assertNamedControl(screen.getByTestId("retry-preview"), "button"));
    await vi.advanceTimersByTimeAsync(0);
    expect(replacePreviewMock).toHaveBeenCalledTimes(2);
    expect(screen.getByTestId("search-replace-empty")).toBeTruthy();
  });

  it("offers retry after a preparation failure without continuing to poll", async () => {
    vi.useFakeTimers();
    replacePreviewMock.mockRejectedValueOnce(new Error("offline"));
    render(() => <GlobalSearchView projects={[]} originProjectId="proj-a" originName="Alpha"
      seed="foo" replaceModeRequested appStore={createAppStore()} onNavigate={vi.fn()} />);
    await vi.advanceTimersByTimeAsync(10000);
    expect(replacePreviewMock).toHaveBeenCalledTimes(1);
    expect(assertNamedControl(screen.getByTestId("retry-preview"), "button")).toBeTruthy();
    expect(screen.queryByTestId("cancel-preparation")).toBeNull();
    expect(reportSearchErrorMock).toHaveBeenCalledTimes(1);
  });

  it("allows explicit files but disables apply-all when discovery finished with gaps", async () => {
    vi.useFakeTimers();
    replacePreviewMock.mockResolvedValue({ state: "limited", truncated: false,
      issues: [{ executor: "code", reason: "catalog_bounded", count: 1 }],
      files: [{ root_id: "r1", path: "known.ts", sha256: "aa", hunks: [{ line: 1, before: "foo", after: "bar" }] }] });
    render(() => <GlobalSearchView projects={[]} originProjectId="proj-a" originName="Alpha"
      seed="foo" replaceModeRequested appStore={createAppStore()} onNavigate={vi.fn()} />);
    await vi.advanceTimersByTimeAsync(10000);
    expect(replacePreviewMock).toHaveBeenCalledTimes(1);
    expect((screen.getByTestId("search-replace-apply") as HTMLButtonElement).disabled).toBe(true);
    const fileApply = screen.getByTestId("search-replace-file-apply") as HTMLButtonElement;
    expect(fileApply.disabled).toBe(false);
    fireEvent.click(fileApply);
    await vi.advanceTimersByTimeAsync(0);
    expect(replaceApplyMock).toHaveBeenCalledTimes(1);
    expect(replaceApplyMock.mock.calls[0]?.[0].files).toMatchObject([{ root_id: "r1", path: "known.ts", sha256: "aa" }]);
  });

  it("disables replacement immediately when inputs differ from the reviewed preview", async () => {
    const preview = {
      state: "ready", issues: [], truncated: false,
      files: [{ root_id: "r1", path: "a.ts", sha256: "aa", hunks: [
        { line: 1, end_line: 1, before: "foo", after: "bar", context: "code" },
      ] }],
    };
    replacePreviewMock.mockResolvedValue(preview);
    render(() => <GlobalSearchView projects={[]} originProjectId="proj-a" originName="Alpha"
      seed="foo" replaceModeRequested appStore={createAppStore()} onNavigate={vi.fn()} />);
    const apply = () => screen.getByTestId("search-replace-apply") as HTMLButtonElement;
    await waitFor(() => expect(apply().disabled).toBe(false));
    fireEvent.input(screen.getByTestId("search-replace-input"), { target: { value: "unreviewed" } });
    flush();
    expect(apply().disabled).toBe(true);
    fireEvent.click(apply());
    flush();
    expect(replaceApplyMock).not.toHaveBeenCalled();
    await waitFor(() => expect(replacePreviewMock).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(apply().disabled).toBe(false));
    // A second click can arrive before the disabled state has published.
    fireEvent.click(apply());
    fireEvent.click(apply());
    flush();
    await waitFor(() => expect(replaceApplyMock).toHaveBeenCalledTimes(1));
    expect(replaceApplyMock.mock.calls[0]?.[0]).toMatchObject({ query: "foo", replacement: "unreviewed" });
  });

  it("rejects an old preview arriving during the next request's debounce", async () => {
    let resolveOld!: (value: unknown) => void;
    const preview = { state: "ready", issues: [], truncated: false, files: [{ root_id: "r1", path: "a.ts", sha256: "aa", hunks: [
      { line: 1, end_line: 1, before: "foo", after: "bar", context: "code" },
    ] }] };
    replacePreviewMock.mockImplementationOnce(() => new Promise((resolve) => { resolveOld = resolve; }));
    replacePreviewMock.mockResolvedValue(preview);
    render(() => <GlobalSearchView projects={[]} originProjectId="proj-a" originName="Alpha"
      seed="foo" replaceModeRequested appStore={createAppStore()} onNavigate={vi.fn()} />);
    await waitFor(() => expect(replacePreviewMock).toHaveBeenCalledTimes(1));
    fireEvent.input(screen.getByTestId("search-replace-input"), { target: { value: "new" } });
    resolveOld(preview);
    await Promise.resolve();
    await Promise.resolve();
    expect((screen.getByTestId("search-replace-apply") as HTMLButtonElement).disabled).toBe(true);
    expect(screen.queryAllByTestId("search-replace-hunk")).toHaveLength(0);
    await waitFor(() => expect(replacePreviewMock).toHaveBeenCalledTimes(2));
    await waitFor(() => expect((screen.getByTestId("search-replace-apply") as HTMLButtonElement).disabled).toBe(false));
  });

  it("renders skipped-files summary after apply", async () => {
    replacePreviewMock.mockResolvedValue({
      state: "ready", issues: [], truncated: false,
      files: [
        {
          root_id: "r1",
          path: "a.ts",
          sha256: "aa",
          hunks: [{ line: 1, before: "foo", after: "bar" }],
        },
      ],
    });
    replaceApplyMock.mockResolvedValue({
      files: [
        {
          root_id: "r1",
          path: "a.ts",
          applied: false,
          skipped: true,
          reason: "source_write_conflict",
        },
        {
          root_id: "r1",
          path: "b.ts",
          applied: true,
          skipped: false,
          matches: 1,
        },
      ],
    });
    render(() => (
      <GlobalSearchView
        projects={[]}
        originProjectId="proj-a"
        originName="Alpha"
        seed="foo"
        appStore={createAppStore()}
        onNavigate={vi.fn()}
      />
    ));
    fireEvent.click(screen.getByTestId("search-toggle-replace"));
    await waitFor(() =>
      expect(replacePreviewMock).toHaveBeenCalled(),
    );
    await waitFor(() =>
      expect(
        (screen.getByTestId("search-replace-apply") as HTMLButtonElement)
          .disabled,
      ).toBe(false),
    );
    fireEvent.click(screen.getByTestId("search-replace-apply"));
    await waitFor(() => expect(replaceApplyMock).toHaveBeenCalled());
    await waitFor(() =>
      expect(screen.getByTestId("search-replace-summary")).toBeTruthy(),
    );
    expect(screen.getByTestId("search-replace-skipped")).toBeTruthy();
    expect(screen.getByTestId("search-replace-again")).toBeTruthy();
  });

  it("leaves the text of an open file to its document after a replacement", async () => {
    const source = { file_id: "file-a", version_id: "v1", workspace_id: "workspace-1", workspace_kind: "project" as const,
      root_id: "r1", path: "a.ts", content: "foo", sha256: "aa", encoding: "utf-8" as const,
      writable: true, over_limit: false, binary: false, size_bytes: 3 };
    const opened = openFilesBuffer("proj-a", { rootId: "r1", rootLabel: "repo", path: "a.ts", fileId: "file-a", intent: "permanent" });
    const key = applyFilesBufferLoad("proj-a", opened, source);
    applyFilesBufferEditorDocument("proj-a", key, { documentId: "document-a", fileId: "file-a", revision: 1, localGeneration: 1,
      diverged: false, absent: false, heldAgentVersionId: null, dirty: false, encoding: "utf-8", baseSha256: "aa", sizeBytes: 3,
      eol: "lf", baseEol: "lf", mixedEol: false, baseMixedEol: false });
    sourceReadMock.mockResolvedValue({ ...source, version_id: "v2", content: "bar", sha256: "bb" });
    replacePreviewMock.mockResolvedValue({ state: "ready", issues: [], truncated: false,
      files: [{ root_id: "r1", path: "a.ts", sha256: "aa", hunks: [{ line: 1, before: "foo", after: "bar" }] }] });
    replaceApplyMock.mockResolvedValue({ files: [{ root_id: "r1", path: "a.ts", applied: true, skipped: false, matches: 1 }] });
    const view = render(() => <GlobalSearchView projects={[]} originProjectId="proj-a" originName="Alpha"
      seed="foo" replaceModeRequested appStore={createAppStore()} onNavigate={vi.fn()} />);
    const apply = () => screen.getByTestId("search-replace-apply") as HTMLButtonElement;
    await waitFor(() => expect(apply().disabled).toBe(false));
    const searches = searchMock.mock.calls.length;
    fireEvent.click(apply());
    // The search runs again once everything the replacement triggers is done.
    await waitFor(() => expect(searchMock.mock.calls.length).toBeGreaterThan(searches));
    expect(projectFilesState("proj-a").byKey[key]).toMatchObject({ documentId: "document-a", content: { state: "document" }, editorOpening: undefined });
    view.unmount();
    resetProjectFilesForTests();
  });
});
