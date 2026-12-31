import { cleanup, fireEvent, render, screen } from "@solidjs/testing-library";
import { assertNamedControl } from "../../test/controls.ts";
import { afterEach, describe, expect, it, vi } from "vitest";
import { createSignal, flush } from "solid-js";
import { PRESENTATION_LOADING_GRACE_MS } from "../../ui/presentation.ts";
import type {
  EditorDocumentChange,
  SourceFileCommit,
  SourceFileVersion,
  SourceGitChange,
} from "../../api/types.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { FileVersionPicker } from "./FileVersionPicker.tsx";
import {
  fileVersionTitle,
  type FileVersionHistory,
  type FileVersionView,
} from "./file-version.ts";

function click(element: HTMLElement): void {
  fireEvent.click(element);
  flush();
}

function version(id: string, op: SourceFileVersion["op"] = "write"): SourceFileVersion {
  return {
    id,
    file_id: "file-a",
    workspace_kind: "project",
    operation_id: `operation-${id}`,
    effect_id: `effect-${id}`,
    root_id: "r1",
    path: "src/a.ts",
    state: "content",
    content_sha256: `sha-${id}`,
    size_bytes: 1,
    capture_state: "stored",
    op,
    origin: "agent",
    turn: 1,
    ordinal: 2,
    cause: "tool",
    capture_quality: "exact",
    landing: "working_file",
    created_at: "2026-08-23T10:00:00Z",
  };
}

/** An AI edit that landed in the editor while disk had moved under it. */
function heldVersion(id: string): SourceFileVersion {
  const held = version(id);
  return {
    ...held,
    op: undefined,
    effect_id: undefined,
    cause: "agent_edit_held",
    landing: "editor_document",
  };
}

function commit(overrides: Partial<SourceFileCommit> = {}): SourceFileCommit {
  return {
    commit: overrides.commit ?? "a1b2c3f4d5e6",
    subject: overrides.subject ?? "Tighten step bar copy",
    author_name: overrides.author_name ?? "Sam Okafor",
    authored_at: overrides.authored_at ?? "2026-08-22T10:00:00Z",
    committed_at: overrides.committed_at ?? "2026-08-22T10:00:00Z",
    source_path: overrides.source_path ?? "src/a.ts",
    blob_oid: overrides.blob_oid ?? "blob-oid-1",
    matches_version_id: overrides.matches_version_id,
    arrival_git_change_id: overrides.arrival_git_change_id,
  };
}

const checkout: SourceGitChange = {
  session_id: "", turn: 0, tool_call_id: "", tool_name: "",
  id: "t1",
  root_id: "r1",
  kind: "checkout",
  from_ref: "main",
  to_ref: "feature-x",
  ordinal: 4,
  observed_at: "2026-08-23T10:00:00Z",
};

function history(overrides: Partial<FileVersionHistory> = {}): FileVersionHistory {
  return {
    status: "ready",
    gitStatus: "ready",
    current: { state: "content", sha256: "current-sha" },
    versions: [],
    commits: [],
    arrivals: [],
    gitHistoryState: "available",
    trackedSince: null,
    nextVersionsCursor: null,
    nextGitCursor: null,
    loadingMore: false,
    ...overrides,
  };
}

function selected(): FileVersionView {
  return { versionId: "c2",
fileId: "file-a",
rootId: "r1",
path: "src/a.ts",
op: "write",
ts: "2026-08-23T10:00:00Z",
beforeAvailability: "available",
sha256: "abc",
sizeBytes: 8,
availability: "available", source: { kind: "text", before: "before\n", after: "changed\n" } };
}

function mount(props: Partial<Parameters<typeof FileVersionPicker>[0]> = {}) {
  const handlers = {
    selected: null,
    history: history(),
    onCurrent: vi.fn(),
    onSelect: vi.fn(),
    onSelectCommit: vi.fn(),
    onRestoreVersion: vi.fn(),
    onRestoreCommit: vi.fn(),
    restoreReason: () => null,
    onOpen: vi.fn(),
    onLoadMore: vi.fn(),
    ...props,
  } as Parameters<typeof FileVersionPicker>[0];
  render(() => <FileVersionPicker {...handlers} />);
  return handlers;
}

describe("FileVersionPicker", () => {
  afterEach(() => { cleanup(); vi.useRealTimers(); });

  it("places a busy turn's edits inline and shows five undo rows per page", async () => {
    const edited = { ...version("edited"), session_id: "turn-session" };
    const created = version("created", "create");
    const changes: EditorDocumentChange[] = Array.from({ length: 124 }, (_, index) => ({
      actor_kind: "agent", session_id: "turn-session", session_title: "Fix the game", turn: 1,
      revision: 124 - index, epoch: 1, operation_id: `edit-${index}`, person_id: "", client_id: "",
      reverted_by: "", created_at: edited.created_at,
    }));
    const client = stubClient({
      listEditorDocumentChanges: async (_project: string, _document: string, cursor?: string) => {
        const start = Number(cursor ?? 0);
        const end = start + 50;
        return { changes: changes.slice(start, end), next_cursor: end < changes.length ? String(end) : undefined };
      },
    });
    mount({
      history: history({ versions: [edited, created], commits: [commit()] }),
      documentHistory: { client, projectId: "project", documentId: "game", onApplied: vi.fn() },
    });
    click(screen.getByTestId("file-version-trigger"));
    await screen.findByText("50 edits from this turn");
    click(screen.getByRole("button", { name: "Load earlier document edits" }));
    await screen.findByText("100 edits from this turn");
    click(screen.getByRole("button", { name: "Load earlier document edits" }));
    const summary = await screen.findByText("124 edits from this turn");
    const details = summary.closest("details")!;
    const [editedRow, createdRow] = screen.getAllByTestId("file-version-title");
    const editedOption = editedRow!.closest<HTMLElement>('[role="menuitemradio"]')!;
    expect(editedOption.nextElementSibling).toBe(details);
    editedOption.focus();
    fireEvent.keyDown(editedOption, { key: "ArrowDown" });
    expect(document.activeElement).toBe(details.querySelector("summary"));
    expect(details.nextElementSibling).toBe(createdRow!.closest('[role="menuitemradio"]'));
    expect(screen.getByTestId("file-version-commit")).toBeTruthy();
    expect(screen.queryAllByRole("button", { name: /^Undo edit/ })).toHaveLength(0);

    details.open = true;
    fireEvent(details, new Event("toggle"));
    flush();
    expect(screen.getAllByRole("button", { name: /^Undo edit/ })).toHaveLength(5);
    expect(screen.getByText("Page 1 of 25")).toBeTruthy();
    click(screen.getByRole("button", { name: "Next" }));
    expect(screen.getAllByRole("button", { name: /^Undo edit/ })).toHaveLength(5);
    expect(screen.getByText("Page 2 of 25")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Undo edit 119" })).toBeTruthy();
    click(screen.getByRole("button", { name: "Previous" }));
    expect(screen.getByText("Page 1 of 25")).toBeTruthy();
  });

  it("marks an AI edit the working file never received", () => {
    mount({ history: history({ versions: [heldVersion("c9")] }) });
    click(screen.getByTestId("file-version-trigger"));

    expect(screen.getByTestId("file-version-meta").textContent).toBe("AI · Never saved to disk");
    expect(screen.getByText(fileVersionTitle(heldVersion("c9")))).toBeTruthy();
  });

  it("selects a retained version or the working file", () => {
    const older = version("c1", "create");
    const current = version("c2");
    const props = mount({
      selected: selected(),
      history: history({
        versions: [current, older],
        nextVersionsCursor: "versions-page-2",
      }),
    });

    click(screen.getByTestId("file-version-trigger"));
    expect(props.onOpen).toHaveBeenCalledOnce();
    expect(
      screen.getByRole("menuitemradio", { name: /Edited/ }).getAttribute(
        "aria-checked",
      ),
    ).toBe("true");
    click(screen.getByRole("menuitemradio", { name: /Created/ }));
    expect(props.onSelect).toHaveBeenCalledWith(older);

    click(screen.getByTestId("file-version-trigger"));
    click(screen.getByTestId("file-version-current"));
    expect(props.onCurrent).toHaveBeenCalledOnce();

    click(screen.getByTestId("file-version-trigger"));
    click(assertNamedControl(screen.getByTestId("file-version-load-earlier"), "button"));
    expect(props.onLoadMore).toHaveBeenCalledOnce();
  });

  it("describes Current as the deletion when no working file exists", () => {
    mount({ currentAbsent: true, history: history({ versions: [version("c3", "delete")] }) });
    click(screen.getByTestId("file-version-trigger"));

    const current = screen.getByTestId("file-version-current");
    expect(current.getAttribute("aria-checked")).toBe("true");
  });

  it("asks for a fresh history on every open, so recent versions appear", () => {
    const props = mount({ history: history({ versions: [version("v1")] }) });
    click(screen.getByTestId("file-version-trigger"));
    click(screen.getByTestId("file-version-trigger"));
    click(screen.getByTestId("file-version-trigger"));
    expect(props.onOpen).toHaveBeenCalledTimes(2);
  });

  it("titles a git-caused version by its movement and where it went", () => {
    const caused = version("v-git");
    caused.origin = "external";
    caused.actor_label = "Outside app";
    caused.git_change = checkout;
    mount({ history: history({ versions: [caused] }) });

    click(screen.getByTestId("file-version-trigger"));
    const row = screen.getByRole("menuitemradio", { name: /Git checkout/ });
    expect(row.textContent).toContain("Git checkout");
    expect(row.textContent).toContain("main → feature-x");
    expect(row.textContent).not.toContain("Outside app");
  });

  it("names a retained state that no effect produced, and its branch", () => {
    const baseline = version("v-base");
    delete baseline.op;
    delete baseline.origin;
    delete baseline.effect_id;
    delete baseline.operation_id;
    const worker = version("v-worker");
    worker.workspace_kind = "worker";

    mount({ history: history({ versions: [worker, baseline] }) });
    click(screen.getByTestId("file-version-trigger"));
    expect(screen.getByRole("menuitemradio", { name: /Earlier state/ }))
      .toBeTruthy();
    expect(screen.getByRole("menuitemradio", { name: /Worker branch/ }))
      .toBeTruthy();
  });

  it("carries both identities on a save whose bytes were committed", () => {
    const saved = version("v-saved");
    mount({
      history: history({
        versions: [saved],
        gitHistoryState: "available",
        commits: [commit({ matches_version_id: "v-saved" })],
      }),
    });
    click(screen.getByTestId("file-version-trigger"));

    const rows = screen.getAllByRole("menuitemradio");
    const versionRow = rows.find((row) => row.textContent?.includes("Edited"));
    expect(versionRow?.textContent).toContain("committed");
    expect(versionRow?.textContent).toContain("a1b2c3f");
    expect(versionRow?.textContent).toContain("Tighten step bar copy");
    expect(screen.queryByTestId("file-version-commit")).toBeNull();
  });

  it.each([
    "git_commit_restore",
    "version_restore",
  ])("labels %s provenance without claiming a new commit", (cause) => {
    const restored = version("v-restored");
    restored.cause = cause;
    restored.origin = "user";
    mount({
      history: history({
        versions: [restored],
        commits: [commit({ matches_version_id: "v-restored" })],
      }),
    });
    click(screen.getByTestId("file-version-trigger"));

    const row = screen.getByRole("menuitemradio", { name: /Restored/ });
    expect(row.textContent).not.toContain("committed");
    expect(row.textContent).toContain("a1b2c3f");
  });

  it("groups foreign commits under the movement that brought them", () => {
    const props = mount({
      history: history({
        gitHistoryState: "available",
        arrivals: [{ ...checkout, id: "t-pull", kind: "pull", to_ref: "main" }],
        commits: [
          commit({
            commit: "ffff1111",
            subject: "Fix parser edge case",
            arrival_git_change_id: "t-pull",
          }),
        ],
      }),
    });
    click(screen.getByTestId("file-version-trigger"));

    expect(screen.getByTestId("file-version-arrival").textContent)
      .toContain("Arrived with git pull");
    const row = screen.getByTestId("file-version-commit");
    expect(row.textContent).toContain("Committed");
    expect(row.textContent).toContain("Sam Okafor");
    expect(row.textContent).toContain("Fix parser edge case");

    click(row);
    expect(props.onSelectCommit).toHaveBeenCalledOnce();
  });

  it("marks where tracking began above history that only git holds", () => {
    mount({
      history: history({
        versions: [version("v1")],
        gitHistoryState: "available",
        trackedSince: "2026-08-26T19:24:00Z",
        commits: [commit({ commit: "8f21d0cabc", subject: "Extract rail pitch helper" })],
      }),
    });
    click(screen.getByTestId("file-version-trigger"));

    const boundary = screen.getByTestId("file-version-boundary");
    const commitRow = screen.getByTestId("file-version-commit");
    expect(
      boundary.compareDocumentPosition(commitRow) &
        Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
  });

  it("restores a listed row in one click, and hides the action when refused", () => {
    const props = mount({
      history: history({
        versions: [version("v1")],
        gitHistoryState: "available",
        commits: [commit({ commit: "cccc2222" })],
      }),
    });
    click(screen.getByTestId("file-version-trigger"));
    const actions = screen.getAllByTestId("file-version-restore-row");
    expect(actions).toHaveLength(2);
    click(actions[0]!);
    expect(props.onRestoreVersion).toHaveBeenCalledOnce();
    expect(props.onSelect).not.toHaveBeenCalled();

    cleanup();
    mount({
      history: history({ versions: [version("v1")] }),
      restoreReason: () => "Save or discard the current draft before restoring.",
    });
    click(screen.getByTestId("file-version-trigger"));
    expect(screen.queryByTestId("file-version-restore-row")).toBeNull();
  });

  it("shows retained versions before the Git history loader", () => {
    vi.useFakeTimers();
    const localVersion = {
      ...version("local-1"),
      created_at: "2026-08-23T09:00:00Z",
    };
    mount({
      history: history({
        gitStatus: "loading",
        versions: [localVersion],
      }),
    });
    click(screen.getByTestId("file-version-trigger"));
    expect(screen.getByText(fileVersionTitle(localVersion))).toBeTruthy();
    expect(screen.queryByRole("status")).toBeNull();
    vi.advanceTimersByTime(PRESENTATION_LOADING_GRACE_MS);
    flush();
    expect(screen.getByTestId("file-version-git-loading").textContent)
      .toBe("Loading Git history…");
    expect(screen.queryByTestId("file-version-empty")).toBeNull();
  });

  it("reports initial history loading and failure states", () => {
    vi.useFakeTimers();
    const { unmount } = render(() => (
      <FileVersionPicker
        selected={null}
        history={history({ status: "loading", current: null })}
        onCurrent={vi.fn()}
        onSelect={vi.fn()}
        onSelectCommit={vi.fn()}
        onRestoreVersion={vi.fn()}
        onRestoreCommit={vi.fn()}
        restoreReason={() => null}
        onOpen={vi.fn()}
        onLoadMore={vi.fn()}
      />
    ));
    click(screen.getByTestId("file-version-trigger"));
    expect(screen.queryByRole("status")).toBeNull();
    vi.advanceTimersByTime(PRESENTATION_LOADING_GRACE_MS - 1);
    flush();
    expect(screen.queryByRole("status")).toBeNull();
    vi.advanceTimersByTime(1);
    flush();
    expect(screen.getByRole("status").textContent).toContain("Loading");
    unmount();

    mount({
      history: history({
        status: "error",
        current: null,
      }),
    });
    click(screen.getByTestId("file-version-trigger"));
    expect(screen.queryByRole("alert")).toBeNull();
    expect(screen.queryByTestId("file-version-empty")).toBeNull();
  });

  it("keeps one waiting interval across history phases and resets it on close", () => {
    vi.useFakeTimers();
    const [value, setValue] = createSignal(history({ status: "loading", gitStatus: "loading" }));
    render(() => <FileVersionPicker selected={null} history={value()}
      onCurrent={vi.fn()} onSelect={vi.fn()} onSelectCommit={vi.fn()}
      onRestoreVersion={vi.fn()} onRestoreCommit={vi.fn()} restoreReason={() => null}
      onOpen={vi.fn()} onLoadMore={vi.fn()} />);
    click(screen.getByTestId("file-version-trigger"));
    vi.advanceTimersByTime(PRESENTATION_LOADING_GRACE_MS - 1);
    flush();
    expect(screen.queryByRole("status")).toBeNull();
    setValue(history({ gitStatus: "loading" }));
    vi.advanceTimersByTime(1);
    flush();
    expect(screen.getByTestId("file-version-git-loading")).toBeTruthy();
    click(screen.getByTestId("file-version-trigger"));
    click(screen.getByTestId("file-version-trigger"));
    expect(screen.queryByRole("status")).toBeNull();
    setValue(history());
    vi.advanceTimersByTime(PRESENTATION_LOADING_GRACE_MS);
    flush();
    expect(screen.queryByRole("status")).toBeNull();
    expect(screen.getByTestId("file-version-empty")).toBeTruthy();
  });

  it.each(["timed_out" as const, "failed" as const])("does not claim no history when the Git lane %s", (state) => {
    mount({ history: history({ gitHistoryState: state }) });

    click(screen.getByTestId("file-version-trigger"));

    expect(screen.queryByTestId("file-version-empty")).toBeNull();
  });

  it("still says no earlier versions once the lane has actually answered", () => {
    mount({ history: history({ gitHistoryState: "available" }) });

    click(screen.getByTestId("file-version-trigger"));

    expect(screen.getByTestId("file-version-empty")).toBeTruthy();
  });

  it("stays silent when there is no repository to ask", () => {
    mount({ history: history({ gitHistoryState: "no_repository" }) });

    click(screen.getByTestId("file-version-trigger"));

    expect(screen.getByTestId("file-version-empty")).toBeTruthy();
  });

  it("stops Enter and Space on the Restore button from selecting the version or commit row", () => {
    const onSelect = vi.fn();
    const onSelectCommit = vi.fn();
    const onRestoreVersion = vi.fn();
    const onRestoreCommit = vi.fn();
    const ver = version("v-1", "write");
    const cmt = {
      commit: "abc1234567",
      subject: "initial",
      authored_at: "2026-08-25T10:00:00Z",
      committed_at: "2026-08-25T10:00:00Z",
      source_path: "src/a.ts",
      blob_oid: "oid-1",
    };
    mount({
      history: history({ versions: [ver], commits: [cmt] }),
      onSelect,
      onSelectCommit,
      onRestoreVersion,
      onRestoreCommit,
      restoreReason: () => null,
    });
    click(screen.getByTestId("file-version-trigger"));
    const restoreButtons = screen.getAllByTestId("file-version-restore-row");
    expect(restoreButtons).toHaveLength(2);

    fireEvent.keyDown(restoreButtons[0]!, { key: "Enter" });
    fireEvent.keyDown(restoreButtons[0]!, { key: " " });
    fireEvent.keyDown(restoreButtons[1]!, { key: "Enter" });
    fireEvent.keyDown(restoreButtons[1]!, { key: " " });
    expect(onSelect).not.toHaveBeenCalled();
    expect(onSelectCommit).not.toHaveBeenCalled();

    click(restoreButtons[0]!);
    expect(onRestoreVersion).toHaveBeenCalledExactlyOnceWith(ver);
    click(screen.getByTestId("file-version-trigger"));
    click(screen.getAllByTestId("file-version-restore-row")[1]!);
    expect(onRestoreCommit).toHaveBeenCalledTimes(1);
  });
});
