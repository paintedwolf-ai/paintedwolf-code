import { createSignal, flush } from "solid-js";
import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { SessionSummary } from "../../api/types.ts";
import type { DeleteSessionCallOptions } from "../../chat/session/session-retirement.ts";
import { createAppStore } from "../../store/app-state.ts";
import { ConfirmDestructiveHost } from "../ConfirmDestructiveDialog.tsx";
import { ProjectChatsView } from "./ProjectChatsView.tsx";

const listProjectSessions = vi.fn();
const listProjectBackgroundProcesses = vi.fn();

vi.mock("../../platform/connection/app-connection.ts", async (importOriginal) => {
  const actual =
    await importOriginal<typeof import("../../platform/connection/app-connection.ts")>();
  return {
    ...actual,
    getLycaonClient: () => ({
      listProjectSessions,
      listProjectBackgroundProcesses,
    }),
  };
});

function chat(overrides: Partial<SessionSummary> = {}): SessionSummary {
  return {
    id: "chat-1",
    project_id: "proj-1",
    title: "Release notes",
    message_count: 4,
    created_at: "2026-10-01T12:00:00Z",
    activity_at: "2026-10-02T12:00:00Z",
    pin_rank: 0,
    ...overrides,
  } as SessionSummary;
}

function renderView(onOpenSession = vi.fn()) {
  listProjectSessions.mockResolvedValue({ sessions: [chat()], total: 1 });
  render(() => (
    <ProjectChatsView
      projectId="proj-1"
      appStore={createAppStore()}
      attention={new Map([["chat-1", { class: "running" }]]) as never}
      onOpenSession={onOpenSession}
      onSetArchived={vi.fn(async () => true)}
      onSetPinned={vi.fn(async () => true)}
      onDeleteSession={vi.fn(async () => true)}
    />
  ));
  return onOpenSession;
}

afterEach(() => {
  cleanup();
  listProjectSessions.mockReset();
  listProjectBackgroundProcesses.mockReset();
  document.querySelector(".den-dialog-backdrop")?.remove();
});

describe("project chats rows", () => {
  it("lays the row out on a wrapper inside its list item", async () => {
    renderView();
    const item = await screen.findByTestId("chat-list-row-chat-1");
    expect(item.tagName).toBe("LI");
    expect(item.firstElementChild?.classList.contains("chat-list-row")).toBe(true);
    expect(screen.getByText("Release notes")).toBeTruthy();
    expect(item.querySelector('[data-testid="chat-list-pin"]')).toBeTruthy();
    expect(item.querySelector('[data-attention-class="running"]')).toBeTruthy();
    expect(item.querySelector(".chat-list-row__count")?.textContent).toBe("4");
  });

  it("opens, selects and offers actions for a chat", async () => {
    const onOpenSession = renderView();
    fireEvent.click(await screen.findByTestId("chat-list-open-chat-1"));
    expect(onOpenSession).toHaveBeenCalledWith("chat-1");

    const select = screen.getByTestId("chat-list-select-chat-1") as HTMLInputElement;
    fireEvent.click(select);
    flush();
    expect(screen.getByTestId("chat-list-row-chat-1").firstElementChild?.classList.contains("chat-list-row--selected")).toBe(true);

    const menu = screen.getByTestId("chat-list-menu-chat-1");
    fireEvent.click(menu);
    flush();
    expect(menu.getAttribute("aria-expanded")).toBe("true");
  });

  it("shows the running background command indicator on active and archived chat rows", async () => {
    listProjectSessions.mockImplementation(async (_projectId: string, opts?: { archived?: boolean }) => ({
      sessions: [
        chat({
          id: opts?.archived ? "chat-archived" : "chat-active",
          title: opts?.archived ? "Archived server" : "Active server",
          archived_at: opts?.archived ? "2026-10-03T12:00:00Z" : undefined,
          background_running: 2,
        }),
      ],
      total: 1,
    }));
    render(() => (
      <ProjectChatsView
        projectId="proj-1"
        appStore={createAppStore()}
        onOpenSession={vi.fn()}
        onSetArchived={vi.fn(async () => true)}
        onSetPinned={vi.fn(async () => true)}
        onDeleteSession={vi.fn(async () => true)}
      />
    ));
    const activeIndicator = await screen.findByTestId("chat-list-background-running-chat-active");
    expect(activeIndicator.getAttribute("data-tip")).toBe("2 background commands running");

    fireEvent.click(screen.getByTestId("project-chats-set-archived"));
    const archivedIndicator = await screen.findByTestId("chat-list-background-running-chat-archived");
    expect(archivedIndicator.getAttribute("data-tip")).toBe("2 background commands running");
  });

  it("isolates context-menu delete from checkbox selection and invalidates confirmation across an A->B->A project switch", async () => {
    const rows = [
      chat({ id: "s-selected", title: "Selected Chat", background_running: 1 }),
      chat({ id: "s-context", title: "Context Menu Chat", background_running: 1 }),
    ];
    listProjectSessions.mockResolvedValue({ sessions: rows, total: 2 });
    listProjectBackgroundProcesses.mockRejectedValue(new Error("background query unavailable"));
    const onDeleteSession = vi.fn(async (_row: SessionSummary) => true);
    const [projectId, setProjectId] = createSignal("proj-a");

    const { unmount } = render(() => (
      <>
        <ConfirmDestructiveHost />
        <ProjectChatsView
          projectId={projectId()}
          appStore={createAppStore()}
          onOpenSession={vi.fn()}
          onOpenRunning={vi.fn()}
          onSetArchived={vi.fn(async () => true)}
          onSetPinned={vi.fn(async () => true)}
          onDeleteSession={onDeleteSession}
        />
      </>
    ));

    await screen.findByTestId("chat-list-row-s-selected");
    fireEvent.click(screen.getByTestId("chat-list-select-s-selected"));
    flush();

    // Open context menu delete on distinct row s-context.
    fireEvent.click(screen.getByTestId("chat-list-menu-s-context"));
    flush();
    fireEvent.click(await screen.findByTestId("chat-list-menu-delete"));

    const dialog = await waitFor(() => screen.getByTestId("confirm-destructive-dialog"));
    expect(dialog.textContent).toContain("Could not verify whether background commands are running");
    expect(screen.getByTestId("confirm-destructive-ok").textContent).toBe("Delete anyway");

    // Switch project A -> B -> A while the confirmation dialog is open; confirmation must be invalidated.
    setProjectId("proj-b");
    flush();
    setProjectId("proj-a");
    flush();

    fireEvent.click(screen.getByTestId("confirm-destructive-ok"));
    await Promise.resolve();
    await Promise.resolve();
    expect(onDeleteSession).not.toHaveBeenCalled();

    // Fresh delete on s-context without project switch deletes only s-context (never s-selected).
    fireEvent.click(await screen.findByTestId("chat-list-menu-s-context"));
    flush();
    fireEvent.click(await screen.findByTestId("chat-list-menu-delete"));
    await waitFor(() => screen.getByTestId("confirm-destructive-dialog"));
    fireEvent.click(screen.getByTestId("confirm-destructive-ok"));
    await waitFor(() => expect(onDeleteSession).toHaveBeenCalledTimes(1));
    expect(onDeleteSession.mock.calls[0]?.[0]?.id).toBe("s-context");
    unmount();
  });

  it("halts batch delete on background change, preserves already-deleted deselection, and re-prompts remaining chats", async () => {
    const rows = [
      chat({ id: "chat-a", title: "Chat A" }),
      chat({ id: "chat-b", title: "Chat B" }),
    ];
    let liveProcesses: Array<{
      process_id: string;
      session_id: string;
      session_title: string;
      command: string;
      running: boolean;
    }> = [];
    listProjectSessions.mockResolvedValue({ sessions: rows, total: 2 });
    listProjectBackgroundProcesses.mockImplementation(async () => ({
      processes: liveProcesses,
    }));

    const deleteCalls: Array<{
      id: string;
      admission: DeleteSessionCallOptions["admission"];
    }> = [];
    let failBOnce = true;
    const onDeleteSession = vi.fn(
      async (row: SessionSummary, opts?: DeleteSessionCallOptions) => {
        deleteCalls.push({ id: row.id, admission: opts?.admission });
        if (row.id === "chat-b" && failBOnce) {
          failBOnce = false;
          liveProcesses = [
            {
              process_id: "p2",
              session_id: "chat-b",
              session_title: "Chat B",
              command: "npm run dev",
              running: true,
            },
          ];
          opts?.onBackgroundChanged?.();
          return false;
        }
        return true;
      },
    );

    const { unmount } = render(() => (
      <>
        <ConfirmDestructiveHost />
        <ProjectChatsView
          projectId="proj-1"
          appStore={createAppStore()}
          onOpenSession={vi.fn()}
          onSetArchived={vi.fn(async () => true)}
          onSetPinned={vi.fn(async () => true)}
          onDeleteSession={onDeleteSession}
        />
      </>
    ));

    await screen.findByTestId("chat-list-row-chat-a");
    fireEvent.click(screen.getByTestId("chat-list-select-chat-a"));
    flush();
    fireEvent.click(screen.getByTestId("chat-list-select-chat-b"));
    flush();

    fireEvent.click(screen.getByTestId("project-chats-bulk-delete"));
    await waitFor(() => screen.getByTestId("confirm-destructive-dialog"));
    fireEvent.click(screen.getByTestId("confirm-destructive-ok"));

    // chat-a deletes with reviewed/empty, chat-b hits background change -> re-prompts for chat-b only with p2.
    await waitFor(() => {
      const dialog = screen.getByTestId("confirm-destructive-dialog");
      expect(dialog.textContent).toContain("npm run dev");
    });
    expect(deleteCalls).toEqual([
      {
        id: "chat-a",
        admission: {
          backgroundAdmission: "reviewed",
          expectedBackgroundProcesses: [],
        },
      },
      {
        id: "chat-b",
        admission: {
          backgroundAdmission: "reviewed",
          expectedBackgroundProcesses: [],
        },
      },
    ]);
    // chat-a was deselected after deletion while chat-b stays selected for retry.
    expect((screen.getByTestId("chat-list-select-chat-a") as HTMLInputElement).checked).toBe(false);
    expect((screen.getByTestId("chat-list-select-chat-b") as HTMLInputElement).checked).toBe(true);

    // Confirming the re-prompt deletes chat-b with expectedBackgroundProcesses=["p2"] without re-deleting chat-a.
    fireEvent.click(screen.getByTestId("confirm-destructive-ok"));
    await waitFor(() => expect(deleteCalls).toHaveLength(3));
    expect(deleteCalls[2]).toEqual({
      id: "chat-b",
      admission: {
        backgroundAdmission: "reviewed",
        expectedBackgroundProcesses: ["p2"],
      },
    });
    unmount();
  });

  it("archives and deletes exactly the chats selected on two pages", async () => {
    const pages = {
      first: [chat({ id: "chat-a", title: "Chat A" }), chat({ id: "chat-b", title: "Chat B" })],
      second: [chat({ id: "chat-c", title: "Chat C" }), chat({ id: "chat-d", title: "Chat D" })],
    };
    listProjectSessions.mockImplementation(async (_projectId: string, opts?: { cursor?: string }) =>
      opts?.cursor
        ? { sessions: pages.second, total: 30 }
        : { sessions: pages.first, total: 30, next_cursor: "page-2" });
    listProjectBackgroundProcesses.mockResolvedValue({ processes: [] });
    // A refused archive keeps the selection for the delete.
    const onSetArchived = vi.fn(async (_row: SessionSummary, _archived: boolean) => false);
    const onDeleteSession = vi.fn(async (_row: SessionSummary, _opts?: DeleteSessionCallOptions) => true);
    render(() => (
      <>
        <ConfirmDestructiveHost />
        <ProjectChatsView
          projectId="proj-1"
          appStore={createAppStore()}
          onOpenSession={vi.fn()}
          onSetArchived={onSetArchived}
          onSetPinned={vi.fn(async () => true)}
          onDeleteSession={onDeleteSession}
        />
      </>
    ));
    fireEvent.click(await screen.findByTestId("chat-list-select-chat-a"));
    flush();
    fireEvent.click(screen.getByTestId("project-chats-pager-next"));
    fireEvent.click(await screen.findByTestId("chat-list-select-chat-d"));
    flush();

    fireEvent.click(screen.getByTestId("project-chats-bulk-archive"));
    await waitFor(() => expect(onSetArchived.mock.calls.map(([row]) => row.id)).toEqual(["chat-a", "chat-d"]));

    fireEvent.click(screen.getByTestId("project-chats-bulk-delete"));
    const dialog = await screen.findByTestId("confirm-destructive-dialog");
    expect(dialog.textContent).toContain("2");
    fireEvent.click(screen.getByTestId("confirm-destructive-ok"));
    await waitFor(() => expect(onDeleteSession.mock.calls.map(([row]) => row.id)).toEqual(["chat-a", "chat-d"]));
  });

  it("routes active and archived context-menu actions exclusively to their own callbacks", async () => {
    let archivedRows: SessionSummary[] = [
      chat({
        id: "chat-arch-1",
        title: "Archived One",
        pin_rank: undefined,
        archived_at: "2026-10-03T12:00:00Z",
      }),
      chat({
        id: "chat-arch-2",
        title: "Archived Two",
        pin_rank: undefined,
        archived_at: "2026-10-03T13:00:00Z",
      }),
    ];
    listProjectSessions.mockImplementation(
      async (_projectId: string, opts?: { archived?: boolean }) => ({
        sessions: opts?.archived
          ? archivedRows
          : [
              chat({
                id: "chat-act",
                title: "Active Chat",
                pin_rank: undefined,
              }),
            ],
        total: opts?.archived ? archivedRows.length : 1,
      }),
    );
    listProjectBackgroundProcesses.mockResolvedValue({ processes: [] });

    const onOpenSession = vi.fn((_sessionId: string) => {});
    const onSetArchived = vi.fn(async (_row: SessionSummary, _archived: boolean) => true);
    const onSetPinned = vi.fn(async (_row: SessionSummary, _pinned: boolean) => true);
    const onDeleteSession = vi.fn(async (row: SessionSummary) => {
      archivedRows = archivedRows.filter((item) => item.id !== row.id);
      return true;
    });
    const resetCallbacks = () => {
      onOpenSession.mockClear();
      onSetArchived.mockClear();
      onSetPinned.mockClear();
      onDeleteSession.mockClear();
    };

    const { unmount } = render(() => (
      <>
        <ConfirmDestructiveHost />
        <ProjectChatsView
          projectId="proj-1"
          appStore={createAppStore()}
          onOpenSession={onOpenSession}
          onSetArchived={onSetArchived}
          onSetPinned={onSetPinned}
          onDeleteSession={onDeleteSession}
        />
      </>
    ));

    // Active tab: open, pin, archive, delete each reach only their own callback.
    await screen.findByTestId("chat-list-row-chat-act");

    fireEvent.click(screen.getByTestId("chat-list-menu-chat-act"));
    flush();
    fireEvent.click(await screen.findByTestId("chat-list-menu-open"));
    expect(onOpenSession).toHaveBeenCalledTimes(1);
    expect(onOpenSession).toHaveBeenCalledWith("chat-act");
    expect(onSetPinned).not.toHaveBeenCalled();
    expect(onSetArchived).not.toHaveBeenCalled();
    expect(onDeleteSession).not.toHaveBeenCalled();
    resetCallbacks();

    fireEvent.click(screen.getByTestId("chat-list-menu-chat-act"));
    flush();
    fireEvent.click(await screen.findByTestId("chat-list-menu-pin"));
    await waitFor(() => expect(onSetPinned).toHaveBeenCalledTimes(1));
    expect(onSetPinned.mock.calls[0]?.[0]?.id).toBe("chat-act");
    expect(onSetPinned.mock.calls[0]?.[1]).toBe(true);
    expect(onOpenSession).not.toHaveBeenCalled();
    expect(onSetArchived).not.toHaveBeenCalled();
    expect(onDeleteSession).not.toHaveBeenCalled();
    resetCallbacks();

    fireEvent.click(screen.getByTestId("chat-list-menu-chat-act"));
    flush();
    fireEvent.click(await screen.findByTestId("chat-list-menu-archive"));
    await waitFor(() => expect(onSetArchived).toHaveBeenCalledTimes(1));
    expect(onSetArchived.mock.calls[0]?.[0]?.id).toBe("chat-act");
    expect(onSetArchived.mock.calls[0]?.[1]).toBe(true);
    expect(onOpenSession).not.toHaveBeenCalled();
    expect(onSetPinned).not.toHaveBeenCalled();
    expect(onDeleteSession).not.toHaveBeenCalled();
    resetCallbacks();

    fireEvent.click(screen.getByTestId("chat-list-menu-chat-act"));
    flush();
    fireEvent.click(await screen.findByTestId("chat-list-menu-delete"));
    await waitFor(() => screen.getByTestId("confirm-destructive-dialog"));
    fireEvent.click(screen.getByTestId("confirm-destructive-ok"));
    await waitFor(() => expect(onDeleteSession).toHaveBeenCalledTimes(1));
    expect(onDeleteSession.mock.calls[0]?.[0]?.id).toBe("chat-act");
    expect(onOpenSession).not.toHaveBeenCalled();
    expect(onSetPinned).not.toHaveBeenCalled();
    expect(onSetArchived).not.toHaveBeenCalled();
    resetCallbacks();

    // Archived tab: pin is absent; open, unarchive, delete reach only their own callback,
    // and deleting one archived chat leaves the other archived chat intact.
    fireEvent.click(screen.getByTestId("project-chats-set-archived"));
    await screen.findByTestId("chat-list-row-chat-arch-1");
    expect(screen.getByTestId("chat-list-row-chat-arch-2")).toBeTruthy();

    fireEvent.click(screen.getByTestId("chat-list-menu-chat-arch-1"));
    flush();
    expect(screen.queryByTestId("chat-list-menu-pin")).toBeNull();
    fireEvent.click(await screen.findByTestId("chat-list-menu-open"));
    expect(onOpenSession).toHaveBeenCalledTimes(1);
    expect(onOpenSession).toHaveBeenCalledWith("chat-arch-1");
    expect(onSetPinned).not.toHaveBeenCalled();
    expect(onSetArchived).not.toHaveBeenCalled();
    expect(onDeleteSession).not.toHaveBeenCalled();
    resetCallbacks();

    fireEvent.click(screen.getByTestId("chat-list-menu-chat-arch-1"));
    flush();
    fireEvent.click(await screen.findByTestId("chat-list-menu-unarchive"));
    await waitFor(() => expect(onSetArchived).toHaveBeenCalledTimes(1));
    expect(onSetArchived.mock.calls[0]?.[0]?.id).toBe("chat-arch-1");
    expect(onSetArchived.mock.calls[0]?.[1]).toBe(false);
    expect(onOpenSession).not.toHaveBeenCalled();
    expect(onSetPinned).not.toHaveBeenCalled();
    expect(onDeleteSession).not.toHaveBeenCalled();
    resetCallbacks();

    fireEvent.click(screen.getByTestId("chat-list-menu-chat-arch-1"));
    flush();
    fireEvent.click(await screen.findByTestId("chat-list-menu-delete"));
    await waitFor(() => screen.getByTestId("confirm-destructive-dialog"));
    fireEvent.click(screen.getByTestId("confirm-destructive-ok"));
    await waitFor(() => expect(onDeleteSession).toHaveBeenCalledTimes(1));
    expect(onDeleteSession.mock.calls[0]?.[0]?.id).toBe("chat-arch-1");
    expect(onOpenSession).not.toHaveBeenCalled();
    expect(onSetPinned).not.toHaveBeenCalled();
    expect(onSetArchived).not.toHaveBeenCalled();
    await waitFor(() =>
      expect(screen.queryByTestId("chat-list-row-chat-arch-1")).toBeNull(),
    );
    expect(screen.getByTestId("chat-list-row-chat-arch-2")).toBeTruthy();
    unmount();
  });

  it("targets the selected second row for archive and pin lifecycle actions without hitting siblings", async () => {
    const onSetArchived = vi.fn(async () => true);
    const onSetPinned = vi.fn(async () => true);
    listProjectSessions.mockResolvedValue({
      sessions: [
        chat({ id: "chat-1", title: "First chat", pin_rank: undefined }),
        chat({ id: "chat-2", title: "Second chat", pin_rank: undefined }),
      ],
      total: 2,
    });
    render(() => (
      <ProjectChatsView
        projectId="proj-1"
        appStore={createAppStore()}
        onOpenSession={vi.fn()}
        onSetArchived={onSetArchived}
        onSetPinned={onSetPinned}
        onDeleteSession={vi.fn(async () => true)}
      />
    ));

    await screen.findByTestId("chat-list-row-chat-2");

    fireEvent.click(screen.getByTestId("chat-list-menu-chat-2"));
    flush();
    fireEvent.click(screen.getByTestId("chat-list-menu-archive"));
    expect(onSetArchived).toHaveBeenCalledExactlyOnceWith(
      expect.objectContaining({ id: "chat-2" }),
      true,
    );

    fireEvent.click(screen.getByTestId("chat-list-menu-chat-2"));
    flush();
    fireEvent.click(screen.getByTestId("chat-list-menu-pin"));
    expect(onSetPinned).toHaveBeenCalledExactlyOnceWith(
      expect.objectContaining({ id: "chat-2" }),
      true,
    );
  });
});
