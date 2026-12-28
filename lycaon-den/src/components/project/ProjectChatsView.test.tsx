import { createSignal, flush } from "solid-js";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { SessionSummary } from "../../api/types.ts";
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
});
