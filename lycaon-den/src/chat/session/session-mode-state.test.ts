import { createEffect, createRoot, flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { Session } from "../../api/types.ts";
import { syncChatPrefsFromSnapshot } from "../../settings/chat/chat-prefs.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { resetAppStateSnapshotForTests } from "../../store/app-state-snapshot.ts";
import { emptyTranscriptWindow } from "../transcript/layout/transcript-window.ts";
import { clearSessionChatCacheForTests, getSessionChatCache, putSessionChatCache } from "./session-chat-cache.ts";
import {
  beginSessionModeAdmission,
  captureInitialSessionMode,
  rebaseSessionModeIntents,
  sessionModeView,
  setDraftSessionMode,
  setSessionModeUpgrade,
  settleSessionModeIntent,
} from "./session-mode-state.ts";

const root: Session = {
  id: "root", root_session_id: "root", project_id: "project", owner_person_id: "person",
  posture: "build", mode: "ask", started: false, status: "idle",
  created_at: "t", activity_at: "t", updated_at: "t",
};

function fixture(session = root) {
  const state = { currentSession: session };
  const applySessionMode = vi.fn<AppStore["actions"]["applySessionMode"]>((sessionId, projection) => {
    if (sessionId !== state.currentSession.id) return;
    state.currentSession = { ...state.currentSession, ...projection };
    settleSessionModeIntent(actions, state.currentSession);
  });
  const actions = { applySessionMode };
  return { store: { state, actions }, applySessionMode };
}

beforeEach(() => {
  resetAppStateSnapshotForTests();
  syncChatPrefsFromSnapshot();
  flush();
});
afterEach(clearSessionChatCacheForTests);

describe("session mode state", () => {
  it("holds the draft while overlapping admissions are pending in the same turn", () => {
    const { store } = fixture();
    captureInitialSessionMode(store, root.id);
    setDraftSessionMode(store, root.id, "ask");
    expect(sessionModeView(store, root.id).mode).toBe("ask");

    const first = beginSessionModeAdmission(store, root.id);
    const second = beginSessionModeAdmission(store, root.id, "agent");
    expect(first.mode).toBe("ask");
    expect(second.mode).toBe("ask");
    setDraftSessionMode(store, root.id, "agent");
    first.finish();
    expect(sessionModeView(store, root.id)).toMatchObject({ mode: "ask", admissionPending: true });

    second.finish();
    setDraftSessionMode(store, root.id, "agent");
    expect(sessionModeView(store, root.id)).toMatchObject({ mode: "agent", admissionPending: false });
  });

  it("preserves the draft across a rebase and fences an obsolete completion", () => {
    const { store } = fixture();
    setDraftSessionMode(store, root.id, "ask");
    const previous = beginSessionModeAdmission(store, root.id);

    rebaseSessionModeIntents(store.actions);
    expect(sessionModeView(store, root.id)).toMatchObject({ mode: "ask", admissionPending: false });
    const current = beginSessionModeAdmission(store, root.id);
    previous.finish();
    expect(current.mode).toBe("ask");
    expect(sessionModeView(store, root.id).admissionPending).toBe(true);
    current.finish();
    expect(sessionModeView(store, root.id).admissionPending).toBe(false);
  });

  it("reads upgrade phases immediately and confirms the root and its real cached descendant", () => {
    const { store, applySessionMode } = fixture({ ...root, started: true });
    const child: Session = { ...root, id: "worker", parent_session_id: root.id, started: true };
    const scope = { projectId: child.project_id, sessionId: child.id };
    putSessionChatCache({
      scope, touchedAt: 1, session: child, transcript: emptyTranscriptWindow(), messages: [],
      transcriptWatermark: 0, turnClocks: [], turnLoads: [], workers: [], workerTranscripts: {},
      workflowRuns: [], workflowCatalog: [], blueprints: [], pendingCheckpoints: [],
    });

    setSessionModeUpgrade(store, root.id, "sending");
    expect(sessionModeView(store, root.id)).toMatchObject({ mode: "ask", upgrade: "sending" });
    rebaseSessionModeIntents(store.actions);
    expect(sessionModeView(store, root.id)).toMatchObject({ mode: "ask", upgrade: "reconciling" });

    const admission = beginSessionModeAdmission(store, root.id);
    expect(admission.mode).toBe("agent");
    admission.confirm();
    expect(applySessionMode).toHaveBeenCalledExactlyOnceWith(root.id, { mode: "agent", started: true });
    expect(getSessionChatCache(scope)?.session.mode).toBe("agent");
    expect(sessionModeView(store, root.id)).toMatchObject({ mode: "agent", upgrade: undefined, show: false });
  });

  it("only invalidates reactive readers of the changed session intent", () => {
    const { store } = fixture();
    const active = vi.fn();
    const unrelated = vi.fn();
    const readActive = vi.fn(() => sessionModeView(store, root.id).mode);
    const readUnrelated = vi.fn(() => sessionModeView(store, "other").mode);
    const dispose = createRoot((dispose) => {
      createEffect(readActive, active);
      createEffect(readUnrelated, unrelated);
      return dispose;
    });

    try {
      flush();
      expect(active).toHaveBeenCalledTimes(1);
      expect(unrelated).toHaveBeenCalledTimes(1);
      readActive.mockClear();
      readUnrelated.mockClear();
      setDraftSessionMode(store, root.id, "ask");
      expect(sessionModeView(store, root.id).mode).toBe("ask");
      flush();

      expect(active).toHaveBeenLastCalledWith("ask", "agent");
      expect(readActive).toHaveBeenCalledTimes(1);
      expect(readUnrelated).not.toHaveBeenCalled();
    } finally {
      dispose();
    }
  });
});
