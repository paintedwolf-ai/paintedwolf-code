import { flush } from "solid-js";
import { assertNamedControl } from "../../test/controls.ts";
import {
  setupGlobalSearchViewTests,
  searchMock,
  replacePreviewMock,
  replaceApplyMock,
  reportSearchErrorMock,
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

  it("preserves collapsed file and non-first hunk exclusions across replacement-only edits for bulk and single-file apply", async () => {
    replacePreviewMock.mockImplementation(async (req) => ({
      state: "ready",
      issues: [],
      truncated: false,
      files: [
        {
          root_id: "r1",
          path: "src/excluded.ts",
          sha256: "sha-excluded",
          hunks: [
            {
              line: 1,
              end_line: 1,
              before: "const a = foo;",
              after: `const a = ${req.replacement};`,
              context: "code",
            },
          ],
        },
        {
          root_id: "r1",
          path: "src/partial.ts",
          sha256: "sha-partial",
          hunks: [
            {
              line: 2,
              end_line: 2,
              before: "const first = foo;",
              after: `const first = ${req.replacement};`,
              context: "code",
            },
            {
              line: 6,
              end_line: 6,
              before: "const second = foo;",
              after: `const second = ${req.replacement};`,
              context: "code",
            },
            {
              line: 10,
              end_line: 10,
              before: "const third = foo;",
              after: `const third = ${req.replacement};`,
              context: "code",
            },
          ],
        },
      ],
    }));
    replaceApplyMock.mockResolvedValue({
      batch_id: "batch-1",
      files: [
        { root_id: "r1", path: "src/partial.ts", applied: true, skipped: false, matches: 2 },
      ],
    });

    render(() => (
      <GlobalSearchView
        projects={[]}
        originProjectId="proj-a"
        originName="Alpha"
        seed="foo"
        replaceModeRequested
        appStore={createAppStore()}
        onNavigate={vi.fn()}
      />
    ));

    await waitFor(() => expect(replacePreviewMock).toHaveBeenCalledTimes(1));
    await waitFor(() =>
      expect(screen.getAllByTestId("search-replace-file")).toHaveLength(2),
    );

    // Exclude and collapse src/excluded.ts; exclude non-first hunk (index 1) in src/partial.ts.
    const fileChecks = screen.getAllByTestId("search-replace-file-check");
    fireEvent.click(fileChecks[0]!);
    flush();
    const collapses = screen.getAllByTestId("search-replace-collapse");
    fireEvent.click(collapses[0]!);
    flush();
    const hunkChecks = screen.getAllByTestId("search-replace-hunk-check");
    // Only src/partial.ts is expanded, so its 3 hunks are indices 0, 1, 2.
    expect(hunkChecks).toHaveLength(3);
    fireEvent.click(hunkChecks[1]!);
    flush();

    // Change only the replacement text while keeping search query and source sha256 fixed.
    const replaceInput = screen.getByTestId("search-replace-input") as HTMLInputElement;
    fireEvent.input(replaceInput, { target: { value: "baz" } });
    await waitFor(() => expect(replacePreviewMock).toHaveBeenCalledTimes(2));

    // Collapsed excluded file remains collapsed and unchecked; non-first hunk remains unchecked.
    const updatedFileChecks = screen.getAllByTestId("search-replace-file-check") as HTMLInputElement[];
    expect(updatedFileChecks[0]!.checked).toBe(false);
    expect(updatedFileChecks[1]!.checked).toBe(true);
    const updatedHunkChecks = screen.getAllByTestId("search-replace-hunk-check") as HTMLInputElement[];
    expect(updatedHunkChecks.map((el) => el.checked)).toEqual([true, false, true]);

    fireEvent.click(screen.getByTestId("search-replace-apply"));
    await waitFor(() => expect(replaceApplyMock).toHaveBeenCalledTimes(1));
    expect(replaceApplyMock.mock.calls[0]![0]).toMatchObject({
      query: "foo",
      replacement: "baz",
      files: [
        {
          root_id: "r1",
          path: "src/partial.ts",
          sha256: "sha-partial",
          hunks: [0, 2],
        },
      ],
    });
  });

  it("disambiguates identical relative paths across distinct roots in preview and skipped results", async () => {
    replacePreviewMock.mockResolvedValue({
      state: "limited",
      issues: [{ executor: "code", reason: "result_limit" }],
      truncated: true,
      files: [
        {
          root_id: "root-a",
          path: "src/shared.ts",
          sha256: "sha-a",
          hunks: [{ line: 1, end_line: 1, before: "foo", after: "bar", context: "code" }],
        },
        {
          root_id: "root-b",
          path: "src/shared.ts",
          sha256: "sha-b",
          hunks: [
            { line: 1, end_line: 1, before: "foo one", after: "bar one", context: "code" },
            { line: 4, end_line: 4, before: "foo two", after: "bar two", context: "code" },
          ],
        },
      ],
    });
    replaceApplyMock.mockResolvedValue({
      batch_id: "batch-2",
      files: [
        {
          root_id: "root-b",
          path: "src/shared.ts",
          applied: false,
          skipped: true,
          reason: "source_write_conflict",
        },
      ],
    });

    render(() => (
      <GlobalSearchView
        projects={[
          {
            id: "proj-a",
            name: "Alpha",
            roots: [
              { id: "root-a", path: "/workspace/alpha-primary", is_primary: true },
              { id: "root-b", path: "/workspace/beta-secondary", is_primary: false },
            ],
          } as never,
        ]}
        originProjectId="proj-a"
        originName="Alpha"
        seed="foo"
        replaceModeRequested
        appStore={createAppStore()}
        onNavigate={vi.fn()}
      />
    ));

    await waitFor(() =>
      expect(screen.getAllByTestId("search-replace-file")).toHaveLength(2),
    );
    const rootBadges = screen.getAllByTestId("search-replace-file-root");
    expect(rootBadges.map((el) => el.textContent)).toEqual([
      "alpha-primary",
      "beta-secondary",
    ]);

    // Uncheck hunk 0 in root-b and apply only root-b via single-file Apply.
    const hunkChecks = screen.getAllByTestId("search-replace-hunk-check");
    fireEvent.click(hunkChecks[1]!);
    flush();
    const fileApplyButtons = screen.getAllByTestId("search-replace-file-apply");
    fireEvent.click(fileApplyButtons[1]!);
    await waitFor(() => expect(replaceApplyMock).toHaveBeenCalledTimes(1));
    expect(replaceApplyMock.mock.calls[0]![0].files).toEqual([
      {
        root_id: "root-b",
        path: "src/shared.ts",
        sha256: "sha-b",
        hunks: [1],
      },
    ]);
    await waitFor(() =>
      expect(screen.getByTestId("search-replace-skipped-root").textContent).toBe(
        "beta-secondary",
      ),
    );
  });

  it("disambiguates folders with the same basename in both preview and skipped files", async () => {
    replacePreviewMock.mockResolvedValue({
      state: "ready",
      issues: [],
      truncated: false,
      files: [
        {
          root_id: "root-a",
          path: "src/index.ts",
          sha256: "sha-a",
          hunks: [
            { line: 1, end_line: 1, before: "foo", after: "bar", context: "code" },
          ],
        },
        {
          root_id: "root-b",
          path: "src/index.ts",
          sha256: "sha-b",
          hunks: [
            { line: 1, end_line: 1, before: "foo", after: "bar", context: "code" },
          ],
        },
      ],
    });
    replaceApplyMock.mockResolvedValue({
      batch_id: "batch-3",
      files: [
        {
          root_id: "root-a",
          path: "src/index.ts",
          applied: false,
          skipped: true,
          reason: "source_write_conflict",
        },
        {
          root_id: "root-b",
          path: "src/index.ts",
          applied: false,
          skipped: true,
          reason: "source_write_conflict",
        },
      ],
    });

    render(() => (
      <GlobalSearchView
        projects={[
          {
            id: "proj-a",
            name: "Alpha",
            roots: [
              { id: "root-a", path: "/a/app", is_primary: true },
              { id: "root-b", path: "/b/app", is_primary: false },
            ],
          } as never,
        ]}
        originProjectId="proj-a"
        originName="Alpha"
        seed="foo"
        replaceModeRequested
        appStore={createAppStore()}
        onNavigate={vi.fn()}
      />
    ));

    await waitFor(() =>
      expect(screen.getAllByTestId("search-replace-file")).toHaveLength(2),
    );
    expect(
      screen.getAllByTestId("search-replace-file-root").map((el) => el.textContent),
    ).toEqual(["a/app", "b/app"]);

    fireEvent.click(screen.getByTestId("search-replace-apply"));
    await waitFor(() => expect(replaceApplyMock).toHaveBeenCalledTimes(1));
    await waitFor(() =>
      expect(screen.getAllByTestId("search-replace-skipped-root")).toHaveLength(2),
    );
    expect(
      screen.getAllByTestId("search-replace-skipped-root").map((el) => el.textContent),
    ).toEqual(["a/app", "b/app"]);
  });
});
