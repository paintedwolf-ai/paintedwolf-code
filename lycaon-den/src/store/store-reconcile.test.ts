import { createEffect, createRoot, createStore, flush } from "solid-js";
import { describe, expect, it } from "vitest";
import type { Message } from "../api/types.ts";
import {
  emptyTranscriptWindow,
  installTailWindow,
  materializeTranscriptWindow,
  presentedOrdSpan,
} from "../chat/transcript/layout/transcript-window.ts";
import { createShellStore } from "./shell-store.ts";
import { reconcileStoreSlot, reconcileTranscriptWindow } from "./store-reconcile.ts";

function msg(id: string, ord: number, content: string, seq = ord): Message {
  return {
    id,
    ord,
    seq,
    role: "assistant",
    origin: "model",
    authority: "none",
    trust_tier: "trusted",
    content,
    status: "complete",
    created_at: `t${ord}`,
  };
}

describe("store-reconcile", () => {
  it("reconciles keyed objects in place without aliasing caller-owned fixtures across stores", () => {
    const fixture = { id: "s1", mode: "ask", title: "Initial" };
    const [stateA, setStateA] = createStore<{ session?: typeof fixture }>({});
    const [stateB, setStateB] = createStore<{ session?: typeof fixture }>({});

    setStateA((draft) => { reconcileStoreSlot(draft, "session", fixture, "id"); });
    flush();
    const proxyBefore = stateA.session;
    setStateA((draft) => {
      reconcileStoreSlot(draft, "session", { ...fixture, mode: "agent" }, "id");
    });
    flush();

    expect(stateA.session).toBe(proxyBefore);
    expect(stateA.session?.mode).toBe("agent");
    expect(fixture.mode).toBe("ask");

    setStateB((draft) => { reconcileStoreSlot(draft, "session", fixture, "id"); });
    flush();
    expect(stateB.session?.mode).toBe("ask");
  });

  it("replaces keyed objects when identity changes", () => {
    const [state, setState] = createStore<{ session?: { id: string; title: string } }>({});
    setState((draft) => {
      reconcileStoreSlot(draft, "session", { id: "s1", title: "First" }, "id");
    });
    flush();
    setState((draft) => {
      reconcileStoreSlot(draft, "session", { id: "s2", title: "Second" }, "id");
    });
    flush();
    expect(state.session).toEqual({ id: "s2", title: "Second" });
  });

  it("advances transcript.revision and invalidates cached window derivations on in-place reconcile", () => {
    const [state, setState] = createStore({ transcript: emptyTranscriptWindow() });
    const observedRevisions: Array<number | undefined> = [];
    const dispose = createRoot((d) => {
      createEffect(
        () => state.transcript.revision,
        (rev) => { observedRevisions.push(rev); },
      );
      return d;
    });
    try {
      flush();
      const windowProxy = state.transcript;
      const first = installTailWindow(emptyTranscriptWindow(), {
        messages: [msg("m1", 1, "one")],
        hasMoreBefore: false,
        hasMoreAfter: false,
      }, { resetPages: true });
      setState((draft) => { reconcileTranscriptWindow(draft.transcript, first); });
      flush();

      expect(state.transcript).toBe(windowProxy);
      expect(materializeTranscriptWindow(state.transcript).map((m) => m.id)).toEqual(["m1"]);
      expect(presentedOrdSpan(state.transcript)).toEqual({ firstOrd: 1, lastOrd: 1 });

      const second = installTailWindow(emptyTranscriptWindow(), {
        messages: [msg("m1", 1, "one"), msg("m2", 2, "two")],
        hasMoreBefore: false,
        hasMoreAfter: false,
      }, { resetPages: true });
      setState((draft) => { reconcileTranscriptWindow(draft.transcript, second); });
      flush();

      expect(state.transcript).toBe(windowProxy);
      expect(materializeTranscriptWindow(state.transcript).map((m) => m.id)).toEqual(["m1", "m2"]);
      expect(presentedOrdSpan(state.transcript)).toEqual({ firstOrd: 1, lastOrd: 2 });
      expect(observedRevisions.length).toBe(3);

      // Snapshot restore preserves revision while still invalidating cached derivations.
      setState((draft) => { reconcileTranscriptWindow(draft.transcript, first, true); });
      flush();
      expect(state.transcript.revision).toBeUndefined();
      expect(materializeTranscriptWindow(state.transcript).map((m) => m.id)).toEqual(["m1"]);
      expect(presentedOrdSpan(state.transcript)).toEqual({ firstOrd: 1, lastOrd: 1 });
    } finally {
      dispose();
    }
  });

  it("notifies shell foreground subscribers on same-project session switches", () => {
    const shell = createShellStore("connected");
    const seen: Array<string | null> = [];
    const dispose = createRoot((d) => {
      createEffect(
        () => shell.state.foreground?.sessionId ?? null,
        (sid) => { seen.push(sid); },
      );
      return d;
    });
    try {
      flush();
      shell.commitStageScope({ projectId: "p1", sessionId: "s1" });
      flush();
      shell.commitStageScope({ projectId: "p1", sessionId: "s2" });
      flush();
      expect(seen).toEqual([null, "s1", "s2"]);
    } finally {
      dispose();
    }
  });
});
