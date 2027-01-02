import { afterEach, describe, expect, it, vi } from "vitest";
import {
  resetWorkspaceViewRegistryForTests,
  setCurrentWorkspaceContexts,
  setWorkspaceViewPresentationsForTests,
  startWorkspaceViewPresentationMirror,
  workspaceContextEqual,
  workspaceContextIsOpen,
  type WorkspaceContext,
} from "./workspace-view-registry.ts";

let tauriRuntime = false;
const invokeMock = vi.fn();
let hostListener: ((event: { payload: unknown }) => void) | undefined;

vi.mock("../runtime.ts", () => ({
  isTauriRuntime: () => tauriRuntime,
}));
vi.mock("@tauri-apps/api/core", () => ({
  invoke: (...args: unknown[]) => invokeMock(...args),
}));
vi.mock("./window-channel.ts", () => ({
  listenHostEvent: vi.fn(async (_event: string, handler: (event: { payload: unknown }) => void) => {
    hostListener = handler;
    return () => {
      if (hostListener === handler) hostListener = undefined;
    };
  }),
}));

const chat: WorkspaceContext = {
  kind: "session",
  projectId: "p1",
  sessionId: "s1",
};

afterEach(() => resetWorkspaceViewRegistryForTests());

describe("workspace view registry", () => {
  it("matches exact typed context identities", () => {
    expect(workspaceContextEqual(chat, { ...chat })).toBe(true);
    expect(
      workspaceContextEqual(chat, {
        kind: "session",
        projectId: "p1",
        sessionId: "s2",
      }),
    ).toBe(false);
    expect(
      workspaceContextEqual(
        { kind: "stage", projectId: "p1", stageId: "files" },
        { kind: "stage", projectId: "p2", stageId: "files" },
      ),
    ).toBe(false);
  });

  it("finds a context in the current window's split", () => {
    setCurrentWorkspaceContexts([
      chat,
      { kind: "stage", projectId: "p1", stageId: "files" },
    ]);
    expect(workspaceContextIsOpen(chat)).toBe(true);
  });

  it("finds a context in another window", () => {
    setWorkspaceViewPresentationsForTests([
      { label: "session:s1", viewId: "peer-1", contexts: [chat] },
    ]);
    expect(workspaceContextIsOpen(chat)).toBe(true);
  });

  it("ignores this view's stale host mirror after local navigation", () => {
    setCurrentWorkspaceContexts([
      { kind: "stage", projectId: "p1", stageId: "files" },
    ]);
    setWorkspaceViewPresentationsForTests([
      { label: "main", viewId: "main", contexts: [chat] },
    ]);
    expect(workspaceContextIsOpen(chat)).toBe(false);
  });

  it("keeps a newer presentation event when the initial host list resolves later", async () => {
    tauriRuntime = true;
    invokeMock.mockReset();
    hostListener = undefined;
    let resolveInitial!: (value: unknown) => void;
    invokeMock.mockImplementationOnce(
      () => new Promise((resolve) => { resolveInitial = resolve; }),
    );
    const newerChat: WorkspaceContext = { kind: "session", projectId: "p1", sessionId: "s-new" };
    try {
      const starting = startWorkspaceViewPresentationMirror();
      await vi.waitFor(() => expect(hostListener).toBeDefined());
      const listener = hostListener as
        | ((event: { payload: unknown }) => void)
        | undefined;

      listener?.({
        payload: [{ label: "session:s-new", viewId: "peer-new", contexts: [newerChat] }],
      });
      expect(workspaceContextIsOpen(newerChat)).toBe(true);

      resolveInitial([{ label: "session:s1", viewId: "peer-old", contexts: [chat] }]);
      const stop = await starting;
      expect(workspaceContextIsOpen(newerChat)).toBe(true);
      expect(workspaceContextIsOpen(chat)).toBe(false);
      stop();
    } finally {
      tauriRuntime = false;
    }
  });
});
