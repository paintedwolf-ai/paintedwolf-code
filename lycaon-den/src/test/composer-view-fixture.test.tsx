import { createSignal, flush } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import { render } from "@solidjs/testing-library";
import { appStateStorageSliceKey } from "../../shared/app-state-storage.ts";
import { loadAppState } from "../platform/persistence/app-state.ts";
import { appStateUnwritten } from "../store/app-state-snapshot.ts";
import {
  Composer,
  sendDraft,
  teardownComposerViewFixture,
  typeDraft,
} from "./composer-view-fixture.tsx";

function withoutLocalStorage(run: () => Promise<void>): Promise<void> {
  const descriptor = Object.getOwnPropertyDescriptor(globalThis, "localStorage");
  Object.defineProperty(globalThis, "localStorage", {
    configurable: true,
    value: undefined,
  });
  return run().finally(() => {
    if (descriptor) {
      Object.defineProperty(globalThis, "localStorage", descriptor);
    }
  });
}

describe("composer-view-fixture teardown", () => {
  it("flushes debounced draft writes before teardown and runs no writes after", async () => {
    vi.useFakeTimers();
    try {
      const { getByTestId } = render(() => (
        <Composer
          sidecarStatus="connected"
          projectId="proj-1"
          sessionId="sess-draft"
          onSend={vi.fn()}
        />
      ));
      const input = getByTestId("chat-composer") as HTMLTextAreaElement;
      typeDraft(input, "persist before teardown");

      await teardownComposerViewFixture();

      expect(appStateUnwritten("composerDrafts")).toBe(false);
      expect((await loadAppState()).composerDrafts).toEqual({
        "sess-draft": "persist before teardown",
      });

      await withoutLocalStorage(async () => {
        await vi.runAllTimersAsync();
        await Promise.resolve();
      });
    } finally {
      vi.useRealTimers();
    }
  });

  it("settles session-switch and submit deletions before storage teardown", async () => {
    vi.useFakeTimers();
    try {
      const draftsKey = appStateStorageSliceKey("composerDrafts");
      localStorage.setItem(draftsKey, JSON.stringify({ "sess-a": "stale" }));

      const [sessionId, setSessionId] = createSignal("sess-a");
      const { getByTestId } = render(() => (
        <Composer
          sidecarStatus="connected"
          projectId="proj-1"
          sessionId={sessionId()}
          onSend={vi.fn()}
        />
      ));
      const input = getByTestId("chat-composer") as HTMLTextAreaElement;
      await sendDraft(input, "ship it");

      setSessionId("sess-b");
      flush();
      setSessionId("sess-a");
      flush();

      await teardownComposerViewFixture();

      expect(appStateUnwritten("composerDrafts")).toBe(false);
      expect(localStorage.getItem(draftsKey)).toBeNull();

      await withoutLocalStorage(async () => {
        await vi.runAllTimersAsync();
        await Promise.resolve();
      });
    } finally {
      vi.useRealTimers();
    }
  });
});
