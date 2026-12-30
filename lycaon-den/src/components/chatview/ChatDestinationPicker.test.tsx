import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { beforeEach, describe, expect, it, vi } from "vitest";
import {
  chooseChatDestination,
  resetChatDestinationForTests,
  registerChatDestinationOpenSink,
} from "../../chat/composer/chat-destination.ts";
import { ChatDestinationPicker } from "./ChatDestinationPicker.tsx";

const listProjects = vi.hoisted(() => vi.fn());
const listProjectSessions = vi.hoisted(() => vi.fn());
const createSessionForProject = vi.hoisted(() => vi.fn());
const recordCreatedSessionInRecents = vi.hoisted(() => vi.fn());
const refreshProjectSessions = vi.hoisted(() => vi.fn());

vi.mock("../../platform/connection/app-connection.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../platform/connection/app-connection.ts")>()),
  getLycaonClient: () => ({ listProjects, listProjectSessions }),
}));

vi.mock("../../chat/session/session-lifecycle.ts", () => ({
  createSessionForProject,
  recordCreatedSessionInRecents,
}));

const pickerProps = {
  recents: {} as never,
  projectSessions: { refresh: refreshProjectSessions } as never,
};

beforeEach(() => {
  vi.clearAllMocks();
  resetChatDestinationForTests();
  recordCreatedSessionInRecents.mockResolvedValue(undefined);
  refreshProjectSessions.mockResolvedValue(undefined);
  listProjects.mockResolvedValue([
    { id: "project-1", name: "Painted Wolf", roots: [] },
  ]);
  listProjectSessions.mockResolvedValue({
    sessions: [
      {
        id: "session-1",
        project_id: "project-1",
        title: "Visible chat",
        message_count: 4,
      },
      {
        id: "session-2",
        project_id: "project-1",
        title: "Destination chat",
        message_count: 8,
      },
    ],
  });
});

describe("ChatDestinationPicker", () => {
  it.each([0, 1, 2])("labels a destination with %i messages correctly", async (count) => {
    listProjectSessions.mockResolvedValue({ sessions: [{
      id: "session-1", project_id: "project-1", title: "Destination chat", message_count: count,
    }] });
    render(() => <ChatDestinationPicker {...pickerProps} />);
    const chosen = chooseChatDestination({ projectId: "project-1" });
    await screen.findByTestId("chat-destination-row");
    fireEvent.click(screen.getByText("Destination chat"));
    await expect(chosen).resolves.toEqual({ projectId: "project-1", sessionId: "session-1" });
  });

  it("highlights the visible chat but returns the exact row chosen", async () => {
    render(() => <ChatDestinationPicker {...pickerProps} />);
    const chosen = chooseChatDestination({
      projectId: "project-1",
      suggested: { projectId: "project-1", sessionId: "session-1" },
    });

    expect(await screen.findByText("Current chat · 4 messages")).toBeTruthy();
    fireEvent.click(await screen.findByText("Destination chat"));

    await expect(chosen).resolves.toEqual({
      projectId: "project-1",
      sessionId: "session-2",
    });
    expect(screen.queryByTestId("chat-destination-picker")).toBeNull();
  });

  it("opens a newly created chat before returning it as the attachment destination", async () => {
    let finishOpening!: () => void;
    const opening = new Promise<void>((resolve) => { finishOpening = resolve; });
    const open = vi.fn(() => opening);
    const unregister = registerChatDestinationOpenSink(open);
    createSessionForProject.mockResolvedValue({
      mode: "agent" as const,
      started: false,
      root_session_id: "session-new",
      id: "session-new",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "project-1",
      posture: "build",
      status: "preparing",
      created_at: "2025-01-01T00:00:00Z",
      activity_at: "2025-01-01T00:00:00Z",
      updated_at: "2025-01-01T00:00:00Z",
    });
    render(() => <ChatDestinationPicker {...pickerProps} />);
    const chosen = chooseChatDestination({ projectId: "project-1" });

    fireEvent.click(await screen.findByTestId("chat-destination-new"));

    await waitFor(() => expect(open).toHaveBeenCalledWith({
      projectId: "project-1", sessionId: "session-new",
    }));
    expect(screen.queryByTestId("chat-destination-picker")).not.toBeNull();
    finishOpening();

    await expect(chosen).resolves.toEqual(
      expect.objectContaining({
        projectId: "project-1",
        sessionId: "session-new",
      }),
    );
    expect(createSessionForProject).toHaveBeenCalledWith(
      expect.anything(),
      "project-1",
    );
    expect(recordCreatedSessionInRecents).toHaveBeenCalledWith(
      pickerProps.recents,
      expect.objectContaining({
        projectId: "project-1",
        sessionId: "session-new",
      }),
    );
    expect(refreshProjectSessions).toHaveBeenCalledTimes(1);
    unregister();
  });

  it("cancels a pending destination when its host unmounts", async () => {
    const rendered = render(() => <ChatDestinationPicker {...pickerProps} />);
    const chosen = chooseChatDestination({ projectId: "project-1" });

    rendered.unmount();

    await expect(chosen).resolves.toBeNull();
  });

  it("stays interactive across select -> reopen -> Cancel, cancel -> reopen -> select, and Escape -> reopen in one mounted app", async () => {
    const appRoot = document.createElement("div");
    appRoot.id = "root";
    document.body.append(appRoot);

    try {
      const view = render(
        () => (
          <>
            <button type="button" data-testid="files-add-to-chat">Add to chat</button>
            <button type="button" data-testid="chat-composer">Chat composer</button>
            <ChatDestinationPicker {...pickerProps} />
          </>
        ),
        { container: appRoot },
      );

      const filesTrigger = view.getByTestId("files-add-to-chat");
      filesTrigger.focus();

      // 1. select -> reopen -> Cancel
      const firstSettled = vi.fn();
      const firstChoice = chooseChatDestination({
        projectId: "project-1",
        suggested: { projectId: "project-1", sessionId: "session-1" },
      }).then((result) => {
        firstSettled(result);
        return result;
      });
      const firstDialog = await screen.findByTestId("chat-destination-picker");
      await waitFor(() => expect(firstDialog.contains(document.activeElement)).toBe(true));
      expect(appRoot.hasAttribute("inert")).toBe(false);

      fireEvent.click(await screen.findByText("Destination chat"));
      await expect(firstChoice).resolves.toEqual({
        projectId: "project-1",
        sessionId: "session-2",
      });
      expect(firstSettled).toHaveBeenCalledTimes(1);
      expect(screen.queryByTestId("chat-destination-picker")).toBeNull();
      expect(appRoot.hasAttribute("inert")).toBe(false);
      expect(document.activeElement).toBe(filesTrigger);

      // Reopen -> Cancel
      const secondSettled = vi.fn();
      const secondChoice = chooseChatDestination({
        projectId: "project-1",
        suggested: { projectId: "project-1", sessionId: "session-1" },
      }).then((result) => {
        secondSettled(result);
        return result;
      });
      const secondDialog = await screen.findByTestId("chat-destination-picker");
      expect(secondDialog).not.toBe(firstDialog);
      await waitFor(() => expect(secondDialog.contains(document.activeElement)).toBe(true));
      expect(appRoot.hasAttribute("inert")).toBe(false);
      const cancelBtn = screen.getByRole("button", { name: "Cancel" });
      expect(cancelBtn.closest("[inert]")).toBeNull();

      fireEvent.click(cancelBtn);
      await expect(secondChoice).resolves.toBeNull();
      expect(secondSettled).toHaveBeenCalledTimes(1);
      expect(screen.queryByTestId("chat-destination-picker")).toBeNull();
      expect(appRoot.hasAttribute("inert")).toBe(false);
      expect(document.activeElement).toBe(filesTrigger);

      // 2. cancel -> reopen -> select
      const thirdSettled = vi.fn();
      const thirdChoice = chooseChatDestination({ projectId: "project-1" }).then((result) => {
        thirdSettled(result);
        return result;
      });
      const thirdDialog = await screen.findByTestId("chat-destination-picker");
      await waitFor(() => expect(thirdDialog.contains(document.activeElement)).toBe(true));
      expect(appRoot.hasAttribute("inert")).toBe(false);

      fireEvent.click(await screen.findByText("Visible chat"));
      await expect(thirdChoice).resolves.toEqual({
        projectId: "project-1",
        sessionId: "session-1",
      });
      expect(thirdSettled).toHaveBeenCalledTimes(1);
      expect(screen.queryByTestId("chat-destination-picker")).toBeNull();
      expect(appRoot.hasAttribute("inert")).toBe(false);
      expect(document.activeElement).toBe(filesTrigger);

      // 3. Escape -> reopen -> select
      const fourthSettled = vi.fn();
      const fourthChoice = chooseChatDestination({ projectId: "project-1" }).then((result) => {
        fourthSettled(result);
        return result;
      });
      const fourthDialog = await screen.findByTestId("chat-destination-picker");
      await waitFor(() => expect(fourthDialog.contains(document.activeElement)).toBe(true));
      expect(appRoot.hasAttribute("inert")).toBe(false);

      fireEvent.keyDown(document.activeElement as HTMLElement, { key: "Escape" });
      await expect(fourthChoice).resolves.toBeNull();
      expect(fourthSettled).toHaveBeenCalledTimes(1);
      expect(screen.queryByTestId("chat-destination-picker")).toBeNull();
      expect(appRoot.hasAttribute("inert")).toBe(false);
      expect(document.activeElement).toBe(filesTrigger);

      const fifthSettled = vi.fn();
      const fifthChoice = chooseChatDestination({ projectId: "project-1" }).then((result) => {
        fifthSettled(result);
        return result;
      });
      const fifthDialog = await screen.findByTestId("chat-destination-picker");
      expect(fifthDialog).not.toBe(fourthDialog);
      await waitFor(() => expect(fifthDialog.contains(document.activeElement)).toBe(true));
      expect(appRoot.hasAttribute("inert")).toBe(false);

      fireEvent.click(await screen.findByText("Destination chat"));
      await expect(fifthChoice).resolves.toEqual({
        projectId: "project-1",
        sessionId: "session-2",
      });
      expect(fifthSettled).toHaveBeenCalledTimes(1);
      expect(appRoot.hasAttribute("inert")).toBe(false);
      expect(document.activeElement).toBe(filesTrigger);
    } finally {
      appRoot.remove();
    }
  });

  it("ignores delayed creation completion after existing-row choice and replacement request", async () => {
    let resolveCreateA!: (session: { id: string; project_id: string }) => void;
    const createA = new Promise<{ id: string; project_id: string }>((resolve) => {
      resolveCreateA = resolve;
    });
    createSessionForProject.mockReturnValueOnce(createA);
    const open = vi.fn(async () => undefined);
    const unregister = registerChatDestinationOpenSink(open);

    try {
      render(() => <ChatDestinationPicker {...pickerProps} />);
      const reqA = chooseChatDestination({ projectId: "project-1" });
      await screen.findByText("Destination chat");

      // Start creation for request A, then choose an existing row directly.
      fireEvent.click(screen.getByTestId("chat-destination-new"));
      fireEvent.click(screen.getByText("Destination chat"));
      await expect(reqA).resolves.toEqual({
        projectId: "project-1",
        sessionId: "session-2",
      });

      // Open replacement request B while A's creation is still in flight.
      const settledB = vi.fn();
      const reqB = chooseChatDestination({ projectId: "project-1" }).then((value) => {
        settledB(value);
        return value;
      });
      await screen.findByText("Visible chat");
      expect((screen.getByTestId("chat-destination-new") as HTMLButtonElement).disabled).toBe(false);

      // Delayed creation from A resolves: must not open or settle B.
      resolveCreateA({ id: "session-stale-a", project_id: "project-1" });
      await waitFor(() => expect(refreshProjectSessions).toHaveBeenCalledTimes(1));
      await Promise.resolve();

      expect(open).not.toHaveBeenCalled();
      expect(settledB).not.toHaveBeenCalled();
      expect(screen.queryByTestId("chat-destination-picker")).not.toBeNull();

      // User can still settle B normally.
      fireEvent.click(screen.getByText("Visible chat"));
      await expect(reqB).resolves.toEqual({
        projectId: "project-1",
        sessionId: "session-1",
      });
    } finally {
      unregister();
    }
  });

  it("guards error reporting and pending cleanup across replacement and dismissal", async () => {
    let rejectCreateA!: (err: Error) => void;
    let resolveCreateB!: (session: { id: string; project_id: string }) => void;
    const createA = new Promise<{ id: string; project_id: string }>((_, reject) => {
      rejectCreateA = reject;
    });
    const createB = new Promise<{ id: string; project_id: string }>((resolve) => {
      resolveCreateB = resolve;
    });
    createSessionForProject.mockReturnValueOnce(createA).mockReturnValueOnce(createB);
    const open = vi.fn(async () => undefined);
    const unregister = registerChatDestinationOpenSink(open);

    try {
      render(() => <ChatDestinationPicker {...pickerProps} />);
      const reqA = chooseChatDestination({ projectId: "project-1" });
      await screen.findByText("Destination chat");
      fireEvent.click(screen.getByTestId("chat-destination-new"));

      // Replace A with B while A is pending; A settles to null.
      const reqB = chooseChatDestination({ projectId: "project-1" });
      await expect(reqA).resolves.toBeNull();
      await screen.findByText("Destination chat");

      // Start creation for B while A is still pending.
      const newBtn = screen.getByTestId("chat-destination-new") as HTMLButtonElement;
      expect(newBtn.disabled).toBe(false);
      fireEvent.click(newBtn);
      await waitFor(() => expect(newBtn.disabled).toBe(true));

      // A's delayed rejection must neither show an error in B nor clear B's pending state.
      rejectCreateA(new Error("stale failure"));
      await Promise.resolve();
      await Promise.resolve();
      expect(screen.queryByTestId("chat-destination-error")).toBeNull();
      expect((screen.getByTestId("chat-destination-new") as HTMLButtonElement).disabled).toBe(true);

      // B completes cleanly.
      resolveCreateB({ id: "session-from-b", project_id: "project-1" });
      await expect(reqB).resolves.toEqual({
        projectId: "project-1",
        sessionId: "session-from-b",
      });
      expect(open).toHaveBeenCalledTimes(1);
      expect(open).toHaveBeenCalledWith({ projectId: "project-1", sessionId: "session-from-b" });
    } finally {
      unregister();
    }
  });

  it("does not settle a replacement request if replaced while opening a newly created destination", async () => {
    let finishOpenA!: () => void;
    const open = vi.fn(
      () => new Promise<void>((resolve) => { finishOpenA = resolve; }),
    );
    const unregister = registerChatDestinationOpenSink(open);
    createSessionForProject.mockResolvedValueOnce({ id: "session-new-a", project_id: "project-1" });

    try {
      render(() => <ChatDestinationPicker {...pickerProps} />);
      const reqA = chooseChatDestination({ projectId: "project-1" });
      await screen.findByTestId("chat-destination-new");
      fireEvent.click(screen.getByTestId("chat-destination-new"));

      await waitFor(() => expect(open).toHaveBeenCalledWith({
        projectId: "project-1",
        sessionId: "session-new-a",
      }));

      // Replace A while openChatDestination is still awaiting.
      const settledB = vi.fn();
      const reqB = chooseChatDestination({ projectId: "project-1" }).then((value) => {
        settledB(value);
        return value;
      });
      await expect(reqA).resolves.toBeNull();

      finishOpenA();
      await Promise.resolve();
      await Promise.resolve();

      expect(settledB).not.toHaveBeenCalled();
      expect(screen.queryByTestId("chat-destination-picker")).not.toBeNull();

      fireEvent.click(await screen.findByText("Destination chat"));
      await expect(reqB).resolves.toEqual({
        projectId: "project-1",
        sessionId: "session-2",
      });
    } finally {
      unregister();
    }
  });

  it("disables project switching while chat creation is held across two projects", async () => {
    listProjects.mockResolvedValue([
      { id: "project-1", name: "Project One", roots: [] },
      { id: "project-2", name: "Project Two", roots: [] },
    ]);
    let resolveCreate!: (session: { id: string; project_id: string }) => void;
    const heldCreate = new Promise<{ id: string; project_id: string }>((resolve) => {
      resolveCreate = resolve;
    });
    createSessionForProject.mockReturnValueOnce(heldCreate);
    const open = vi.fn(async () => undefined);
    const unregister = registerChatDestinationOpenSink(open);

    try {
      render(() => <ChatDestinationPicker {...pickerProps} />);
      const chosen = chooseChatDestination({});
      const projectSelect = (await screen.findByTestId("chat-destination-project")) as HTMLButtonElement;
      expect(projectSelect.disabled).toBe(false);
      await screen.findByText("Destination chat");

      // Hold creation in project-1: the project selector must be disabled and ignore clicks.
      fireEvent.click(screen.getByTestId("chat-destination-new"));
      await waitFor(() => expect(projectSelect.disabled).toBe(true));

      fireEvent.click(projectSelect);
      expect(screen.queryByRole("option", { name: "Project Two" })).toBeNull();
      expect(listProjectSessions).not.toHaveBeenCalledWith("project-2", expect.anything());

      resolveCreate({ id: "session-new-p1", project_id: "project-1" });
      await expect(chosen).resolves.toEqual({
        projectId: "project-1",
        sessionId: "session-new-p1",
      });
      expect(open).toHaveBeenCalledWith({
        projectId: "project-1",
        sessionId: "session-new-p1",
      });
    } finally {
      unregister();
    }
  });
});
