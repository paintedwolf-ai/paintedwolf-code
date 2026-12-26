import { createEffect, createMemo, createSignal, untrack } from "solid-js";
import type { LycaonClient } from "../api/client.ts";
import { watchWindowExit } from "../platform/windows/watch-window-exit.ts";
import { structurallyEqual } from "../store/projection-store.ts";
import type { SettingsState, SettingsStore, SettingsStoreActions } from "../store/settings-store.ts";

const SAVE_DELAY_MS = 400;

type SettingsFormKind<T extends object, R> = {
  read: (state: SettingsState) => T | undefined;
  /** What the host can hold of a value: without rows that are still being filled in. */
  finished?: (value: T) => T;
  /** The host refuses changes until its file is repaired. */
  locked?: (state: SettingsState) => boolean;
  send: (client: LycaonClient, fields: Partial<T>, projectId: string | undefined) => Promise<R>;
  receive: (actions: SettingsStoreActions, answer: R) => void;
};

type SettingsForm<T extends object> = ReturnType<typeof createSettingsForm<T, unknown>>;

function fieldsOf<T extends object>(fields: Partial<T>): (keyof T)[] {
  return Object.keys(fields) as (keyof T)[];
}

/**
 * Declares settings that save themselves. The edits belong to the settings store, not to the page
 * that shows them: leaving the page neither drops an edit nor starts a second save beside the first.
 */
export function defineSettingsForm<T extends object, R>(kind: SettingsFormKind<T, R>) {
  const forms = new WeakMap<SettingsStore, SettingsForm<T>>();
  return (store: SettingsStore): SettingsForm<T> => {
    let form = forms.get(store);
    if (!form) {
      form = createSettingsForm(kind, store);
      forms.set(store, form);
    }
    return form;
  };
}

function createSettingsForm<T extends object, R>(kind: SettingsFormKind<T, R>, store: SettingsStore) {
  const finished = kind.finished ?? ((value: T) => value);
  /** Laid over the host's values field by field. */
  let edits: Partial<T> = {};
  /** What the host last accepted for a field that is still being edited. */
  let accepted: Partial<T> = {};
  /** Sent without an answer, so the host may hold either value. */
  const unanswered = new Set<keyof T>();
  let client: LycaonClient | undefined;
  let due = false;
  let timer: ReturnType<typeof setTimeout> | undefined;
  let inFlight: Promise<void> | undefined;
  let stopWatchingExit: (() => void) | undefined;
  const [version, bump] = createSignal(0);
  const [saving, setSaving] = createSignal(false);

  const host = () => kind.read(store.state);
  const ready = () => host() !== undefined && !kind.locked?.(store.state);

  const setEdits = (next: Partial<T>) => {
    edits = next;
    bump((value) => value + 1);
  };
  const dropEdits = (keys: readonly (keyof T)[]) => {
    const next = { ...edits };
    for (const key of keys) {
      delete next[key];
      delete accepted[key];
    }
    setEdits(next);
  };
  const dropEditsTheHostHolds = () => {
    const current = host();
    dropEdits(fieldsOf(edits).filter((key) => !unanswered.has(key) && structurallyEqual(edits[key], current?.[key])));
  };
  const unsent = (): Partial<T> => {
    const current = host();
    if (!current) return {};
    const wanted = finished({ ...current, ...edits });
    const held = finished(current);
    const fields: Partial<T> = {};
    for (const key of fieldsOf(edits)) {
      const known = structurallyEqual(wanted[key], held[key]) ||
        (key in accepted && structurallyEqual(wanted[key], accepted[key]));
      if (unanswered.has(key) || !known) fields[key] = wanted[key];
    }
    return fields;
  };

  const clearTimer = () => {
    clearTimeout(timer);
    timer = undefined;
  };
  const schedule = () => {
    due = true;
    stopWatchingExit ??= watchWindowExit(save);
    if (!inFlight) timer ??= setTimeout(() => void save(), SAVE_DELAY_MS);
  };
  const rest = () => {
    due = false;
    stopWatchingExit?.();
    stopWatchingExit = undefined;
  };

  const transmit = async (connected: LycaonClient, fields: Partial<T>) => {
    let settle!: () => void;
    inFlight = new Promise((resolve) => { settle = resolve; });
    due = false;
    setSaving(true);
    store.actions.setError(undefined);
    for (const key of fieldsOf(fields)) unanswered.add(key);
    try {
      const answer = await kind.send(connected, fields, store.projectId);
      for (const key of fieldsOf(fields)) unanswered.delete(key);
      accepted = { ...accepted, ...fields };
      // Together with the answer: the older host value never shows in between.
      dropEdits(fieldsOf(fields).filter((key) => structurallyEqual(edits[key], fields[key])));
      kind.receive(store.actions, answer);
      dropEditsTheHostHolds();
    } finally {
      inFlight = undefined;
      setSaving(false);
      settle();
      if (due) schedule();
      else rest();
    }
  };

  /** Sends what is still unsent. A save that failed waits for the next edit or visit. */
  async function save(): Promise<void> {
    while (inFlight) await inFlight;
    clearTimer();
    if (!due || !client || !ready()) return;
    const fields = unsent();
    if (fieldsOf(fields).length === 0) {
      rest();
      return;
    }
    try {
      await transmit(client, fields);
    } catch (error) {
      store.actions.setError(error instanceof Error ? error.message : String(error));
    }
  }

  const lay = (connected: LycaonClient, fields: Partial<T>) => {
    client = connected;
    setEdits({ ...edits, ...fields });
    dropEditsTheHostHolds();
  };

  return {
    ready,
    saving,
    value: (): T | undefined => {
      version();
      const current = host();
      return current ? { ...current, ...edits } : undefined;
    },
    dirty: () => {
      version();
      return fieldsOf(unsent()).length > 0;
    },
    edit(connected: LycaonClient, fields: Partial<T>) {
      lay(connected, fields);
      schedule();
    },
    /** Sends at once and rejects when the host refuses, in which case the fields are taken back. */
    async submit(connected: LycaonClient, fields: Partial<T>): Promise<void> {
      lay(connected, fields);
      while (inFlight) await inFlight;
      clearTimer();
      const all = unsent();
      if (fieldsOf(all).length === 0) {
        rest();
        return;
      }
      try {
        await transmit(connected, all);
      } catch (error) {
        dropEdits(fieldsOf(fields).filter((key) => structurallyEqual(edits[key], fields[key])));
        throw error;
      }
    },
    resume(connected: LycaonClient) {
      client = connected;
      if (fieldsOf(unsent()).length > 0) schedule();
    },
  };
}

/** Shows the form of a store on a page and picks up what an earlier visit could not save. */
export function useSettingsForm<T extends object>(
  formOf: (store: SettingsStore) => SettingsForm<T>,
  on: { readonly client: LycaonClient; readonly settingsStore: SettingsStore },
) {
  const form = createMemo(() => formOf(on.settingsStore));
  createEffect(() => [form(), on.client, form().ready()] as const, ([shown, client, ready]) => {
    if (ready) untrack(() => shown.resume(client), false);
  });
  return {
    value: createMemo(() => form().value()),
    dirty: () => form().dirty(),
    saving: () => form().saving(),
    edit: (fields: Partial<T>) => form().edit(on.client, fields),
    submit: (fields: Partial<T>) => form().submit(on.client, fields),
  };
}
