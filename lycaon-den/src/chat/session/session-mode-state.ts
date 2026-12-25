import { createStore } from "solid-js";
import type { Session, SessionMode } from "../../api/types.ts";
import { chatPrefsReady, defaultSessionModePref } from "../../settings/chat/chat-prefs.ts";
import { peekArmWorkflow } from "../workflow/pending-arm.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { applyCachedSessionMode } from "./session-chat-cache.ts";
import { SESSION_MODE } from "../../api/vocab.generated.ts";

type SessionModeStore = {
  state: Pick<AppStore["state"], "currentSession">;
  actions: Pick<AppStore["actions"], "applySessionMode">;
};

type UpgradePhase = "sending" | "reconciling";
type ModeIntent = {
  initial?: SessionMode;
  draft?: SessionMode;
  admission?: { mode: SessionMode; count: number; token: symbol };
  upgrade?: UpgradePhase;
};

function createModeIntents() {
  const current = new Map<string, ModeIntent>();
  const [revisions, publish] = createStore<Record<string, symbol>>(Object.create(null));
  return {
    current,
    observe(sessionId: string): ModeIntent | undefined {
      // Each view invalidates only when its own intent changes.
      void revisions[sessionId];
      return current.get(sessionId);
    },
    set(sessionId: string, intent: ModeIntent | undefined): void {
      // Admissions and their completion handles share the same-turn intent.
      if (intent) current.set(sessionId, intent);
      else if (!current.delete(sessionId)) return;
      publish(revision => {
        if (intent) revision[sessionId] = Symbol();
        else delete revision[sessionId];
      });
    },
  };
}

const intentsByStore = new WeakMap<object, ReturnType<typeof createModeIntents>>();

function modeIntents(context: object) {
  let intents = intentsByStore.get(context);
  if (!intents) {
    intents = createModeIntents();
    intentsByStore.set(context, intents);
  }
  return intents;
}

function rootSessionFor(appStore: SessionModeStore, sessionId: string): Session | undefined {
  const session = appStore.state.currentSession;
  return session?.id === sessionId && !session.parent_session_id ? session : undefined;
}

function defaultModeFor(sessionId: string): SessionMode {
  return peekArmWorkflow(sessionId)?.requires_agent ? "agent" : defaultSessionModePref();
}

export function captureInitialSessionMode(appStore: SessionModeStore, sessionId: string): void {
  const session = rootSessionFor(appStore, sessionId);
  const intents = modeIntents(appStore.actions);
  const entry = intents.current.get(sessionId);
  if (!chatPrefsReady() || !session || session.started || entry?.initial) return;
  intents.set(sessionId, { ...entry, initial: defaultModeFor(sessionId) });
}

export function sessionModeView(appStore: SessionModeStore, sessionId: string) {
  const session = rootSessionFor(appStore, sessionId);
  const intents = modeIntents(appStore.actions);
  const intent = intents.observe(sessionId);
  const started = session?.started === true;
  const admission = intent?.admission;
  const confirmed = session?.mode;
  const upgrade = started && confirmed === SESSION_MODE.ASK ? intent?.upgrade : undefined;
  const mode = !session || started
    ? confirmed
    : admission?.mode ?? intent?.draft ?? intent?.initial ?? (chatPrefsReady() ? defaultModeFor(sessionId) : undefined);
  return {
    mode,
    started,
    admissionPending: admission !== undefined,
    upgrade,
    show: session !== undefined && mode !== undefined &&
      (mode === "ask" || !started),
    workflowNeedsAgent: mode === "ask" && !upgrade,
  };
}

export function setDraftSessionMode(appStore: SessionModeStore, sessionId: string, mode: SessionMode): void {
  const intents = modeIntents(appStore.actions);
  const view = sessionModeView(appStore, sessionId);
  if (!view.show || view.started || view.admissionPending) return;
  intents.set(sessionId, { ...intents.current.get(sessionId), draft: mode });
}

export function beginSessionModeAdmission(appStore: SessionModeStore, sessionId: string, explicit?: SessionMode) {
  const intents = modeIntents(appStore.actions);
  const session = rootSessionFor(appStore, sessionId);
  const entry = intents.current.get(sessionId);
  if (entry?.upgrade) return {
    mode: "agent" as const,
    confirm: () => confirmSessionModeAdmission(appStore, sessionId, "agent"),
    finish() {},
  };
  const mode = entry?.admission?.mode ?? explicit ?? sessionModeView(appStore, sessionId).mode ?? session?.mode;
  if (!session || session.started || mode === undefined) return {
    mode: explicit,
    confirm: () => confirmSessionModeAdmission(appStore, sessionId, explicit),
    finish() {},
  };
  const token = entry?.admission?.token ?? Symbol();
  intents.set(sessionId, {
    ...entry,
    initial: entry?.initial ?? mode,
    admission: { mode, count: (entry?.admission?.count ?? 0) + 1, token },
  });
  return {
    mode,
    confirm: () => confirmSessionModeAdmission(appStore, sessionId, mode),
    finish() {
      const current = intents.current.get(sessionId);
      if (current?.admission?.token !== token) return;
      const { count } = current.admission;
      intents.set(sessionId, {
        ...current,
        admission: count > 1 ? { mode, count: count - 1, token } : undefined,
      });
    },
  };
}

export function setSessionModeUpgrade(appStore: SessionModeStore, sessionId: string, upgrade: UpgradePhase | undefined) {
  const intents = modeIntents(appStore.actions);
  intents.set(sessionId, { ...intents.current.get(sessionId), upgrade });
}

export function settleSessionModeIntent(context: object, session: { id: string; mode?: SessionMode; started?: boolean }) {
  const intents = modeIntents(context);
  const current = intents.current.get(session.id);
  if (!session.started || !current) return;
  intents.set(session.id, session.mode === SESSION_MODE.AGENT
    ? undefined
    : { upgrade: current.upgrade });
}

export function rebaseSessionModeIntents(context: object): void {
  const intents = intentsByStore.get(context);
  if (!intents) return;
  for (const [sessionId, intent] of intents.current) {
    if (!intent.initial && !intent.draft && !intent.upgrade) {
      intents.set(sessionId, undefined);
    } else if (intent.admission || intent.upgrade === "sending") {
      intents.set(sessionId, {
        initial: intent.initial,
        draft: intent.draft,
        upgrade: intent.upgrade ? "reconciling" : undefined,
      });
    }
  }
}

export function confirmSessionModeAdmission(appStore: SessionModeStore, sessionId: string, mode: SessionMode | undefined) {
  if (!mode) return;
  const projection = { mode, started: true };
  applyCachedSessionMode(sessionId, projection);
  appStore.actions.applySessionMode(sessionId, projection);
}
