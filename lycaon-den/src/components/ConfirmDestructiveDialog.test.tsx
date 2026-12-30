import { afterEach, describe, expect, it } from "vitest";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { assertNamedControl } from "../test/controls.ts";
import { confirmDestructive } from "../platform/interaction/confirm-dialog.ts";
import { confirmChatDeleteWithAdmission } from "../session/confirm-chat-delete.ts";
import {
  ConfirmDestructiveDialog,
  ConfirmDestructiveHost,
} from "./ConfirmDestructiveDialog.tsx";

describe("ConfirmDestructiveDialog", () => {
  it("renders title, body, and both actions", () => {
    const { unmount } = render(() => (
      <ConfirmDestructiveDialog
        request={{
          title: "Delete chat",
          message: "Delete this chat and its full history? This cannot be undone.",
          okLabel: "Delete",
        }}
        onCancel={() => undefined}
        onConfirm={() => undefined}
      />
    ));
    expect(screen.getByTestId("confirm-destructive-dialog")).toBeTruthy();
    expect(screen.getByTestId("confirm-destructive-dialog").textContent).toContain(
      "Delete this chat and its full history?",
    );
    expect(screen.getByTestId("confirm-destructive-cancel").textContent).toBe(
      "Cancel",
    );
    expect(screen.getByTestId("confirm-destructive-ok").textContent).toBe(
      "Delete",
    );
    unmount();
    document.querySelector(".den-dialog-backdrop")?.remove();
  });

  it("cancels from the backdrop and the Cancel button", () => {
    const cancelled: boolean[] = [];
    const { unmount } = render(() => (
      <ConfirmDestructiveDialog
        request={{
          title: "Delete chat",
          message: "Gone.",
          okLabel: "Delete",
        }}
        onCancel={() => cancelled.push(true)}
        onConfirm={() => undefined}
      />
    ));
    fireEvent.click(screen.getByTestId("confirm-destructive-cancel"));
    const backdrop = document.querySelector(".den-dialog-backdrop");
    expect(backdrop).toBeTruthy();
    fireEvent.click(backdrop!);
    expect(cancelled).toEqual([true, true]);
    unmount();
    document.querySelector(".den-dialog-backdrop")?.remove();
  });
});

describe("ConfirmDestructiveHost", () => {
  afterEach(() => {
    document.querySelector(".den-dialog-backdrop")?.remove();
  });

  it("resolves Delete and Cancel from the in-app dialog", async () => {
    const { unmount } = render(() => <ConfirmDestructiveHost />);
    const pending = confirmChatDeleteWithAdmission({ count: 1 });
    await waitFor(() => screen.getByTestId("confirm-destructive-dialog"));
    expect(assertNamedControl(screen.getByTestId("confirm-destructive-title"), "heading")).toBeTruthy();
    fireEvent.click(screen.getByTestId("confirm-destructive-ok"));
    await expect(pending).resolves.toMatchObject({ mode: "reviewed" });

    const declined = confirmDestructive({
      message: "Clear the index?",
      title: "Clear index",
      okLabel: "Clear",
    });
    await waitFor(() => screen.getByTestId("confirm-destructive-ok"));
    expect(screen.getByTestId("confirm-destructive-ok").textContent).toBe(
      "Clear",
    );
    fireEvent.click(screen.getByTestId("confirm-destructive-cancel"));
    await expect(declined).resolves.toBe(false);
    unmount();
  });

  it("cancels a request made just before its presenter is replaced", async () => {
    const first = render(() => <ConfirmDestructiveHost />);
    const pending = confirmDestructive({ title: "Clear old index", message: "Clear?", okLabel: "Clear" });
    const replacement = render(() => <ConfirmDestructiveHost />);
    first.unmount();
    await expect(pending).resolves.toBe(false);

    const current = confirmDestructive({ title: "Clear new index", message: "Clear?", okLabel: "Clear" });
    expect((await screen.findByTestId("confirm-destructive-title")).textContent).toBe("Clear new index");
    fireEvent.click(screen.getByTestId("confirm-destructive-cancel"));
    await expect(current).resolves.toBe(false);
    replacement.unmount();
  });

  it("Escape declines without running the destructive action", async () => {
    const { unmount } = render(() => <ConfirmDestructiveHost />);
    const pending = confirmChatDeleteWithAdmission({ count: 1 });
    const dialog = await waitFor(() =>
      screen.getByTestId("confirm-destructive-dialog"),
    );
    fireEvent.keyDown(dialog, { key: "Escape" });
    await expect(pending).resolves.toBeNull();
    unmount();
  });

  it("keeps today's dialog unchanged when deleting a chat with no running commands", async () => {
    const { unmount } = render(() => <ConfirmDestructiveHost />);
    const pending = confirmChatDeleteWithAdmission({
      count: 1,
      projectId: "proj-1",
      chats: [{ sessionId: "s-1", title: "Empty chat" }],
      client: {
        listProjectBackgroundProcesses: async () => ({ processes: [], revision: 1 }),
      },
    });
    const dialog = await waitFor(() =>
      screen.getByTestId("confirm-destructive-dialog"),
    );
    expect(dialog.textContent).toContain(
      "Delete this chat and its full history? This cannot be undone.",
    );
    expect(screen.getByTestId("confirm-destructive-ok").textContent).toBe(
      "Delete",
    );
    expect(screen.queryByTestId("confirm-destructive-open-running")).toBeNull();
    fireEvent.click(screen.getByTestId("confirm-destructive-ok"));
    await expect(pending).resolves.toMatchObject({ mode: "reviewed" });
    unmount();
  });

  it("lists running commands with ports, uses 'Delete and stop', links to Running, and refreshes if the affected set changes", async () => {
    const { unmount } = render(() => <ConfirmDestructiveHost />);
    let calls = 0;
    const initialProcesses = [
      {
        process_id: "bg_1",
        project_id: "proj-1",
        session_id: "s-1",
        session_title: "Dev server",
        command: "python3 -m http.server 8000",
        running: true,
        ports: ["127.0.0.1:8000"],
      },
      {
        process_id: "bg_2",
        project_id: "proj-1",
        session_id: "s-1",
        session_title: "Dev server",
        command: "npm run watch",
        running: true,
        ports: [],
      },
    ];
    const updatedProcesses = [
      ...initialProcesses,
      {
        process_id: "bg_3",
        project_id: "proj-1",
        session_id: "s-1",
        session_title: "Dev server",
        command: "redis-server --port 6380",
        running: true,
        ports: ["127.0.0.1:6380"],
      },
    ];
    let openedRunning = 0;
    const pending = confirmChatDeleteWithAdmission({
      count: 1,
      projectId: "proj-1",
      chats: [{ sessionId: "s-1", title: "Dev server" }],
      onOpenRunning: () => {
        openedRunning += 1;
      },
      client: {
        listProjectBackgroundProcesses: async () => {
          calls += 1;
          return {
            processes: calls === 1 ? initialProcesses : updatedProcesses,
          } as never;
        },
      },
    });
    const dialog = await waitFor(() =>
      screen.getByTestId("confirm-destructive-dialog"),
    );
    expect(dialog.textContent).toContain(
      "2 background commands are running in this chat and will stop when the chat is deleted:",
    );
    expect(dialog.textContent).toContain(
      "• python3 -m http.server 8000 (127.0.0.1:8000)",
    );
    expect(dialog.textContent).toContain("• npm run watch");
    expect(screen.getByTestId("confirm-destructive-ok").textContent).toBe(
      "Delete and stop",
    );
    expect(screen.getByTestId("confirm-destructive-open-running")).toBeTruthy();

    // First confirm detects that bg_3 started before destructive admission and refreshes the confirmation.
    fireEvent.click(screen.getByTestId("confirm-destructive-ok"));
    await waitFor(() =>
      expect(
        screen.getByTestId("confirm-destructive-dialog").textContent,
      ).toContain(
        "3 background commands are running in this chat and will stop when the chat is deleted:",
      ),
    );
    expect(
      screen.getByTestId("confirm-destructive-dialog").textContent,
    ).toContain("• redis-server --port 6380 (127.0.0.1:6380)");

    // Second confirm admits deletion now that the set matches.
    fireEvent.click(screen.getByTestId("confirm-destructive-ok"));
    await expect(pending).resolves.toMatchObject({ mode: "reviewed" });
    expect(openedRunning).toBe(0);
    unmount();
  });

  it("groups running commands by chat on multi-chat delete", async () => {
    const { unmount } = render(() => <ConfirmDestructiveHost />);
    const processes = [
      {
        process_id: "bg_1",
        project_id: "proj-1",
        session_id: "s-1",
        session_title: "API server",
        command: "go run ./cmd/api",
        running: true,
        ports: ["127.0.0.1:8080"],
      },
      {
        process_id: "bg_2",
        project_id: "proj-1",
        session_id: "s-2",
        session_title: "Frontend dev",
        command: "vite --port 5173",
        running: true,
        ports: ["127.0.0.1:5173"],
      },
    ];
    const pending = confirmChatDeleteWithAdmission({
      count: 2,
      projectId: "proj-1",
      chats: [
        { sessionId: "s-1", title: "API server" },
        { sessionId: "s-2", title: "Frontend dev" },
      ],
      client: {
        listProjectBackgroundProcesses: async () =>
          ({ processes }) as never,
      },
    });
    const dialog = await waitFor(() =>
      screen.getByTestId("confirm-destructive-dialog"),
    );
    expect(dialog.textContent).toContain("API server:");
    expect(dialog.textContent).toContain(
      "• go run ./cmd/api (127.0.0.1:8080)",
    );
    expect(dialog.textContent).toContain("Frontend dev:");
    expect(dialog.textContent).toContain(
      "• vite --port 5173 (127.0.0.1:5173)",
    );
    expect(screen.getByTestId("confirm-destructive-ok").textContent).toBe(
      "Delete and stop",
    );
    fireEvent.click(screen.getByTestId("confirm-destructive-cancel"));
    await expect(pending).resolves.toBeNull();
    unmount();
  });

  it("declines deletion and invokes onOpenRunning when Open Running is clicked", async () => {
    const { unmount } = render(() => <ConfirmDestructiveHost />);
    let opened = 0;
    const pending = confirmDestructive({
      title: "Delete project?",
      message: "Background commands are running.",
      okLabel: "Delete",
      onOpenRunning: () => {
        opened += 1;
      },
    });
    await waitFor(() => screen.getByTestId("confirm-destructive-open-running"));
    fireEvent.click(screen.getByTestId("confirm-destructive-open-running"));
    await expect(pending).resolves.toBe(false);
    expect(opened).toBe(1);
    unmount();
  });

  it("focuses Cancel first even when both Open Running and Retry buttons are present", async () => {
    const { unmount } = render(() => <ConfirmDestructiveHost />);
    const pending = confirmDestructive({
      title: "Delete chat?",
      message: "Background commands could not be verified.",
      okLabel: "Delete anyway",
      onOpenRunning: () => {},
      onRetry: () => {},
    });
    const cancelBtn = await waitFor(() => screen.getByTestId("confirm-destructive-cancel"));
    expect(screen.getByTestId("confirm-destructive-open-running")).toBeTruthy();
    expect(screen.getByTestId("confirm-destructive-retry")).toBeTruthy();
    await waitFor(() => expect(document.activeElement).toBe(cancelBtn));
    fireEvent.click(cancelBtn);
    await expect(pending).resolves.toBe(false);
    unmount();
  });

  it("preserves uncertainty with Cancel default, Retry without deleting, and explicit Delete anyway on connected query failure", async () => {
    const { unmount } = render(() => <ConfirmDestructiveHost />);
    let calls = 0;
    let openedRunning = 0;
    const pending = confirmChatDeleteWithAdmission({
      count: 1,
      projectId: "proj-1",
      chats: [{ sessionId: "s-1", title: "Dev server" }],
      onOpenRunning: () => {
        openedRunning += 1;
      },
      client: {
        listProjectBackgroundProcesses: async () => {
          calls += 1;
          if (calls <= 2) throw new Error("HTTP 500 background query failed");
          return {
            revision: 2,
            processes: [
              {
                process_id: "bg_1",
                project_id: "proj-1",
                session_id: "s-1",
                session_title: "Dev server",
                command: "vite --port 5173",
                running: true,
                ports: ["127.0.0.1:5173"],
              },
            ],
          } as never;
        },
      },
    });

    const dialog = await waitFor(() =>
      screen.getByTestId("confirm-destructive-dialog"),
    );
    expect(dialog.textContent).toContain("Could not verify whether background commands are running");
    expect(screen.getByTestId("confirm-destructive-ok").textContent).toBe("Delete anyway");
    expect(screen.getByTestId("confirm-destructive-retry").textContent).toBe("Retry check");
    expect(screen.getByTestId("confirm-destructive-open-running")).toBeTruthy();

    // First Retry still fails -> stays uncertain, never deletes.
    fireEvent.click(screen.getByTestId("confirm-destructive-retry"));
    await waitFor(() => expect(calls).toBe(2));
    await waitFor(() =>
      expect(screen.getByTestId("confirm-destructive-ok").textContent).toBe("Delete anyway"),
    );

    // Second Retry succeeds -> refreshes to exact running command warning.
    fireEvent.click(screen.getByTestId("confirm-destructive-retry"));
    await waitFor(() =>
      expect(screen.getByTestId("confirm-destructive-ok").textContent).toBe("Delete and stop"),
    );
    expect(screen.getByTestId("confirm-destructive-dialog").textContent).toContain("vite --port 5173");
    expect(screen.queryByTestId("confirm-destructive-retry")).toBeNull();

    // Cancel declines cleanly.
    fireEvent.click(screen.getByTestId("confirm-destructive-cancel"));
    await expect(pending).resolves.toBeNull();
    expect(openedRunning).toBe(0);
    unmount();
  });

  it("keeps per-session fallback uncertain after project list failure until project listing recovers", async () => {
    const { unmount } = render(() => <ConfirmDestructiveHost />);
    let failProjectList = true;
    let failSecondSession = true;
    let retryCalls = 0;
    const pending = confirmChatDeleteWithAdmission({
      count: 2,
      projectId: "proj-1",
      chats: [
        { sessionId: "s-1", title: "API" },
        { sessionId: "s-2", title: "Web" },
      ],
      client: {
        listProjectBackgroundProcesses: async () => {
          retryCalls += 1;
          if (failProjectList) throw new Error("project endpoint unavailable");
          return {
            revision: 2,
            processes: [
              {
                process_id: "bg_1",
                project_id: "proj-1",
                session_id: "s-1",
                session_title: "API",
                command: "go run ./cmd/api",
                running: true,
              },
            ],
          } as never;
        },
        listSessionBackgroundProcesses: async (sid: string) => {
          if (sid === "s-1") {
            return [{ process_id: "bg_1", running: true, command: "go run ./cmd/api" }] as never;
          }
          if (failSecondSession) throw new Error("session query failed");
          return [] as never;
        },
      },
    });

    const dialog = await waitFor(() =>
      screen.getByTestId("confirm-destructive-dialog"),
    );
    // Partial fallback stays uncertain while still showing the known running command from s-1.
    expect(dialog.textContent).toContain("Could not verify whether background commands are running");
    expect(dialog.textContent).toContain("go run ./cmd/api");
    expect(screen.getByTestId("confirm-destructive-ok").textContent).toBe("Delete and stop anyway");

    // Even when every per-session query succeeds, project-list fallback stays uncertain (misses worker children).
    failSecondSession = false;
    fireEvent.click(screen.getByTestId("confirm-destructive-retry"));
    await waitFor(() => expect(retryCalls).toBe(2));
    await waitFor(() =>
      expect(screen.getByTestId("confirm-destructive-ok").textContent).toBe("Delete and stop anyway"),
    );
    expect(screen.getByTestId("confirm-destructive-dialog").textContent).toContain("Could not verify");

    // Once the project background list recovers on Retry, status promotes to known ("Delete and stop").
    failProjectList = false;
    fireEvent.click(screen.getByTestId("confirm-destructive-retry"));
    await waitFor(() =>
      expect(screen.getByTestId("confirm-destructive-ok").textContent).toBe("Delete and stop"),
    );
    expect(screen.getByTestId("confirm-destructive-dialog").textContent).not.toContain("Could not verify");

    fireEvent.click(screen.getByTestId("confirm-destructive-cancel"));
    await expect(pending).resolves.toBeNull();
    unmount();
  });

  it("preserves the stop warning when the post-confirm recheck fails instead of dropping it", async () => {
    const { unmount } = render(() => <ConfirmDestructiveHost />);
    let calls = 0;
    const pending = confirmChatDeleteWithAdmission({
      count: 1,
      projectId: "proj-1",
      chats: [{ sessionId: "s-1", title: "Dev server" }],
      onOpenRunning: () => undefined,
      client: {
        listProjectBackgroundProcesses: async () => {
          calls += 1;
          if (calls === 1) {
            return {
              revision: 1,
              processes: [
                {
                  process_id: "bg_1",
                  project_id: "proj-1",
                  session_id: "s-1",
                  session_title: "Dev server",
                  command: "go run ./cmd/api",
                  running: true,
                  ports: ["127.0.0.1:8080"],
                },
              ],
            } as never;
          }
          throw new Error("recheck failed");
        },
      },
    });

    await waitFor(() =>
      expect(screen.getByTestId("confirm-destructive-ok").textContent).toBe("Delete and stop"),
    );
    fireEvent.click(screen.getByTestId("confirm-destructive-ok"));

    // Recheck failed -> must re-prompt with uncertainty AND preserve the previously known warning.
    await waitFor(() =>
      expect(screen.getByTestId("confirm-destructive-ok").textContent).toBe(
        "Delete and stop anyway",
      ),
    );
    expect(screen.getByTestId("confirm-destructive-dialog").textContent).toContain("go run ./cmd/api");
    expect(screen.getByTestId("confirm-destructive-dialog").textContent).toContain("Could not verify");
    expect(screen.getByTestId("confirm-destructive-open-running")).toBeTruthy();

    // Explicit opt-in on the uncertain prompt admits deletion.
    fireEvent.click(screen.getByTestId("confirm-destructive-ok"));
    await expect(pending).resolves.toEqual({ mode: "uncertain" });
    unmount();
  });

  it("renews consent when resolved targets change before confirmation completes and cancels when stale", async () => {
    const { unmount } = render(() => <ConfirmDestructiveHost />);
    let targets = [{ sessionId: "s-1", title: "Chat A" }];
    let stale = false;
    const pending = confirmChatDeleteWithAdmission({
      projectId: "proj-1",
      resolveChats: () => targets,
      isStale: () => stale,
      client: {
        listProjectBackgroundProcesses: async () => ({ revision: 1, processes: [] }),
      },
    });

    await waitFor(() =>
      expect(screen.getByTestId("confirm-destructive-ok").textContent).toBe("Delete"),
    );
    // Targets change before user clicks Delete -> consent must renew for 2 chats.
    targets = [
      { sessionId: "s-1", title: "Chat A" },
      { sessionId: "s-2", title: "Chat B" },
    ];
    fireEvent.click(screen.getByTestId("confirm-destructive-ok"));
    await waitFor(() =>
      expect(screen.getByTestId("confirm-destructive-ok").textContent).toBe("Delete 2"),
    );

    // Becoming stale (e.g. project switch) invalidates confirmation.
    stale = true;
    fireEvent.click(screen.getByTestId("confirm-destructive-ok"));
    await expect(pending).resolves.toBeNull();
    unmount();
  });

  it("reports per-session fallback as unknown when project background list fails", async () => {
    const { unmount } = render(() => <ConfirmDestructiveHost />);
    const pending = confirmChatDeleteWithAdmission({
      count: 1,
      projectId: "proj-1",
      chats: [{ sessionId: "s-1", title: "Root chat" }],
      client: {
        listProjectBackgroundProcesses: async () => {
          throw new Error("project list unavailable");
        },
        listSessionBackgroundProcesses: async () =>
          [
            {
              process_id: "p1",
              command: "npm run dev",
              running: true,
            },
          ] as never,
      },
    });

    const dialog = await waitFor(() =>
      screen.getByTestId("confirm-destructive-dialog"),
    );
    expect(dialog.textContent).toContain(
      "Could not verify whether background commands are running",
    );
    expect(dialog.textContent).toContain("npm run dev");
    expect(screen.getByTestId("confirm-destructive-ok").textContent).toBe(
      "Delete and stop anyway",
    );
    expect(screen.getByTestId("confirm-destructive-retry").textContent).toBe(
      "Retry check",
    );

    fireEvent.click(screen.getByTestId("confirm-destructive-ok"));
    await expect(pending).resolves.toEqual({ mode: "uncertain" });
    unmount();
  });
});
