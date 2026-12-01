import { createEffect, createMemo, createSignal, type Accessor } from "solid-js";

export const PRESENTATION_LOADING_GRACE_MS = 300;

/** Delays loading feedback for brief waits. */
export function createPresentationWaiting(pending: Accessor<boolean>): Accessor<boolean> {
  const isPending = createMemo(pending);
  const [waiting, setWaiting] = createSignal(false);
  createEffect(isPending, pending => {
    if (!pending) {
      setWaiting(false);
      return;
    }
    const timer = setTimeout(() => setWaiting(true), PRESENTATION_LOADING_GRACE_MS);
    return () => clearTimeout(timer);
  });
  return waiting;
}

export type PreparationNotice = {
  message: string;
  tone: "waiting" | "error";
};

/** What a participant reports beyond its readiness. */
export type ParticipantReport = {
  notice?: Accessor<PreparationNotice | null>;
  retry?: () => void;
  /** Names of the unsettled conditions inside this participant. */
  pending?: Accessor<readonly string[]>;
};

type Participant = ParticipantReport & {
  name: string;
  ready: Accessor<boolean>;
};

/** Tracks render dependencies outside the DOM. */
export function createPreparation() {
  // Descendants register while rendering so preparation counts them on its first frame.
  const participants = new Map<symbol, Participant>();
  const [revision, setRevision] = createSignal(0, { ownedWrite: true });
  const current = () => {
    revision();
    return participants.values();
  };
  const unsettled = () => [...current()].filter((item) => !item.ready());
  const ready = () => unsettled().length === 0;
  return {
    ready,
    empty: () => {
      revision();
      return participants.size === 0;
    },
    retryable: () => [...current()].some((item) => item.retry && item.notice?.()?.tone === "error"),
    retry() {
      for (const item of [...current()]) {
        if (item.notice?.()?.tone === "error") item.retry?.();
      }
    },
    /** Unsettled participants, as paths through the conditions they report. */
    pending: (): string[] => unsettled().flatMap((item) => {
      const inner = item.pending?.() ?? [];
      return inner.length > 0 ? inner.map((path) => `${item.name}/${path}`) : [item.name];
    }),
    notice: () => unsettled().map((item) => item.notice?.()).find((notice) => notice != null) ?? null,
    register(name: string, settled: Accessor<boolean>, report: ParticipantReport = {}) {
      const token = Symbol(name);
      participants.set(token, { ...report, name, ready: settled });
      setRevision((previous) => previous + 1);
      return () => {
        if (participants.delete(token)) setRevision((previous) => previous + 1);
      };
    },
  };
}

export type Preparation = ReturnType<typeof createPreparation>;

/** Allows only the latest attempt to commit. */
export function createPresentationIntent() {
  let generation = 0;
  let disposed = false;

  return {
    begin() {
      const attempt = ++generation;
      const current = () => !disposed && attempt === generation;
      return {
        current,
        commit(apply: () => void) {
          if (!current()) return false;
          apply();
          return true;
        },
      };
    },
    cancel() {
      generation++;
    },
    dispose() {
      disposed = true;
      generation++;
    },
  };
}

/** Retains the display until the current candidate publishes. */
export function createPresentation<T>() {
  const [displayed, setDisplayed] = createSignal<T>();
  const intent = createPresentationIntent();
  return {
    displayed,
    begin() {
      const candidate = intent.begin();
      return {
        publish: (value: T) => candidate.commit(() => setDisplayed(() => value)),
        /** Settles the candidate without replacing the displayed snapshot it matches. */
        retain: () => candidate.commit(() => {}),
      };
    },
    cancel: intent.cancel,
    dispose: intent.dispose,
  };
}
