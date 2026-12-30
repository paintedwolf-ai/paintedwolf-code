import { createRoot, createSignal, flush } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import { bindWorklogRefresh } from "./worklog-panel-state.ts";
import type { AppStore } from "../../store/app-state-model.ts";

const mocks = vi.hoisted(() => ({
  refreshProgress: vi.fn(async () => undefined),
  refreshFindings: vi.fn(async () => undefined),
  client: { id: "client" },
}));

vi.mock("../../chat/progress/progress-actions.ts", () => ({
  refreshProgress: mocks.refreshProgress,
}));

vi.mock("../../chat/actions/findings-actions.ts", () => ({
  refreshFindings: mocks.refreshFindings,
}));

vi.mock("../../platform/connection/app-connection.ts", () => ({
  getLycaonClient: () => mocks.client,
}));

function bind(initialOffline: boolean) {
  const appStore = { state: {} } as AppStore;
  const [open, setOpen] = createSignal(false);
  const [offline, setOffline] = createSignal(initialOffline);
  const [sessionId, setSessionId] = createSignal("sess-1");
  const dispose = createRoot((d) => {
    bindWorklogRefresh({
      appStore,
      sessionId,
      offline,
      open,
    });
    return d;
  });
  return { appStore, setOpen, setOffline, setSessionId, dispose };
}

describe("bindWorklogRefresh", () => {
  it("reads progress and findings once the worklog opens while online", async () => {
    vi.clearAllMocks();
    const { appStore, setOpen, dispose } = bind(false);
    try {
      flush();
      await Promise.resolve();
      expect(mocks.refreshProgress).not.toHaveBeenCalled();
      expect(mocks.refreshFindings).not.toHaveBeenCalled();

      setOpen(true);
      flush();
      await Promise.resolve();
      expect(mocks.refreshProgress).toHaveBeenCalledExactlyOnceWith(appStore, mocks.client, "sess-1");
      expect(mocks.refreshFindings).toHaveBeenCalledExactlyOnceWith(appStore, mocks.client, "sess-1");
    } finally {
      dispose();
    }
  });

  it("keeps both progress and findings silent while offline, refreshes both on reconnect, and stops after close", async () => {
    vi.clearAllMocks();
    const { appStore, setOpen, setOffline, setSessionId, dispose } = bind(true);
    try {
      flush();
      await Promise.resolve();
      expect(mocks.refreshProgress).not.toHaveBeenCalled();
      expect(mocks.refreshFindings).not.toHaveBeenCalled();

      setOpen(true);
      flush();
      await Promise.resolve();
      expect(mocks.refreshProgress).not.toHaveBeenCalled();
      expect(mocks.refreshFindings).not.toHaveBeenCalled();

      setOffline(false);
      flush();
      await Promise.resolve();
      expect(mocks.refreshProgress).toHaveBeenCalledExactlyOnceWith(appStore, mocks.client, "sess-1");
      expect(mocks.refreshFindings).toHaveBeenCalledExactlyOnceWith(appStore, mocks.client, "sess-1");

      setOpen(false);
      flush();
      setSessionId("sess-2");
      flush();
      await Promise.resolve();
      expect(mocks.refreshProgress).toHaveBeenCalledTimes(1);
      expect(mocks.refreshFindings).toHaveBeenCalledTimes(1);
    } finally {
      dispose();
    }
  });
});
