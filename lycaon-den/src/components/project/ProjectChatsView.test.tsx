import { flush } from "solid-js";
import { fireEvent, render, screen } from "@solidjs/testing-library";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { SessionSummary } from "../../api/types.ts";
import { createAppStore } from "../../store/app-state.ts";
import { ProjectChatsView } from "./ProjectChatsView.tsx";

const listProjectSessions = vi.fn();

vi.mock("../../platform/connection/app-connection.ts", async (importOriginal) => {
  const actual =
    await importOriginal<typeof import("../../platform/connection/app-connection.ts")>();
  return { ...actual, getLycaonClient: () => ({ listProjectSessions }) };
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

afterEach(() => listProjectSessions.mockReset());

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

  it("targets the selected second row for archive and pin lifecycle actions without hitting siblings or missing sessions", async () => {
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
    expect(screen.queryByTestId("chat-list-row-chat-missing")).toBeNull();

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
