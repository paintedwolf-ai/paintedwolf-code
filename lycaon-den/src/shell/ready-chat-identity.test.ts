import { createMemo, createRoot, createSignal, flush } from "solid-js";
import { describe, expect, it } from "vitest";
import { stabilizeActiveChat, type ActiveChat } from "./stage-scope.ts";

describe("stabilizeActiveChat", () => {
  it("reuses the same object when ids are unchanged", () => {
    const fixture = createRoot((dispose) => {
      const [tick, setTick] = createSignal(0);
      const readyChat = createMemo((prev: ActiveChat | null | undefined) => {
        tick();
        return stabilizeActiveChat(prev, "proj-a", "sess-a", true);
      });
      return { readyChat, setTick, dispose };
    });
    try {
      const first = fixture.readyChat();
      flush(() => fixture.setTick(1));
      expect(fixture.readyChat()).toBe(first);
    } finally {
      fixture.dispose();
    }
  });

  it("allocates a new object when the session id changes", () => {
    const fixture = createRoot((dispose) => {
      const [sessionId, setSessionId] = createSignal("sess-a");
      const readyChat = createMemo((prev: ActiveChat | null | undefined) =>
        stabilizeActiveChat(prev, "proj-a", sessionId(), true),
      );
      return { readyChat, setSessionId, dispose };
    });
    try {
      const first = fixture.readyChat();
      flush(() => fixture.setSessionId("sess-b"));
      const second = fixture.readyChat();
      expect(second).not.toBe(first);
      expect(second).toEqual({ projectId: "proj-a", sessionId: "sess-b" });
    } finally {
      fixture.dispose();
    }
  });

  it("returns null when not ready", () => {
    expect(stabilizeActiveChat(null, "proj-a", "sess-a", false)).toBeNull();
  });
});
