import { fireEvent, render, waitFor } from "@solidjs/testing-library";
import { flush } from "solid-js";
import { beforeEach, describe, expect, it, vi } from "vitest";
import type { LycaonClient } from "../../api/client.ts";
import type { AgentWatch } from "../../api/types.ts";
import type { ToolPartView } from "../../chat/tool/tool-part-model.ts";
import { ActionWatchControls } from "./ActionWatchControls.tsx";

const mocks = vi.hoisted(() => ({
  ensureSessionWatchesHydrated: vi.fn(),
  cancelSessionWatchAction: vi.fn(),
  watchesBySession: new Map<string, AgentWatch[]>(),
}));

vi.mock("../../watches/watches-store.ts", () => ({
  ensureSessionWatchesHydrated: mocks.ensureSessionWatchesHydrated,
  sessionWatchesFor: (sessionId: string) => {
    const watches = mocks.watchesBySession.get(sessionId) ?? [];
    return {
      watches,
      byHandle: new Map(watches.map((w) => [w.handle, w])),
      receiptsByHandle: new Map(),
    };
  },
}));

vi.mock("../../watches/watches-actions.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../watches/watches-actions.ts")>()),
  cancelSessionWatchAction: mocks.cancelSessionWatchAction,
}));

vi.mock("../../platform/connection/app-connection.ts", () => ({
  getLycaonClient: () => null,
}));

const fakeClient = {} as LycaonClient;

function makeWatch(
  handle: string,
  overrides: Partial<AgentWatch> = {},
): AgentWatch {
  return {
    watch_id: `watch-${handle}`,
    handle,
    session_id: "sess-1",
    project_id: "proj-1",
    owner_kind: "session",
    state: "live",
    delivery: "wake",
    repeat: false,
    derived: false,
    keepable: false,
    revision: 1,
    conditions: [{ kind: "process_done" }],
    condition_summary: `Watch ${handle}`,
    expires_at: "2026-12-15T00:00:00Z",
    created_at: "2026-12-14T00:00:00Z",
    updated_at: "2026-12-14T00:00:00Z",
    ...overrides,
  };
}

function makePart(
  tool: string,
  overrides: Partial<ToolPartView> = {},
): ToolPartView {
  return {
    id: "row-1",
    toolCallId: "call-1",
    assistantMessageId: "msg-a",
    messageId: "msg-t",
    tool,
    kind: "generic",
    status: "completed",
    args: {},
    output: "{}",
    ...overrides,
  };
}

describe("ActionWatchControls", () => {
  beforeEach(() => {
    mocks.ensureSessionWatchesHydrated.mockReset();
    mocks.watchesBySession.clear();
  });

  it.each(["watch", "watch_control", "command"])(
    "hydrates session watches for declared watch role tool %s",
    (tool) => {
      render(() => (
        <ActionWatchControls
          part={makePart(tool)}
          sessionId="sess-1"
          client={fakeClient}
        />
      ));
      expect(mocks.ensureSessionWatchesHydrated).toHaveBeenCalledTimes(1);
      expect(mocks.ensureSessionWatchesHydrated).toHaveBeenCalledWith(
        fakeClient,
        "sess-1",
      );
    },
  );

  it("skips hydration for an unrelated tool without a processId", () => {
    mocks.watchesBySession.set("sess-1", [
      makeWatch("w-1", { source_process_id: "proc-1" }),
    ]);
    const { container } = render(() => (
      <ActionWatchControls
        part={makePart("read_file", {
          args: { handle: "w-1" },
          output: JSON.stringify({ handle: "w-1" }),
        })}
        sessionId="sess-1"
        client={fakeClient}
      />
    ));
    expect(mocks.ensureSessionWatchesHydrated).not.toHaveBeenCalled();
    expect(container.querySelector('[data-testid="action-watch-controls"]')).toBeNull();
  });

  it("hydrates and renders source-process watches for an unrelated tool with processId", () => {
    mocks.watchesBySession.set("sess-1", [
      makeWatch("w-proc", { source_process_id: "proc-42" }),
      makeWatch("w-other", { source_process_id: "proc-99" }),
    ]);
    const { container } = render(() => (
      <ActionWatchControls
        part={makePart("read_file")}
        sessionId="sess-1"
        processId="proc-42"
        client={fakeClient}
      />
    ));
    expect(mocks.ensureSessionWatchesHydrated).toHaveBeenCalledWith(
      fakeClient,
      "sess-1",
    );
    expect(container.querySelector('[data-testid="action-watch-item-w-proc"]')).not.toBeNull();
    expect(container.querySelector('[data-testid="action-watch-item-w-other"]')).toBeNull();
  });

  it("extracts created and derived handles for watch and arg handles for watch_control", () => {
    mocks.watchesBySession.set("sess-1", [
      makeWatch("w-created"),
      makeWatch("w-derived"),
      makeWatch("w-controlled"),
    ]);

    const watchView = render(() => (
      <ActionWatchControls
        part={makePart("watch", {
          args: { handle: "w-controlled" },
          output: JSON.stringify({
            handle: "w-created",
            derived_watches: [{ handle: "w-derived" }],
          }),
        })}
        sessionId="sess-1"
        client={fakeClient}
      />
    ));
    expect(watchView.container.querySelector('[data-testid="action-watch-item-w-created"]')).not.toBeNull();
    expect(watchView.container.querySelector('[data-testid="action-watch-item-w-derived"]')).not.toBeNull();
    expect(watchView.container.querySelector('[data-testid="action-watch-item-w-controlled"]')).toBeNull();

    const controlView = render(() => (
      <ActionWatchControls
        part={makePart("watch_control", {
          args: { handle: "w-controlled" },
          output: JSON.stringify({ handle: "w-created" }),
        })}
        sessionId="sess-1"
        client={fakeClient}
      />
    ));
    expect(controlView.container.querySelector('[data-testid="action-watch-item-w-controlled"]')).not.toBeNull();
    expect(controlView.container.querySelector('[data-testid="action-watch-item-w-created"]')).toBeNull();
  });

  it("tracks busy state independently per watch handle during overlapping cancellations", async () => {
    const resolvers = new Map<string, () => void>();
    mocks.cancelSessionWatchAction.mockReset();
    mocks.cancelSessionWatchAction.mockImplementation(
      (_client: LycaonClient, _sessionId: string, handle: string) =>
        new Promise<void>((resolve) => {
          resolvers.set(handle, resolve);
        }),
    );

    mocks.watchesBySession.set("sess-1", [
      makeWatch("w-alpha", { source_process_id: "proc-1" }),
      makeWatch("w-beta", { source_process_id: "proc-1" }),
    ]);

    const view = render(() => (
      <ActionWatchControls
        part={makePart("command")}
        processId="proc-1"
        sessionId="sess-1"
        client={fakeClient}
      />
    ));

    const cancelAlpha = view.getByTestId("action-watch-cancel-w-alpha") as HTMLButtonElement;
    const cancelBeta = view.getByTestId("action-watch-cancel-w-beta") as HTMLButtonElement;

    flush(() => fireEvent.click(cancelAlpha));
    expect(cancelAlpha.disabled).toBe(true);
    expect(cancelBeta.disabled).toBe(false);

    flush(() => fireEvent.click(cancelBeta));
    expect(cancelAlpha.disabled).toBe(true);
    expect(cancelBeta.disabled).toBe(true);

    // Resolving w-alpha re-enables only w-alpha; w-beta stays disabled while still in flight.
    resolvers.get("w-alpha")!();
    await waitFor(() => expect(cancelAlpha.disabled).toBe(false));
    expect(cancelBeta.disabled).toBe(true);

    resolvers.get("w-beta")!();
    await waitFor(() => expect(cancelBeta.disabled).toBe(false));
    expect(mocks.cancelSessionWatchAction).toHaveBeenCalledTimes(2);
  });
});
