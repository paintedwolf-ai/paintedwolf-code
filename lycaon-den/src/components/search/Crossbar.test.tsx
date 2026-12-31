import { applySourceChangesEvent } from "../../files/source/source-events.ts";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { createSignal, flush } from "solid-js";
import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { Crossbar } from "./Crossbar.tsx";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { openSourceLocation } from "../../platform/navigation/open-source.ts";
import {
  listRecentActionIds,
  recordRecentQuery,
} from "../../search/search-history.ts";
import {
  invokeCommand,
  registerCommandHandler,
  resetDispatcherForTests,
} from "../../shortcuts/dispatcher.ts";
import { setShortcutPlatformForTests } from "../../shortcuts/platform.ts";
import {
  resetShortcutPrefsForTests,
  saveShortcutOverride,
} from "../../settings/system/shortcut-prefs.ts";
import { crossbarCommands } from "../../contributions/dispatch.ts";
import {
  seedStockFrame,
  stockBindingId,
  stockId,
} from "../../contributions/stock-frame-test.ts";
import {
  seedContributionFrameForTest,
  resetContributionStoreForTest,
} from "../../contributions/contribution-store.ts";
import type { ContributionCommand, ContributionFrameResponse, SourceSearchResponse } from "../../api/types.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { CROSSBAR_GROUP_HIT_CAP } from "../../search/crossbar-model.ts";
import { openFilesBuffer, resetProjectFilesForTests } from "../../files/documents/project-files-buffer-lifecycle.ts";

vi.mock("../../platform/connection/app-connection.ts", async (importOriginal) => {
  const actual =
    await importOriginal<typeof import("../../platform/connection/app-connection.ts")>();
  return { ...actual, getLycaonClient: vi.fn(() => null) };
});

vi.mock("../../platform/navigation/open-source.ts", async (importOriginal) => {
  const actual =
    await importOriginal<typeof import("../../platform/navigation/open-source.ts")>();
  return { ...actual, openSourceLocation: vi.fn(async () => undefined) };
});

beforeEach(() => {
  localStorage.clear();
  vi.clearAllMocks();
  resetShortcutPrefsForTests();
  seedStockFrame();
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  resetDispatcherForTests();
  resetShortcutPrefsForTests();
  setShortcutPlatformForTests(null);
  localStorage.clear();
  resetContributionStoreForTest();
});

describe("Crossbar", () => {

  it("shows one compact note for overlapping search and file-index gaps without blocking matches", async () => {
    vi.useFakeTimers();
    const onNavigateHit = vi.fn();
    const hit = { hit_id: "code", hit_kind: "code", source: "code", project_id: "p1",
      root_id: "r", path: "schema.sql", title: "Schema definition" };
    const search = vi.fn().mockResolvedValue({ hits: [hit], exhaustive: false, issues: [
      { executor: "code", reason: "catalog_incomplete" },
      { executor: "code", reason: "catalog_bounded" },
      { executor: "code", reason: "time_budget" },
      { executor: "code", reason: "result_limit" },
    ] });
    const searchProjectSource = vi.fn().mockResolvedValue({ state: "ready", revision: 1, refreshing: true,
      coverage: [{ root_id: "r", state: "ready", discovery_complete: false, refreshing: true,
        bounded_directories: 1, failed_directories: 0 }],
      matches: [{ root_id: "r", path: "schema.sql", highlights: [] }],
    });
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({ search, searchProjectSource }));
    render(() => <Crossbar open originProjectId="p1" seed="schema"
      onClose={vi.fn()} onEscalate={vi.fn()} onNavigateHit={onNavigateHit} />);
    await vi.advanceTimersByTimeAsync(280);
    expect(screen.getAllByTestId("crossbar-coverage")).toHaveLength(1);
    expect(screen.getByTestId("crossbar-coverage").textContent)
      .toBe("Results may be incomplete. Still indexing…");
    expect(screen.getByTestId("crossbar-inventory-file").textContent).toContain("schema.sql");
    fireEvent.click(screen.getByText("Schema definition"));
    await vi.advanceTimersByTimeAsync(0);
    expect(openSourceLocation).toHaveBeenCalledWith(expect.objectContaining({
      projectId: "p1", rootId: "r", path: "schema.sql",
    }));
  });

  it("keeps a readable file query live until discovery finishes and cancels it on close", async () => {
    vi.useFakeTimers();
    const searchProjectSource = vi.fn()
      .mockResolvedValueOnce({ state: "ready", revision: 1, refreshing: true,
        coverage: [{ root_id: "r", state: "ready", discovery_complete: false, refreshing: true, bounded_directories: 0, failed_directories: 0 }],
        matches: [{ root_id: "r", path: "early.ts", highlights: [] }] })
      .mockResolvedValue({ state: "ready", revision: 2, refreshing: false, coverage: [],
        matches: [{ root_id: "r", path: "early.ts", highlights: [] }, { root_id: "r", path: "late.ts", highlights: [] }] });
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({ searchProjectSource }));
    const [open, setOpen] = createSignal(true);
    render(() => <Crossbar open={open()} originProjectId="p1" initialMode="files"
      onClose={() => setOpen(false)} onEscalate={vi.fn()} onNavigateHit={vi.fn()} />);
    fireEvent.input(screen.getByTestId("crossbar-input"), { target: { value: "ts" } });
    flush();
    await vi.advanceTimersByTimeAsync(280);
    expect(screen.getAllByTestId("crossbar-inventory-file")).toHaveLength(1);
    expect(screen.getByTestId("crossbar-coverage").textContent).toBe("Results may be incomplete. Still indexing…");
    await vi.advanceTimersByTimeAsync(750);
    expect(screen.getAllByTestId("crossbar-inventory-file")).toHaveLength(2);
    expect(screen.queryByTestId("crossbar-coverage")).toBeNull();
    expect(searchProjectSource.mock.calls.map(call => call[1])).toEqual(["ts", "ts"]);
    const signal = searchProjectSource.mock.calls[1]?.[2]?.signal;
    setOpen(false);
    flush();
    expect(signal).toMatchObject({ aborted: true });
    await vi.advanceTimersByTimeAsync(10000);
    expect(searchProjectSource).toHaveBeenCalledTimes(2);
  });

  it("renders the host's ranking for a pasted full path and opens at its location", async () => {
    const searchProjectSource = vi.fn(async (_projectId: string, _query: string) => ({
      state: "ready" as const, revision: 1, refreshing: false, coverage: [],
      location: { line: 12, column: 3 },
      matches: [
        { root_id: "r", path: "docs/operations/release.md", highlights: [{ start: 0, end: 26 }] },
        { root_id: "r", path: ".task/before/docs/operations/release.md", highlights: [{ start: 13, end: 39 }] },
      ],
    }));
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({ searchProjectSource }));
    render(() => <Crossbar open originProjectId="p1" initialMode="files"
      onClose={vi.fn()} onEscalate={vi.fn()} onNavigateHit={vi.fn()} />);
    const pasted = "/Users/me/repo/docs/operations/release.md:12:3";
    fireEvent.input(screen.getByTestId("crossbar-input"), { target: { value: pasted } });
    const rows = await screen.findAllByTestId("crossbar-inventory-file");
    expect(searchProjectSource.mock.calls[0]?.[1]).toBe(pasted);
    expect(rows.map((row) => row.textContent)).toEqual([
      expect.stringContaining("docs/operations"),
      expect.stringContaining(".task/before/docs/operations"),
    ]);
    const underlined = (row: HTMLElement) =>
      [...row.querySelectorAll(".den-crossbar__match")].map((mark) => mark.textContent);
    expect(underlined(rows[0]!)).toEqual(["release.md", "docs/operations"]);
    expect(underlined(rows[1]!)).toEqual(["release.md", "docs/operations"]);
    fireEvent.click(rows[0]!);
    await waitFor(() => expect(openSourceLocation).toHaveBeenCalledWith(expect.objectContaining({
      projectId: "p1", rootId: "r", path: "docs/operations/release.md", line: 12, column: 3, focus: true,
    })));
  });

  it("jumps to a line in the file the editor shows", async () => {
    resetProjectFilesForTests();
    openFilesBuffer("p1", { rootId: "r", rootLabel: "repo", path: "src/app.ts", intent: "permanent" });
    const searchProjectSource = vi.fn();
    const search = vi.fn();
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({ search, searchProjectSource }));
    render(() => <Crossbar open originProjectId="p1"
      onClose={vi.fn()} onEscalate={vi.fn()} onNavigateHit={vi.fn()} />);
    const input = screen.getByTestId("crossbar-input");
    fireEvent.input(input, { target: { value: ":" } });
    fireEvent.input(input, { target: { value: ":42:7" } });
    const row = await screen.findByTestId("crossbar-line");
    expect(row.textContent).toContain("Go to line 42, column 7");
    expect(row.textContent).toContain("src/app.ts");
    fireEvent.keyDown(input, { key: "Enter" });
    await waitFor(() => expect(openSourceLocation).toHaveBeenCalledWith(expect.objectContaining({
      projectId: "p1", rootId: "r", path: "src/app.ts", line: 42, column: 7, focus: true,
    })));
    expect(search).not.toHaveBeenCalled();
    expect(searchProjectSource).not.toHaveBeenCalled();
    resetProjectFilesForTests();
  });

  it("finds declarations through search under #, in the Symbols tab", async () => {
    const search = vi.fn().mockResolvedValue({
      hits: [{
        hit_id: "s1", hit_kind: "symbol", source: "code", project_id: "p1", root_id: "r",
        path: "internal/config/parse.go", line: 12, title: "ParseConfig",
        context: "internal/config/parse.go:12", symbol_kind: "function",
        title_highlights: [{ start: 0, end: 5 }],
      }],
    });
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({ search }));
    render(() => <Crossbar open originProjectId="p1"
      onClose={vi.fn()} onEscalate={vi.fn()} onNavigateHit={vi.fn()} />);
    fireEvent.input(screen.getByTestId("crossbar-input"), { target: { value: "#parse" } });
    const row = await screen.findByTestId("crossbar-hit");
    expect(search).toHaveBeenCalledWith("kind:symbol parse", "p1", expect.objectContaining({ budget: "interactive" }), expect.anything());
    expect(screen.getByTestId("crossbar-mode-symbols").getAttribute("aria-selected")).toBe("true");
    expect(row.dataset.hitKind).toBe("symbol");
    expect(row.textContent).toContain("internal/config/parse.go:12");
    expect(row.textContent).toContain("Function");
    expect([...row.querySelectorAll(".den-crossbar__match")].map((mark) => mark.textContent)).toEqual(["Parse"]);
    fireEvent.click(row);
    await waitFor(() => expect(openSourceLocation).toHaveBeenCalledWith(expect.objectContaining({
      projectId: "p1", rootId: "r", path: "internal/config/parse.go", line: 12, focus: true,
    })));
  });

  it("asks for a name before the Symbols tab searches", async () => {
    const search = vi.fn();
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({ search }));
    render(() => <Crossbar open originProjectId="p1"
      onClose={vi.fn()} onEscalate={vi.fn()} onNavigateHit={vi.fn()} />);
    fireEvent.input(screen.getByTestId("crossbar-input"), { target: { value: "#" } });
    flush();
    await screen.findByTestId("crossbar-hit-status");
    fireEvent.click(screen.getByTestId("crossbar-mode-code"));
    flush();
    expect((screen.getByTestId("crossbar-input") as HTMLInputElement).value).toBe("");
    expect(search).not.toHaveBeenCalled();
  });

  it("treats > as the Actions tab and leaves it when another tab is chosen", async () => {
    const search = vi.fn();
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({ search }));
    render(() => <Crossbar open originProjectId="p1" contributionActions={crossbarCommands()}
      onClose={vi.fn()} onEscalate={vi.fn()} onNavigateHit={vi.fn()} />);
    const input = screen.getByTestId("crossbar-input") as HTMLInputElement;
    fireEvent.input(input, { target: { value: ">settings" } });
    flush();
    expect(screen.getByTestId("crossbar-mode-actions").getAttribute("aria-selected")).toBe("true");
    expect(screen.queryAllByTestId(/^crossbar-action-/).length).toBeGreaterThan(0);
    fireEvent.click(screen.getByTestId("crossbar-mode-everything"));
    flush();
    expect(input.value).toBe("settings");
    expect(screen.getByTestId("crossbar-mode-everything").getAttribute("aria-selected")).toBe("true");
  });

  it("offers a path outside every root as a project", async () => {
    const onOpenFolderAsProject = vi.fn();
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({
      search: vi.fn().mockResolvedValue({ hits: [] }),
      searchProjectSource: vi.fn(async () => ({
        state: "ready" as const, revision: 1, refreshing: false, coverage: [], matches: [],
        outside: { path: "/elsewhere/notes/today.md", kind: "file" as const },
      })),
    }));
    render(() => <Crossbar open originProjectId="p1" initialMode="files"
      onClose={vi.fn()} onEscalate={vi.fn()} onNavigateHit={vi.fn()} onOpenFolderAsProject={onOpenFolderAsProject} />);
    fireEvent.input(screen.getByTestId("crossbar-input"), { target: { value: "/elsewhere/notes/today.md" } });
    const open = await screen.findByTestId("crossbar-outside-open-project");
    expect(open.textContent).toContain("Open notes as a project");
    // The browser test runtime cannot reveal paths.
    expect(screen.queryByTestId("crossbar-outside-reveal")).toBeNull();
    fireEvent.click(open);
    await waitFor(() => expect(onOpenFolderAsProject).toHaveBeenCalledWith("/elsewhere/notes"));
  });

  it("opens a code host range at its lines", async () => {
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({
      searchProjectSource: vi.fn(async () => ({
        state: "ready" as const, revision: 1, refreshing: false, coverage: [],
        location: { line: 10, end_line: 20 },
        matches: [{ root_id: "r", path: "src/a.go", highlights: [{ start: 0, end: 8 }] }],
      })),
    }));
    render(() => <Crossbar open originProjectId="p1" initialMode="files"
      onClose={vi.fn()} onEscalate={vi.fn()} onNavigateHit={vi.fn()} />);
    fireEvent.input(screen.getByTestId("crossbar-input"), {
      target: { value: "https://github.com/painted/wolf/blob/main/src/a.go#L10-L20" },
    });
    fireEvent.click(await screen.findByTestId("crossbar-inventory-file"));
    await waitFor(() => expect(openSourceLocation).toHaveBeenCalledWith(expect.objectContaining({
      path: "src/a.go", line: 10, endLine: 20,
    })));
  });

  it("opens an indexed file in its attached root", async () => {
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({
      searchProjectSource: vi.fn(async () => ({
        state: "ready", revision: 1, refreshing: false, coverage: [],
        matches: [{ root_id: "secondary-root", path: "src/Model.ts", highlights: [] }],
      })),
    }));
    render(() => <Crossbar open originProjectId="p1" initialMode="files"
      onClose={vi.fn()} onEscalate={vi.fn()} onNavigateHit={vi.fn()} />);
    fireEvent.input(screen.getByTestId("crossbar-input"), { target: { value: "MOD" } });
    const row = await screen.findByTestId("crossbar-inventory-file");
    fireEvent.click(row);
    await waitFor(() => expect(openSourceLocation).toHaveBeenCalledWith(expect.objectContaining({
      projectId: "p1", rootId: "secondary-root", path: "src/Model.ts",
    })));
  });

  it.each(["README.md", "src/Model.ts", "nested folder/café.ts"])(
    "distinguishes the same %s path in separate folders during keyboard activation", async (path) => {
      vi.mocked(getLycaonClient).mockReturnValue(stubClient({
        searchProjectSource: vi.fn(async () => ({
          state: "ready", revision: 1, refreshing: false, coverage: [],
          matches: [
            { root_id: "primary-root", path, highlights: [] }, { root_id: "secondary-root", path, highlights: [] },
          ],
        })),
      }));
      render(() => <Crossbar open originProjectId="p1" initialMode="files"
        projectRoots={[{ id: "primary-root", label: "Primary" }, { id: "secondary-root", label: "Second folder" }]}
        onClose={vi.fn()} onEscalate={vi.fn()} onNavigateHit={vi.fn()} />);
      const input = screen.getByTestId("crossbar-input");
      fireEvent.input(input, { target: { value: path } });
      flush();
      const rows = await screen.findAllByTestId("crossbar-inventory-file");
      expect(rows.map((row) => row.textContent)).toEqual([
        expect.stringContaining("@Primary"),
        expect.stringContaining("@Second folder"),
      ]);
      fireEvent.keyDown(input, { key: "ArrowDown" });
      flush();
      fireEvent.keyDown(input, { key: "Enter" });
      flush();
      await waitFor(() => expect(openSourceLocation).toHaveBeenCalledWith(expect.objectContaining({
        projectId: "p1", rootId: "secondary-root", path,
      })));
    },
  );

  it("aborts superseded searches and refreshes indexing only while open", async () => {
    vi.useFakeTimers();
    const search = vi.fn().mockImplementationOnce(() => new Promise(() => {}))
      .mockResolvedValue({ hits: [], issues: [{ reason: "index_warming" }] });
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({ search }));
    const [open, setOpen] = createSignal(true);
    render(() => <Crossbar open={open()} originProjectId={null} onClose={() => setOpen(false)} onEscalate={vi.fn()} onNavigateHit={vi.fn()} />);
    const input = screen.getByTestId("crossbar-input");
    fireEvent.input(input, { target: { value: "first" } });
    flush();
    await vi.advanceTimersByTimeAsync(280);
    expect(search).toHaveBeenCalledTimes(1);
    const firstSignal = search.mock.calls[0]?.[3];
    fireEvent.input(input, { target: { value: "second" } });
    flush();
    expect(firstSignal).toMatchObject({ aborted: true });
    await vi.advanceTimersByTimeAsync(280);
    expect(search).toHaveBeenCalledTimes(2);
    await vi.advanceTimersByTimeAsync(750);
    expect(search).toHaveBeenCalledTimes(3);
    expect(search.mock.calls[2]?.[0]).toBe("second");
    const activeSignal = search.mock.calls[2]?.[3];
    setOpen(false);
    flush();
    expect(activeSignal).toMatchObject({ aborted: true });
    await vi.advanceTimersByTimeAsync(30_000);
    expect(search).toHaveBeenCalledTimes(3);
  });

  it("retains results when an indexing refresh fails", async () => {
    vi.useFakeTimers();
    const search = vi.fn()
      .mockResolvedValueOnce({
        hits: [{
          hit_id: "current", hit_kind: "web", source: "tool",
          project_id: "p", title: "Current result",
        }],
        issues: [{ reason: "index_warming" }],
      })
      .mockRejectedValueOnce(new Error("refresh failed"));
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({ search }));
    render(() => <Crossbar open originProjectId={null} onClose={vi.fn()}
      onEscalate={vi.fn()} onNavigateHit={vi.fn()} />);

    fireEvent.input(screen.getByTestId("crossbar-input"), {
      target: { value: "current" },
    });
    await vi.advanceTimersByTimeAsync(280);
    expect(screen.getByText("Current result")).toBeTruthy();
    await vi.advanceTimersByTimeAsync(750);
    expect(search).toHaveBeenCalledTimes(2);

    expect(screen.getByText("Current result")).toBeTruthy();
    expect(screen.queryByTestId("crossbar-searching")).toBeNull();
  });

  it("never calls an extension source for unprefixed input, then isolates prefixed results", async () => {
    vi.useFakeTimers();
    const activation: ContributionCommand = {
      id: "acme/issues:open",
      provider: "acme/issues",
      title: "Open issue",
      category: "Issues",
      icon: "tool",
      executor: "host",
      invocation: "project",
      action_kind: "mcp_tool",
      result_treatment: "discard",
      input: [{ id: "issue-id", title: "Issue", type: "string", required: true }],
    };
    const frame: ContributionFrameResponse = {
      frame_revision: "frame-source",
      commands: [activation],
      menus: [], keybindings: [], binding_defaults: [], editor_actions: [], themes: [],
      configuration: [], requirements: [], operations: [], notes: [],
      search_sources: [{
        id: "acme/issues:search", provider: "acme/issues", label: "Issues", prefix: "issues",
        requirement: "acme/issues:tracker", tool: "search", min_query_length: 2,
        max_results: 20, ready: true, activation_command: activation.id,
      }],
    };
    seedContributionFrameForTest(frame);
    const searchContributionSource = vi.fn(async () => ({
      frame_revision: "frame-source",
      source_id: "acme/issues:search",
      provider: "tracker",
      results: [{ id: "I-1", title: "Ship release", arguments: { "issue-id": "I-1" } }],
    }));
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({
      search: vi.fn(async () => ({ hits: [] })),
      searchProjectSource: vi.fn(async () => ({ state: "failed", revision: 1, refreshing: false, coverage: [], matches: [] })),
      searchContributionSource,
    }));

    render(() => (
      <Crossbar
        open
        originProjectId="p1"
        contributionActions={{ phase: "ready", commands: [activation] }}
        onClose={vi.fn()}
        onEscalate={vi.fn()}
        onNavigateHit={vi.fn()}
      />
    ));
    const input = screen.getByTestId("crossbar-input");
    fireEvent.input(input, { target: { value: "ship" } });
    flush();
    expect(screen.queryByTestId("crossbar-searching")).toBeNull();
    await vi.advanceTimersByTimeAsync(350);
    expect(searchContributionSource).not.toHaveBeenCalled();

    fireEvent.input(input, { target: { value: "issues: sh" } });
    flush();
    expect(screen.queryByTestId("crossbar-searching")).toBeNull();
    await vi.advanceTimersByTimeAsync(280);
    expect(searchContributionSource).toHaveBeenCalledOnce();
    expect(searchContributionSource).toHaveBeenCalledWith(
      "p1", "acme/issues:search",
      { frame_revision: "frame-source", query: "sh" },
      expect.any(AbortSignal),
    );
    const row = screen.getByText("Ship release");
    expect(row.closest("ul")?.textContent).toContain("From acme/issues / Issues");
    expect(screen.getAllByRole("tab", { selected: true }).map((tab) => tab.textContent)).toEqual(["Issues"]);
    for (const label of ["Everything", "Actions", "Messages", "Files", "Code", "Evidence"]) {
      fireEvent.click(screen.getByRole("tab", { name: label }));
      flush();
      expect(screen.getAllByRole("tab", { selected: true }).map((tab) => tab.textContent)).toEqual([label]);
      expect((input as HTMLInputElement).value).toBe("sh");
      fireEvent.click(screen.getByRole("tab", { name: "Issues" }));
      flush();
      expect((input as HTMLInputElement).value).toBe("issues: sh");
      expect(screen.getAllByRole("tab", { selected: true }).map((tab) => tab.textContent)).toEqual(["Issues"]);
    }
  });

  it("renders idle actions and closes after invoking settings", () => {
    const onClose = vi.fn();
    const settings = vi.fn();
    registerCommandHandler("settings.open", settings);

    render(() => (
      <Crossbar
        open
        originProjectId={null}
        contributionActions={crossbarCommands()}
        onClose={onClose}
        onEscalate={vi.fn()}
        onNavigateHit={vi.fn()}
      />
    ));

    expect(screen.getByTestId("crossbar")).toBeTruthy();
    expect(screen.getByTestId("crossbar-input").getAttribute("placeholder")).toBe(
      "Crossbar…",
    );
    fireEvent.input(screen.getByTestId("crossbar-input"), {
      target: { value: "settings" },
    });
    flush();
    const settingsRow = screen.getByTestId(
      `crossbar-action-${stockId("settings-open")}`,
    );
    fireEvent.click(settingsRow);
    flush();
    expect(settings).toHaveBeenCalledOnce();
    expect(onClose).toHaveBeenCalledOnce();
  });

  it("closes before the command handler runs", () => {
    const onClose = vi.fn();
    let closedWhenHandlerRan: boolean | undefined;
    registerCommandHandler("settings.open", () => {
      closedWhenHandlerRan = onClose.mock.calls.length > 0;
    });

    render(() => (
      <Crossbar
        open
        originProjectId={null}
        contributionActions={crossbarCommands()}
        onClose={onClose}
        onEscalate={vi.fn()}
        onNavigateHit={vi.fn()}
      />
    ));

    fireEvent.input(screen.getByTestId("crossbar-input"), {
      target: { value: "settings" },
    });
    flush();
    fireEvent.click(
      screen.getByTestId(`crossbar-action-${stockId("settings-open")}`),
    );
    flush();
    expect(closedWhenHandlerRan).toBe(true);
  });

  it("refuses to submit an open command form after the contribution frame changes until reopened", async () => {
    const baseCommand = {
      id: "acme/issues:create",
      provider: "acme/issues",
      title: "Create issue",
      category: "Issues",
      icon: "tool",
      executor: "host" as const,
      invocation: "project" as const,
      action_kind: "mcp_tool" as const,
      result_treatment: "discard" as const,
      input: [{ id: "title", title: "Title", type: "string" as const, required: true }],
    };
    const updatedCommand = {
      ...baseCommand,
      title: "Create issue v2",
    };
    const makeFrame = (revision: string, command: typeof baseCommand) => ({
      frame_revision: revision,
      commands: [command],
      menus: [],
      keybindings: [],
      binding_defaults: [],
      editor_actions: [],
      themes: [],
      configuration: [],
      requirements: [],
      search_sources: [],
      operations: [],
      notes: [],
    });
    const invokeProjectCommand = vi.fn(async () => ({
      status: "completed" as const,
      frame_revision: "frame-2",
    }));
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({ invokeProjectCommand }));
    seedContributionFrameForTest(makeFrame("frame-1", baseCommand));

    render(() => (
      <Crossbar
        open
        initialMode="actions"
        originProjectId="p1"
        contributionActions={crossbarCommands()}
        onClose={vi.fn()}
        onEscalate={vi.fn()}
        onNavigateHit={vi.fn()}
      />
    ));

    fireEvent.click(await screen.findByText("Create issue"));
    flush();
    fireEvent.input(screen.getByLabelText("Title *"), { target: { value: "Bug report" } });
    flush();

    // Extension reloads with a new frame revision for the same command id.
    seedContributionFrameForTest(makeFrame("frame-2", updatedCommand));
    flush();

    fireEvent.click(screen.getByTestId("contribution-command-run"));
    flush();
    expect(await screen.findByRole("alert")).toBeTruthy();
    expect(invokeProjectCommand).not.toHaveBeenCalled();

    // Returning to the list and reopening picks up the updated command and revision.
    fireEvent.click(screen.getByTestId("contribution-command-back"));
    flush();
    fireEvent.click(await screen.findByText("Create issue v2"));
    flush();
    fireEvent.input(screen.getByLabelText("Title *"), { target: { value: "Bug report v2" } });
    flush();
    fireEvent.click(screen.getByTestId("contribution-command-run"));
    flush();

    await waitFor(() => expect(invokeProjectCommand).toHaveBeenCalledOnce());
    expect(invokeProjectCommand).toHaveBeenCalledWith(
      "p1",
      baseCommand.id,
      expect.objectContaining({
        frame_revision: "frame-2",
        args: { title: "Bug report v2" },
      }),
    );
  });

  it("refuses activating a source search result shown under an older contribution frame", async () => {
    const makeFrame = (revision: string, commandTitle: string) => ({
      frame_revision: revision,
      commands: [{
        id: "acme/issues:open",
        provider: "acme/issues",
        title: commandTitle,
        category: "Issues",
        icon: "tool",
        executor: "host" as const,
        invocation: "project" as const,
        action_kind: "mcp_tool" as const,
        result_treatment: "discard" as const,
        input: [{ id: "issue_id", title: "Issue ID", type: "string" as const, required: true }],
      }],
      menus: [],
      keybindings: [],
      binding_defaults: [],
      editor_actions: [],
      themes: [],
      configuration: [],
      requirements: [],
      search_sources: [{
        id: "acme/issues:search",
        provider: "acme/issues",
        label: "Issues",
        prefix: "issues",
        requirement: "acme/issues:mcp",
        tool: "search_issues",
        min_query_length: 2,
        max_results: 10,
        ready: true,
        activation_command: "acme/issues:open",
      }],
      operations: [],
      notes: [],
    });

    let resolveSecond!: (value: {
      frame_revision: string;
      results: Array<{ id: string; title: string; arguments: Record<string, unknown> }>;
    }) => void;
    const secondSearch = new Promise<{
      frame_revision: string;
      results: Array<{ id: string; title: string; arguments: Record<string, unknown> }>;
    }>((resolve) => {
      resolveSecond = resolve;
    });
    const searchContributionSource = vi.fn()
      .mockResolvedValueOnce({
        frame_revision: "frame-1",
        results: [{ id: "res-1", title: "Old issue row", arguments: { issue_id: "I-1" } }],
      })
      .mockReturnValueOnce(secondSearch);
    const invokeProjectCommand = vi.fn(async () => ({
      status: "completed" as const,
      frame_revision: "frame-2",
    }));
    vi.mocked(getLycaonClient).mockReturnValue(
      stubClient({ searchContributionSource, invokeProjectCommand }),
    );
    seedContributionFrameForTest(makeFrame("frame-1", "Open issue v1"));

    render(() => (
      <Crossbar
        open
        originProjectId="p1"
        contributionActions={crossbarCommands()}
        onClose={vi.fn()}
        onEscalate={vi.fn()}
        onNavigateHit={vi.fn()}
      />
    ));

    fireEvent.input(screen.getByTestId("crossbar-input"), { target: { value: "issues:bug" } });
    const oldRow = await screen.findByText("Old issue row");

    // Extension reloads with a new frame revision keeping the same command id.
    seedContributionFrameForTest(makeFrame("frame-2", "Open issue v2"));
    flush();

    fireEvent.click(oldRow);
    invokeCommand("list.confirm");
    flush();
    await Promise.resolve();
    await Promise.resolve();
    expect(invokeProjectCommand).not.toHaveBeenCalled();
    expect(screen.queryByTestId("contribution-command-flow")).toBeNull();

    // Once search results refresh under frame-2, activating the fresh row runs frame-2.
    await waitFor(() => expect(searchContributionSource).toHaveBeenCalledTimes(2));
    resolveSecond({
      frame_revision: "frame-2",
      results: [{ id: "res-2", title: "Fresh issue row", arguments: { issue_id: "I-2" } }],
    });
    const freshRow = await screen.findByText("Fresh issue row");
    // The Enter on the old row chose nothing in the new list.
    await Promise.resolve();
    await Promise.resolve();
    expect(invokeProjectCommand).not.toHaveBeenCalled();
    fireEvent.click(freshRow);
    flush();

    await waitFor(() => expect(invokeProjectCommand).toHaveBeenCalledOnce());
    expect(invokeProjectCommand).toHaveBeenCalledWith(
      "p1",
      "acme/issues:open",
      expect.objectContaining({
        frame_revision: "frame-2",
        args: { issue_id: "I-2" },
      }),
    );
  });

  it("cycles modes via mode pills", () => {
    render(() => (
      <Crossbar
        open
        originProjectId={null}
        contributionActions={crossbarCommands()}
        onClose={vi.fn()}
        onEscalate={vi.fn()}
        onNavigateHit={vi.fn()}
      />
    ));

    fireEvent.click(screen.getByTestId("crossbar-mode-actions"));
    flush();
    expect(
      screen.getByTestId("crossbar-mode-actions").getAttribute("aria-selected"),
    ).toBe("true");
    fireEvent.click(screen.getByTestId("crossbar-mode-evidence"));
    flush();
    expect(
      screen.getByTestId("crossbar-mode-evidence").getAttribute("aria-selected"),
    ).toBe("true");
  });

  it("uses platform display and live rebinds for local search shortcuts", async () => {
    setShortcutPlatformForTests("macos");
    await saveShortcutOverride(
      stockBindingId("search-toggle-match-case"),
      "Mod+J",
    );
    render(() => (
      <Crossbar
        open
        originProjectId={null}
        contributionActions={crossbarCommands()}
        onClose={vi.fn()}
        onEscalate={vi.fn()}
        onNavigateHit={vi.fn()}
      />
    ));

    const toggle = screen.getByTestId("crossbar-toggle-case");
    expect(toggle.getAttribute("data-tip")).toBe("Match case (⌘J)");
    expect(toggle.getAttribute("aria-keyshortcuts")).toBe("Meta+J");

    const panel = screen.getByTestId("crossbar");
    fireEvent.keyDown(panel, {
      key: "j",
      code: "KeyJ",
      metaKey: true,
    });
    flush();
    expect(toggle.getAttribute("aria-pressed")).toBe("true");

    expect(
      screen.getByTestId("crossbar-mode-symbols").getAttribute("data-tip"),
    ).toBe("Symbols (⌘5)");
    expect(
      screen.getByTestId("crossbar-mode-evidence").getAttribute("data-tip"),
    ).toBe("Evidence (⌘7)");
    fireEvent.keyDown(panel, {
      key: "5",
      code: "Digit5",
      metaKey: true,
    });
    flush();
    expect(
      screen
        .getByTestId("crossbar-mode-symbols")
        .getAttribute("aria-selected"),
    ).toBe("true");
    fireEvent.keyDown(panel, {
      key: "7",
      code: "Digit7",
      metaKey: true,
    });
    flush();
    expect(
      screen
        .getByTestId("crossbar-mode-evidence")
        .getAttribute("aria-selected"),
    ).toBe("true");
  });

  it("escalates with the current query after closing", async () => {
    const onClose = vi.fn();
    const onEscalate = vi.fn();
    render(() => (
      <Crossbar
        open
        originProjectId="proj-1"
        seed="needle"
        onClose={onClose}
        onEscalate={onEscalate}
        onNavigateHit={vi.fn()}
      />
    ));

    fireEvent.click(screen.getByTestId("crossbar-escalate"));
    expect(onClose).toHaveBeenCalledOnce();
    expect(onEscalate).toHaveBeenCalledWith({
      query: "needle",
      originProjectId: "proj-1",
      mode: "everything",
    });
  });

  it("restores focus on dismissal and relinquishes it on navigation", async () => {
    const [open, setOpen] = createSignal(false);
    render(() => (
      <>
        <button type="button" data-testid="palette-opener">Open</button>
        <button type="button" data-testid="search-destination">Destination</button>
        <Crossbar
          open={open()}
          originProjectId="proj-1"
          seed="needle"
          onClose={() => setOpen(false)}
          onEscalate={() => {
            screen.getByTestId("search-destination").focus();
            setOpen(false);
          }}
          onNavigateHit={vi.fn()}
        />
      </>
    ));

    const opener = screen.getByTestId("palette-opener");
    opener.focus();
    setOpen(true);
    await waitFor(() => {
      expect(document.activeElement).toBe(screen.getByTestId("crossbar-input"));
    });
    fireEvent.click(screen.getByTestId("crossbar-backdrop"));
    flush();
    await waitFor(() => expect(document.activeElement).toBe(opener));

    setOpen(true);
    await waitFor(() => {
      expect(document.activeElement).toBe(screen.getByTestId("crossbar-input"));
    });
    fireEvent.click(screen.getByTestId("crossbar-escalate"));
    flush();
    await waitFor(() => {
      expect(document.activeElement).toBe(screen.getByTestId("search-destination"));
    });
  });

  it("idle home lists recent queries; activating one seeds the input", () => {
    recordRecentQuery("kind:code auth", null);
    render(() => (
      <Crossbar
        open
        originProjectId={null}
        contributionActions={crossbarCommands()}
        onClose={vi.fn()}
        onEscalate={vi.fn()}
        onNavigateHit={vi.fn()}
      />
    ));

    const recent = screen.getByTestId("crossbar-recent");
    expect(recent.textContent).toContain("kind:code auth");
    fireEvent.click(recent);
    flush();
    expect(
      (screen.getByTestId("crossbar-input") as HTMLInputElement).value,
    ).toBe("kind:code auth");
    expect(screen.getByTestId("crossbar")).toBeTruthy();
  });

  it("records last-run action ids for recency boost", () => {
    registerCommandHandler("settings.open", vi.fn());
    render(() => (
      <Crossbar
        open
        originProjectId={null}
        contributionActions={crossbarCommands()}
        onClose={vi.fn()}
        onEscalate={vi.fn()}
        onNavigateHit={vi.fn()}
      />
    ));
    fireEvent.input(screen.getByTestId("crossbar-input"), {
      target: { value: "settings" },
    });
    flush();
    fireEvent.click(
      screen.getByTestId(`crossbar-action-${stockId("settings-open")}`),
    );
    flush();
    expect(listRecentActionIds()).toEqual([stockId("settings-open")]);
  });

  it("footer keeps hints only — escalate lives in the list", () => {
    render(() => (
      <Crossbar
        open
        originProjectId={null}
        contributionActions={crossbarCommands()}
        seed="needle"
        onClose={vi.fn()}
        onEscalate={vi.fn()}
        onNavigateHit={vi.fn()}
      />
    ));
    expect(screen.queryByTestId("crossbar-escalate-footer")).toBeNull();
    expect(screen.getByTestId("crossbar-escalate")).toBeTruthy();
    expect(screen.getByTestId("crossbar-footer").textContent).toContain("Esc");
  });

  it("go-to chat row navigates via onNavigateTarget after closing", async () => {
    const onClose = vi.fn();
    const onNavigateTarget = vi.fn();
    render(() => (
      <Crossbar
        open
        originProjectId={null}
        contributionActions={crossbarCommands()}
        gotoTargets={[
          {
            kind: "session",
            projectId: "p1",
            sessionId: "s1",
            label: "fix auth bug",
            context: "Api",
          },
        ]}
        onClose={onClose}
        onEscalate={vi.fn()}
        onNavigateHit={vi.fn()}
        onNavigateTarget={onNavigateTarget}
      />
    ));

    const row = screen.getByTestId("crossbar-goto");
    expect(row.textContent).toContain("fix auth bug");
    expect(row.textContent).toContain("Chat");
    fireEvent.click(row);
    await waitFor(() => {
      expect(onNavigateTarget).toHaveBeenCalledWith({
        kind: "session",
        projectId: "p1",
        sessionId: "s1",
        label: "fix auth bug",
        context: "Api",
      });
    });
    expect(onClose).toHaveBeenCalledOnce();
  });

  it("walks adjacent visible results with repeated arrow keys", () => {
    const onNavigateTarget = vi.fn();
    render(() => (
      <Crossbar
        open
        originProjectId={null}
        contributionActions={{ phase: "ready", commands: [] }}
        gotoTargets={[
          { kind: "project", projectId: "p1", label: "Target one" },
          { kind: "project", projectId: "p2", label: "Target two" },
          { kind: "project", projectId: "p3", label: "Target three" },
        ]}
        seed="target"
        onClose={vi.fn()}
        onEscalate={vi.fn()}
        onNavigateHit={vi.fn()}
        onNavigateTarget={onNavigateTarget}
      />
    ));

    const rows = screen.getAllByTestId("crossbar-goto");
    const input = screen.getByTestId("crossbar-input");
    expect(
      rows[0]?.classList.contains("den-crossbar__row--active"),
    ).toBe(true);

    fireEvent.keyDown(input, { key: "ArrowDown", code: "ArrowDown" });
    flush();
    expect(
      rows[1]?.classList.contains("den-crossbar__row--active"),
    ).toBe(true);

    fireEvent.keyDown(input, { key: "ArrowDown", code: "ArrowDown" });
    flush();
    expect(
      rows[2]?.classList.contains("den-crossbar__row--active"),
    ).toBe(true);
    // Enter opens the row the highlight is on.
    fireEvent.keyDown(input, { key: "Enter", code: "Enter" });
    flush();
    expect(onNavigateTarget).toHaveBeenLastCalledWith(expect.objectContaining({ projectId: "p3" }));

    fireEvent.keyDown(input, { key: "ArrowUp", code: "ArrowUp" });
    flush();
    expect(
      rows[1]?.classList.contains("den-crossbar__row--active"),
    ).toBe(true);

    fireEvent.input(input, { target: { value: "target t" } });
    flush();
    const filteredRows = screen.getAllByTestId("crossbar-goto");
    expect(
      filteredRows[0]?.classList.contains("den-crossbar__row--active"),
    ).toBe(true);

    fireEvent.keyDown(input, { key: "ArrowDown", code: "ArrowDown" });
    flush();
    expect(
      filteredRows[1]?.classList.contains("den-crossbar__row--active"),
    ).toBe(true);
  });

  it("Enter before results land opens the top hit, not depth search", async () => {
    let resolveSearch: ((v: unknown) => void) | undefined;
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({
      search: () =>
        new Promise((resolve) => {
          resolveSearch = resolve;
        }),
    }));

    const onEscalate = vi.fn();
    const onNavigateHit = vi.fn();
    const onClose = vi.fn();
    render(() => (
      <Crossbar
        open
        originProjectId={null}
        contributionActions={crossbarCommands()}
        onClose={onClose}
        onEscalate={onEscalate}
        onNavigateHit={onNavigateHit}
      />
    ));

    fireEvent.input(screen.getByTestId("crossbar-input"), {
      target: { value: "crossbar.md" },
    });
    await waitFor(() => expect(resolveSearch).toBeDefined());

    invokeCommand("list.confirm");
    expect(onEscalate).not.toHaveBeenCalled();

    resolveSearch?.({
      hits: [
        {
          hit_id: "file:crossbar",
          hit_kind: "file",
          source: "code",
          project_id: "p1",
          root_id: "secondary-root",
          path: "docs/crossbar.md",
          title: "crossbar.md",
          score: 0.95,
        },
      ],
    });

    await waitFor(() =>
      expect(vi.mocked(openSourceLocation)).toHaveBeenCalledTimes(1),
    );
    expect(vi.mocked(openSourceLocation).mock.calls[0]?.[0]).toMatchObject({
      projectId: "p1",
      rootId: "secondary-root",
      path: "docs/crossbar.md",
    });
    expect(onEscalate).not.toHaveBeenCalled();
    expect(onClose).toHaveBeenCalledOnce();
    expect(onNavigateHit).not.toHaveBeenCalled();
  });

  it("typing again revokes a queued Enter", async () => {
    vi.useFakeTimers();
    let resolveSearch: ((v: unknown) => void) | undefined;
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({
      search: () =>
        new Promise((resolve) => {
          resolveSearch = resolve;
        }),
    }));

    const onNavigateHit = vi.fn();
    render(() => (
      <Crossbar
        open
        originProjectId={null}
        contributionActions={crossbarCommands()}
        onClose={vi.fn()}
        onEscalate={vi.fn()}
        onNavigateHit={onNavigateHit}
      />
    ));

    const input = screen.getByTestId("crossbar-input");
    fireEvent.input(input, { target: { value: "omni" } });
    await vi.advanceTimersByTimeAsync(280);
    expect(resolveSearch).toBeDefined();
    invokeCommand("list.confirm");
    fireEvent.input(input, { target: { value: "crossbar.md" } });

    resolveSearch?.({
      hits: [
        {
          hit_kind: "file",
          source: "code",
          project_id: "p1",
          root_id: "secondary-root",
          path: "docs/crossbar.md",
          score: 0.95,
        },
      ],
    });
    await vi.advanceTimersByTimeAsync(0);
    expect(vi.mocked(openSourceLocation)).not.toHaveBeenCalled();
    expect(onNavigateHit).not.toHaveBeenCalled();
  });

  it("closing the box revokes a queued Enter and drops the in-flight search", async () => {
    vi.useFakeTimers();
    let resolveSearch: ((v: unknown) => void) | undefined;
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({
      search: () =>
        new Promise((resolve) => {
          resolveSearch = resolve;
        }),
    }));

    const [open, setOpen] = createSignal(true);
    const onNavigateHit = vi.fn();
    render(() => (
      <Crossbar
        open={open()}
        originProjectId={null}
        contributionActions={crossbarCommands()}
        onClose={() => setOpen(false)}
        onEscalate={vi.fn()}
        onNavigateHit={onNavigateHit}
      />
    ));

    fireEvent.input(screen.getByTestId("crossbar-input"), {
      target: { value: "omni" },
    });
    await vi.advanceTimersByTimeAsync(280);
    expect(resolveSearch).toBeDefined();
    invokeCommand("list.confirm");
    setOpen(false);
    resolveSearch?.({
      hits: [
        {
          hit_kind: "file",
          source: "code",
          project_id: "p1",
          root_id: "secondary-root",
          path: "docs/crossbar.md",
          score: 0.95,
        },
      ],
    });
    await vi.advanceTimersByTimeAsync(0);
    expect(vi.mocked(openSourceLocation)).not.toHaveBeenCalled();
    expect(onNavigateHit).not.toHaveBeenCalled();

    setOpen(true);
    await vi.advanceTimersByTimeAsync(0);
    expect(screen.queryByTestId("crossbar-hit")).toBeNull();
  });

  it("asks the host for the interactive search budget", async () => {
    const search = vi.fn().mockResolvedValue({ hits: [] });
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({
      search,
    }));

    render(() => (
      <Crossbar
        open
        originProjectId="proj-1"
        contributionActions={crossbarCommands()}
        onClose={vi.fn()}
        onEscalate={vi.fn()}
        onNavigateHit={vi.fn()}
      />
    ));
    fireEvent.input(screen.getByTestId("crossbar-input"), {
      target: { value: "toolbar" },
    });
    await waitFor(() => expect(search).toHaveBeenCalled());
    expect(search.mock.calls[0]?.[2]).toMatchObject({ budget: "interactive" });
  });

  it("seeds Evidence mode when requested", () => {
    render(() => (
      <Crossbar
        open
        originProjectId={null}
        contributionActions={crossbarCommands()}
        initialMode="evidence"
        onClose={vi.fn()}
        onEscalate={vi.fn()}
        onNavigateHit={vi.fn()}
      />
    ));
    expect(
      screen.getByTestId("crossbar-mode-evidence").getAttribute("aria-selected"),
    ).toBe("true");
  });
});

describe("source lane keyboard", () => {
  it("Enter runs the highlighted source result once, with its own arguments, instead of escalating", async () => {
    const onEscalate = vi.fn();
    const onClose = vi.fn();
    const invokeProjectCommand = vi.fn(async () => ({ status: "completed" as const, frame_revision: "frame-source" }));
    const activation: ContributionCommand = {
      id: "acme/issues:open",
      provider: "acme/issues",
      title: "Open issue",
      category: "Issues",
      icon: "tool",
      executor: "host",
      invocation: "project",
      action_kind: "mcp_tool",
      result_treatment: "discard",
      input: [{ id: "issue-id", title: "Issue", type: "string", required: true }],
    };
    const frame: ContributionFrameResponse = {
      frame_revision: "frame-source",
      commands: [activation],
      menus: [], keybindings: [], binding_defaults: [], editor_actions: [], themes: [],
      configuration: [], requirements: [], operations: [], notes: [],
      search_sources: [{
        id: "acme/issues:search", provider: "acme/issues", label: "Issues", prefix: "issues",
        requirement: "acme/issues:tracker", tool: "search", min_query_length: 2,
        max_results: 20, ready: true, activation_command: activation.id,
      }],
    };
    seedContributionFrameForTest(frame);
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({
      search: vi.fn(async () => ({ hits: [] })),
      searchContributionSource: vi.fn(async () => ({
        frame_revision: "frame-source",
        source_id: "acme/issues:search",
        provider: "tracker",
        results: [
          { id: "I-1", title: "Ship release", arguments: { "issue-id": "I-1" } },
          { id: "I-2", title: "Fix bug", arguments: { "issue-id": "I-2" } },
        ],
      })),
      invokeProjectCommand,
      resolveContributionChoices: vi.fn(async () => ({ choices: [] })),
    }));

    render(() => (
      <Crossbar
        open
        originProjectId="p1"
        contributionActions={{ phase: "ready", commands: [activation] }}
        onClose={onClose}
        onEscalate={onEscalate}
        onNavigateHit={vi.fn()}
      />
    ));
    fireEvent.input(screen.getByTestId("crossbar-input"), {
      target: { value: "issues: sh" },
    });
    await screen.findByText("Fix bug");

    invokeCommand("list.down");
    const rows = screen.getAllByTestId("contribution-search-result");
    await waitFor(() => {
      expect(rows[1]?.classList.contains("den-crossbar__row--active")).toBe(true);
    });
    invokeCommand("list.confirm");
    await waitFor(() => expect(onClose).toHaveBeenCalled());
    expect(invokeProjectCommand.mock.calls).toEqual([
      ["p1", "acme/issues:open", expect.objectContaining({ frame_revision: "frame-source", args: { "issue-id": "I-2" } })],
    ]);
    expect(onEscalate).not.toHaveBeenCalled();
  });

  it("runs a waiting Enter for its own source query only", async () => {
    const activation: ContributionCommand = {
      id: "acme/issues:open",
      provider: "acme/issues",
      title: "Open issue",
      category: "Issues",
      icon: "tool",
      executor: "host",
      invocation: "project",
      action_kind: "mcp_tool",
      result_treatment: "discard",
      input: [{ id: "issue-id", title: "Issue", type: "string", required: true }],
    };
    const frame = (revision: string): ContributionFrameResponse => ({
      frame_revision: revision,
      commands: [activation],
      menus: [], keybindings: [], binding_defaults: [], editor_actions: [], themes: [],
      configuration: [], requirements: [], operations: [], notes: [],
      search_sources: [{
        id: "acme/issues:search", provider: "acme/issues", label: "Issues", prefix: "issues",
        requirement: "acme/issues:tracker", tool: "search", min_query_length: 2,
        max_results: 20, ready: true, activation_command: activation.id,
      }],
    });
    seedContributionFrameForTest(frame("frame-1"));

    const answers: Array<() => void> = [];
    const invokeProjectCommand = vi.fn(async () => ({ status: "completed" as const, frame_revision: "frame-2" }));
    const searchContributionSource = vi.fn((_pid: string, _sourceId: string, body: { query: string; frame_revision: string }) =>
      new Promise((resolve) => {
        const id = `${body.query} ${body.frame_revision}`;
        answers.push(() => resolve({
          frame_revision: body.frame_revision,
          source_id: "acme/issues:search",
          provider: "tracker",
          results: [{ id, title: id, arguments: { "issue-id": id } }],
        }));
      }));
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({
      search: vi.fn(async () => ({ hits: [] })),
      searchContributionSource,
      invokeProjectCommand,
      resolveContributionChoices: vi.fn(async () => ({ choices: [] })),
    }));

    render(() => (
      <Crossbar
        open
        originProjectId="p1"
        contributionActions={{ phase: "ready", commands: [activation] }}
        onClose={vi.fn()}
        onEscalate={vi.fn()}
        onNavigateHit={vi.fn()}
      />
    ));
    const input = screen.getByTestId("crossbar-input");
    const typeAndConfirm = async (query: string) => {
      const asked = answers.length;
      fireEvent.input(input, { target: { value: `issues: ${query}` } });
      invokeCommand("list.confirm");
      await waitFor(() => expect(answers).toHaveLength(asked + 1));
    };
    const settledWithoutRun = async (row: string) => {
      await screen.findByText(row);
      await Promise.resolve();
      await Promise.resolve();
      expect(invokeProjectCommand).not.toHaveBeenCalled();
      expect(screen.queryByTestId("contribution-command-flow")).toBeNull();
    };

    // The extension reloads while Enter waits for the first results.
    await typeAndConfirm("aa");
    seedContributionFrameForTest(frame("frame-2"));
    await waitFor(() => expect(answers).toHaveLength(2));
    answers[1]?.();
    await settledWithoutRun("aa frame-2");

    // Enter over the rows of the previous query chooses neither them nor their successors.
    await typeAndConfirm("bb");
    answers[2]?.();
    await settledWithoutRun("bb frame-2");

    // With no row on screen, Enter waits for the first row of the query it was pressed for.
    fireEvent.input(input, { target: { value: "" } });
    await waitFor(() => expect(screen.queryByText("bb frame-2")).toBeNull());
    await typeAndConfirm("cc");
    expect(invokeProjectCommand).not.toHaveBeenCalled();
    answers[3]?.();
    await waitFor(() => expect(invokeProjectCommand).toHaveBeenCalledOnce());
    expect(invokeProjectCommand).toHaveBeenCalledWith(
      "p1",
      "acme/issues:open",
      expect.objectContaining({ frame_revision: "frame-2", args: { "issue-id": "cc frame-2" } }),
    );
  });

  it("ignores clicks on stale source results while a newer source query is pending", async () => {
    const activation: ContributionCommand = {
      id: "acme/issues:open",
      provider: "acme/issues",
      title: "Open issue",
      icon: "issue",
      executor: "host",
      invocation: "project",
      action_kind: "mcp_tool",
      result_treatment: "discard",
      input: [{ id: "issue-id", title: "Issue", type: "string", required: true }],
    };
    const frame: ContributionFrameResponse = {
      frame_revision: "frame-source-click",
      commands: [activation],
      menus: [], keybindings: [], binding_defaults: [], editor_actions: [], themes: [],
      configuration: [], requirements: [], operations: [], notes: [],
      search_sources: [{
        id: "acme/issues:search", provider: "acme/issues", label: "Issues", prefix: "issues",
        requirement: "acme/issues:tracker", tool: "search", min_query_length: 2,
        max_results: 20, ready: true, activation_command: activation.id,
      }],
    };
    seedContributionFrameForTest(frame);

    let resolveB!: (value: { frame_revision: string; source_id: string; provider: string; results: Array<{ id: string; title: string; arguments: Record<string, string> }> }) => void;
    const invokeProjectCommand = vi.fn(async () => ({ status: "completed" as const, frame_revision: "frame-source-click" }));
    const searchContributionSource = vi.fn((_pid: string, _sourceId: string, body: { query: string }) => {
      if (body.query === "aa") {
        return Promise.resolve({
          frame_revision: "frame-source-click",
          source_id: "acme/issues:search",
          provider: "tracker",
          results: [{ id: "I-A", title: "Old result A", arguments: { "issue-id": "I-A" } }],
        });
      }
      return new Promise((resolve) => { resolveB = resolve; });
    });
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({
      search: vi.fn(async () => ({ hits: [] })),
      searchContributionSource,
      invokeProjectCommand,
      resolveContributionChoices: vi.fn(async () => ({ choices: [] })),
    }));

    render(() => (
      <Crossbar
        open
        originProjectId="p1"
        contributionActions={{ phase: "ready", commands: [activation] }}
        onClose={vi.fn()}
        onEscalate={vi.fn()}
        onNavigateHit={vi.fn()}
      />
    ));

    const input = screen.getByTestId("crossbar-input");
    fireEvent.input(input, { target: { value: "issues: aa" } });
    const staleRow = await screen.findByText("Old result A");

    // Edit the query to bb and immediately click the still-rendered row from aa.
    fireEvent.input(input, { target: { value: "issues: bb" } });
    fireEvent.click(staleRow);
    await Promise.resolve();
    await Promise.resolve();
    expect(screen.queryByTestId("contribution-command-flow")).toBeNull();
    expect(invokeProjectCommand).not.toHaveBeenCalled();

    // Once bb's results arrive, clicking the fresh row works normally.
    await waitFor(() => expect(resolveB).toBeDefined());
    resolveB({
      frame_revision: "frame-source-click",
      source_id: "acme/issues:search",
      provider: "tracker",
      results: [{ id: "I-B", title: "New result B", arguments: { "issue-id": "I-B" } }],
    });
    const freshRow = await screen.findByText("New result B");
    fireEvent.click(freshRow);
    await waitFor(() => expect(invokeProjectCommand).toHaveBeenCalledOnce());
    expect(invokeProjectCommand).toHaveBeenCalledWith(
      "p1",
      "acme/issues:open",
      expect.objectContaining({ args: { "issue-id": "I-B" } }),
    );
  });
});

describe("in-flight search invalidation", () => {
  it.each([false, true])("retains the coverage note during source refresh, with matches: %s", async (hasMatches) => {
    vi.useFakeTimers();
    const partial: SourceSearchResponse = {
      state: "ready", revision: 1, refreshing: true,
      coverage: [{ root_id: "r", state: "ready", discovery_complete: false,
        refreshing: true, bounded_directories: 0, failed_directories: 0 }],
      matches: hasMatches ? [{ root_id: "r", path: "schema.sql", highlights: [] }] : [],
    };
    let finishRefresh!: (value: SourceSearchResponse) => void;
    const searchProjectSource = vi.fn().mockResolvedValueOnce(partial)
      .mockImplementationOnce(() => new Promise<SourceSearchResponse>((resolve) => { finishRefresh = resolve; }));
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({ searchProjectSource }));
    render(() => <Crossbar open originProjectId="proj-a" initialMode="files" seed="schema"
      onClose={vi.fn()} onEscalate={vi.fn()} onNavigateHit={vi.fn()} />);
    await vi.advanceTimersByTimeAsync(280);
    const noteId = hasMatches ? "crossbar-coverage" : "crossbar-hit-status";
    const note = screen.getByTestId(noteId);
    const noteText = note.textContent;
    expect(noteText).toBeTruthy();

    applySourceChangesEvent({ project_id: "proj-a", workspace_id: "workspace",
      workspace_kind: "project", resync: true, changes: [] });
    await vi.advanceTimersByTimeAsync(400);
    expect(screen.getByTestId(noteId)).toBe(note);
    expect(note.textContent).toBe(noteText);
    await vi.advanceTimersByTimeAsync(280);
    expect(searchProjectSource).toHaveBeenCalledTimes(2);
    expect(screen.getByTestId(noteId)).toBe(note);
    expect(note.textContent).toBe(noteText);
    expect(screen.queryAllByTestId("crossbar-inventory-file")).toHaveLength(hasMatches ? 1 : 0);

    finishRefresh({ ...partial, refreshing: false, coverage: [] });
    await vi.advanceTimersByTimeAsync(0);
    expect(screen.queryByTestId(noteId)?.textContent ?? "").not.toBe(noteText);
  });

  it("retains search coverage while a replacement query is pending", async () => {
    vi.useFakeTimers();
    let finish!: (value: unknown) => void;
    const search = vi.fn().mockResolvedValueOnce({
      hits: [{ hit_id: "one", hit_kind: "message", source: "message", project_id: "p",
        title: "Schema discussion" }],
      exhaustive: false, issues: [{ executor: "code", reason: "catalog_incomplete" }],
    }).mockImplementationOnce(() => new Promise((resolve) => { finish = resolve; }));
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({ search }));
    render(() => <Crossbar open originProjectId={null} seed="schema"
      onClose={vi.fn()} onEscalate={vi.fn()} onNavigateHit={vi.fn()} />);
    await vi.advanceTimersByTimeAsync(280);
    const note = screen.getByTestId("crossbar-coverage");
    fireEvent.input(screen.getByTestId("crossbar-input"), { target: { value: "schemas" } });
    expect(screen.getByTestId("crossbar-coverage")).toBe(note);
    await vi.advanceTimersByTimeAsync(280);
    expect(screen.getByTestId("crossbar-coverage")).toBe(note);
    expect(screen.getByText("Schema discussion")).toBeTruthy();
    finish({ hits: [], exhaustive: true, issues: [] });
    await vi.advanceTimersByTimeAsync(0);
    expect(screen.queryByTestId("crossbar-coverage")).toBeNull();
  });

  it("refreshes the open search box after source changes", async () => {
    vi.useFakeTimers();
    const search = vi.fn().mockResolvedValue({ hits: [], issues: [] });
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({ search }));
    render(() => <Crossbar open originProjectId="proj-a" contributionActions={{ phase: "ready", commands: [] }}
      onClose={vi.fn()} onEscalate={vi.fn()} onNavigateHit={vi.fn()} />);
    fireEvent.input(screen.getByTestId("crossbar-input"), { target: { value: "needle" } });
    await vi.advanceTimersByTimeAsync(300);
    search.mockClear();
    applySourceChangesEvent({ project_id: "proj-a", workspace_id: "workspace",
      workspace_kind: "project", resync: true, changes: [] });
    await vi.advanceTimersByTimeAsync(450);
    expect(search).toHaveBeenCalledTimes(1);
    expect(search.mock.calls[0]?.[0]).toContain("needle");
  });

  it("drops a slow response that lands after a newer query was scheduled", async () => {
    vi.useFakeTimers();
    const resolvers: Array<(value: unknown) => void> = [];
    const search = vi.fn(
      () => new Promise((resolve) => resolvers.push(resolve)),
    );
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({
      search,
    }));

    render(() => (
      <Crossbar
        open
        originProjectId={null}
        contributionActions={{ phase: "ready", commands: [] }}
        onClose={vi.fn()}
        onEscalate={vi.fn()}
        onNavigateHit={vi.fn()}
      />
    ));
    const input = screen.getByTestId("crossbar-input");
    fireEvent.input(input, { target: { value: "alpha" } });
    await vi.advanceTimersByTimeAsync(280);
    expect(search).toHaveBeenCalledTimes(1);

    fireEvent.input(input, { target: { value: "alphabet" } });
    resolvers[0]?.({
      hits: [{
        hit_id: "stale-1", hit_kind: "web", source: "tool",
        project_id: "p", title: "Stale alpha hit",
      }],
    });
    await vi.advanceTimersByTimeAsync(50);
    expect(screen.queryByText("Stale alpha hit")).toBeNull();
    expect(screen.queryByTestId("crossbar-searching")).toBeNull();
    await vi.advanceTimersByTimeAsync(280);
    expect(search).toHaveBeenCalledTimes(2);
    expect(screen.getByTestId("crossbar-searching")).toBeTruthy();
  });
});

describe("selection identity across async rows", () => {
  it("keeps Enter on the escalate row when hits insert above it", async () => {
    const onEscalate = vi.fn();
    const onNavigateHit = vi.fn();
    const resolvers: Array<(value: unknown) => void> = [];
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({
      search: vi.fn(() => new Promise((resolve) => resolvers.push(resolve))),
    }));

    render(() => (
      <Crossbar
        open
        originProjectId={null}
        contributionActions={{ phase: "ready", commands: [] }}
        onClose={vi.fn()}
        onEscalate={onEscalate}
        onNavigateHit={onNavigateHit}
      />
    ));
    fireEvent.input(screen.getByTestId("crossbar-input"), {
      target: { value: "needle" },
    });
    await waitFor(() => expect(resolvers).toHaveLength(1));
    invokeCommand("list.down");
    resolvers[0]?.({
      hits: [{
        hit_id: "hit-1", hit_kind: "web", source: "tool",
        project_id: "p", title: "Landed hit",
      }],
    });
    await screen.findByText("Landed hit");
    invokeCommand("list.confirm");
    await waitFor(() => expect(onEscalate).toHaveBeenCalledOnce());
    expect(onNavigateHit).not.toHaveBeenCalled();
  });

  it("Everything sections hits by group; See all opens depth in that group", async () => {
    const onClose = vi.fn();
    const onEscalate = vi.fn();
    const fileHits = Array.from({ length: 6 }, (_, i) => ({
      hit_id: `f${i}`, hit_kind: "file", source: "code",
      project_id: "p", path: `docs/needle-${i}.md`, title: `needle-${i}.md`,
    }));
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({
      search: vi.fn().mockResolvedValue({
        hits: [
          ...fileHits,
          {
            hit_id: "c0", hit_kind: "code", source: "code",
            project_id: "p", path: "src/a.ts", line: 3, title: "const needle = 1",
          },
        ],
      }),
    }));

    render(() => (
      <Crossbar
        open
        originProjectId={null}
        contributionActions={{ phase: "ready", commands: [] }}
        onClose={onClose}
        onEscalate={onEscalate}
        onNavigateHit={vi.fn()}
      />
    ));
    fireEvent.input(screen.getByTestId("crossbar-input"), {
      target: { value: "needle" },
    });
    await screen.findByText("const needle = 1");

    expect(screen.getByTestId("crossbar-section-section-hits-files").textContent).toContain("Files");
    expect(screen.getByTestId("crossbar-section-section-hits-code").textContent).toContain("Code");
    expect(
      screen.getAllByTestId("crossbar-hit").filter((el) => el.dataset.hitKind === "file"),
    ).toHaveLength(CROSSBAR_GROUP_HIT_CAP);
    expect(screen.queryByTestId("crossbar-see-all-code")).toBeNull();

    fireEvent.click(screen.getByTestId("crossbar-see-all-files"));
    expect(onClose).toHaveBeenCalledOnce();
    await waitFor(() => {
      expect(onEscalate).toHaveBeenCalledWith({
        query: "needle",
        originProjectId: null,
        mode: "files",
      });
    });
  });

  it("distinguishes unavailable symbol lookup from genuine empty file without exposing raw errors", async () => {
    const { openFilesBuffer, resetProjectFilesForTests } = await import("../../files/documents/project-files-buffer-lifecycle.ts");
    const { applyFilesBufferLoad } = await import("../../files/documents/project-files-buffer-io.ts");
    const { resetSourceSymbolsCacheForTests } = await import("../../files/source/source-symbols-cache.ts");
    const rawDetail = "internal-sql-token-leak-500";
    const list = vi.fn()
      .mockRejectedValueOnce(new Error(rawDetail))
      .mockResolvedValueOnce({ sha256: "sha-ui-empty", symbols: [], truncated: false });
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({ listProjectSourceSymbols: list }));

    const openFile = (pid: string, path: string, sha256: string) => {
      const key = openFilesBuffer(pid, { rootId: "r1", rootLabel: "Repo", path, intent: "permanent" });
      applyFilesBufferLoad(pid, key, {
        file_id: `f-${pid}`, version_id: "", workspace_id: "ws", workspace_kind: "project",
        path, content: "const x = 1;\n", sha256, encoding: "utf-8", writable: true,
        over_limit: false, binary: false, size_bytes: 13,
      });
    };

    try {
      openFile("proj-ui-fail", "src/fail.ts", "sha-ui-fail");
      openFile("proj-ui-empty", "src/empty.ts", "sha-ui-empty");

      const [pid, setPid] = createSignal<string | null>("proj-ui-fail");
      render(() => (
        <Crossbar
          open
          seed="@"
          originProjectId={pid()}
          contributionActions={{ phase: "ready", commands: [] }}
          onClose={vi.fn()}
          onEscalate={vi.fn()}
          onNavigateHit={vi.fn()}
        />
      ));

      await waitFor(() => {
        expect(screen.getByTestId("crossbar-hit-status").dataset.symbolStatus).toBe("unavailable");
      });
      const unavailableText = screen.getByTestId("crossbar-hit-status").textContent ?? "";
      expect(unavailableText).not.toContain(rawDetail);

      setPid("proj-ui-empty");
      await waitFor(() => {
        expect(screen.getByTestId("crossbar-hit-status").dataset.symbolStatus).toBe("ready");
      });
      const emptyText = screen.getByTestId("crossbar-hit-status").textContent ?? "";
      expect(emptyText).not.toBe(unavailableText);
    } finally {
      resetProjectFilesForTests();
      resetSourceSymbolsCacheForTests();
    }
  });

  it("distinguishes stale file revision and unmatched symbol filter from a file with no symbols", async () => {
    const { openFilesBuffer, resetProjectFilesForTests } = await import("../../files/documents/project-files-buffer-lifecycle.ts");
    const { applyFilesBufferLoad } = await import("../../files/documents/project-files-buffer-io.ts");
    const { resetSourceSymbolsCacheForTests } = await import("../../files/source/source-symbols-cache.ts");
    resetProjectFilesForTests();
    resetSourceSymbolsCacheForTests();

    const list = vi.fn()
      .mockResolvedValueOnce({ sha256: "sha-disk-changed", symbols: [{ name: "fn", kind: "function", line: 1 }], truncated: false })
      .mockResolvedValueOnce({ sha256: "sha-populated", symbols: [{ name: "alphaFn", kind: "function", line: 4 }], truncated: false });
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({ listProjectSourceSymbols: list }));

    const openFile = (pid: string, path: string, sha256: string) => {
      const key = openFilesBuffer(pid, { rootId: "r1", rootLabel: "Repo", path, intent: "permanent" });
      applyFilesBufferLoad(pid, key, {
        file_id: `f-${pid}`, version_id: "", workspace_id: "ws", workspace_kind: "project",
        path, content: "export function alphaFn() {}\n", sha256, encoding: "utf-8", writable: true,
        over_limit: false, binary: false, size_bytes: 29,
      });
    };

    try {
      openFile("proj-ui-stale", "src/stale.ts", "sha-buffer-old");
      openFile("proj-ui-filter", "src/filter.ts", "sha-populated");

      const [pid, setPid] = createSignal<string | null>("proj-ui-stale");
      render(() => (
        <Crossbar
          open
          seed="@"
          originProjectId={pid()}
          contributionActions={{ phase: "ready", commands: [] }}
          onClose={vi.fn()}
          onEscalate={vi.fn()}
          onNavigateHit={vi.fn()}
        />
      ));

      await waitFor(() => {
        expect(screen.getByTestId("crossbar-hit-status").dataset.symbolStatus).toBe("stale");
      });
      const staleText = screen.getByTestId("crossbar-hit-status").textContent ?? "";
      expect(staleText).not.toBe("No symbols in this file");

      setPid("proj-ui-filter");
      const input = screen.getByTestId("crossbar-input");
      fireEvent.input(input, { target: { value: "@zzzz-unmatched" } });
      await waitFor(() => {
        expect(screen.getByTestId("crossbar-hit-status").dataset.symbolStatus).toBe("ready");
      });
      const filterMissText = screen.getByTestId("crossbar-hit-status").textContent ?? "";
      expect(filterMissText).not.toBe("No symbols in this file");
      expect(filterMissText).not.toBe(staleText);
    } finally {
      resetProjectFilesForTests();
      resetSourceSymbolsCacheForTests();
    }
  });

  it("opens full search when pressing Enter on the full-search row after a failed search", async () => {
    const search = vi.fn()
      .mockResolvedValueOnce({
        hits: [
          {
            hit_id: "h-first",
            hit_kind: "code",
            source: "code",
            project_id: "proj-1",
            root_id: "r1",
            path: "src/first.ts",
            line: 1,
            title: "first.ts",
            context: "export const first = 1;",
          },
        ],
      })
      .mockRejectedValueOnce(new Error("search unavailable"));
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({ search }));

    const onClose = vi.fn();
    const onEscalate = vi.fn();
    const onNavigateHit = vi.fn();

    render(() => (
      <Crossbar
        open
        originProjectId="proj-1"
        contributionActions={{ phase: "ready", commands: [] }}
        onClose={onClose}
        onEscalate={onEscalate}
        onNavigateHit={onNavigateHit}
      />
    ));

    const input = screen.getByTestId("crossbar-input");
    fireEvent.input(input, { target: { value: "first" } });
    await waitFor(() => {
      expect(screen.getAllByTestId("crossbar-hit").length).toBeGreaterThan(0);
    });

    fireEvent.input(input, { target: { value: "broken" } });
    await waitFor(() => {
      expect(search).toHaveBeenCalledTimes(2);
      expect(screen.queryAllByTestId("crossbar-hit")).toHaveLength(0);
    });

    const escalateRow = screen.getByTestId("crossbar-escalate");
    expect(escalateRow.classList.contains("den-crossbar__row--active")).toBe(true);

    fireEvent.keyDown(input, { key: "Enter", code: "Enter" });
    flush();

    expect(onNavigateHit).not.toHaveBeenCalled();
    expect(onClose).toHaveBeenCalledOnce();
    expect(onEscalate).toHaveBeenCalledWith({
      query: "broken",
      originProjectId: "proj-1",
      mode: "everything",
    });
  });

  it("opens the active file with Enter when the content search failed", async () => {
    const search = vi.fn().mockRejectedValue(new Error("search unavailable"));
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({
      search,
      searchProjectSource: vi.fn(async () => ({
        state: "ready" as const, revision: 1, refreshing: false, coverage: [],
        matches: [{ root_id: "r", path: "src/Model.ts", highlights: [] }],
      })),
    }));
    vi.mocked(openSourceLocation).mockClear();
    render(() => <Crossbar open originProjectId="p1" contributionActions={{ phase: "ready", commands: [] }}
      onClose={vi.fn()} onEscalate={vi.fn()} onNavigateHit={vi.fn()} />);
    const input = screen.getByTestId("crossbar-input");
    fireEvent.input(input, { target: { value: "Model" } });
    await screen.findByText("Search could not finish. Try again.");
    const file = await screen.findByTestId("crossbar-inventory-file");
    expect(file.classList.contains("den-crossbar__row--active")).toBe(true);

    fireEvent.keyDown(input, { key: "Enter", code: "Enter" });

    await waitFor(() => expect(openSourceLocation).toHaveBeenCalledWith(expect.objectContaining({
      projectId: "p1", rootId: "r", path: "src/Model.ts",
    })));
  });
});
