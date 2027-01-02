import { createEffect, createSignal, onCleanup, untrack } from "solid-js";
import { createCoalescedAsyncScheduler, type CoalescedAsyncScheduler } from "../store/coalesced-async.ts";
import { settingsScopeKey, type ResolvedSettingsScope } from "./settings-scope.ts";

/** A host value together with the scope it was read from. */
export type StoredSettings<T> = {
  scope: ResolvedSettingsScope;
  value: T;
  revision?: string;
  /** Counts the host reads of this setting, so an equal value read anew is known as new. */
  read: number;
};

export type SettingsSaveRequest<T> = {
  readonly scope: ResolvedSettingsScope;
  readonly value: T;
  /** The host value the edit was made on. */
  readonly baseline: T;
  readonly revision?: string;
};

export type SettingsSaveOutcome<T> =
  | { status: "saved"; value: T; revision?: string }
  /** Another writer was first; `value` is what the host holds now. */
  | { status: "conflict"; value: T; revision?: string }
  | { status: "failed" };

type Options<T> = {
  /** The scope on screen; undefined while it cannot be resolved. */
  scope: () => ResolvedSettingsScope | undefined;
  stored: () => StoredSettings<T> | undefined;
  /** Whether an edit has anything to send. Defaults to any difference. */
  changed?: (value: T, baseline: T) => boolean;
  /**
   * Moves the edits made between `from` and `value` onto `onto`. For hosts that store
   * fields one by one; without it the value is one piece and an edit replaces all of it.
   */
  rebase?: (value: T, from: T, onto: T) => T;
  /** Writes to `request.scope` and reports its own errors. */
  save: (request: SettingsSaveRequest<T>) => Promise<SettingsSaveOutcome<T>>;
  delayMs?: number;
};

/** A host value as compared and stored: its JSON and the revision it came with. */
type Snapshot = { readonly json: string; readonly revision: string | undefined };

/** A snapshot as the store holds it. */
type StoredSnapshot = Snapshot & { readonly read: number };

type ScopeDraft<T> = {
  readonly scope: ResolvedSettingsScope;
  readonly key: string;
  value: T;
  /** The host value the text was made on. */
  base: Snapshot;
  /** Counts edits, so a reply can tell whether the text moved on. */
  version: number;
  /** The host refused this text; only another edit sends it again. */
  held: boolean;
  /** A newer revision stored elsewhere under this text; only the person decides between them. */
  foreign: Snapshot | undefined;
  /** The stored value that arrived last. While a save runs it only waits here. */
  latest: StoredSnapshot;
  /** What was stored when the last answered save started; the answer is newer until the host is read again. */
  obsolete: StoredSnapshot | undefined;
  running: Promise<unknown> | undefined;
  readonly scheduler: CoalescedAsyncScheduler;
};

/**
 * A self-saving settings draft. Each scope has its own text, baseline, running
 * save and waiting save, so work for one project never touches another.
 */
export function createSettingsDraft<T>(options: Options<T>) {
  const drafts = new Map<string, ScopeDraft<T>>();
  const [published, setPublished] = createSignal(0);
  let activeKey: string | undefined;
  /** The project is not in the list, or not yet: its draft waits, neither left nor saved. */
  let unresolved = false;
  let disposed = false;
  const publish = () => { setPublished((count) => count + 1); };

  const parse = (json: string) => JSON.parse(json) as T;
  const sameSnapshot = (a: Snapshot | undefined, b: Snapshot) =>
    a?.json === b.json && a.revision === b.revision;
  const sameStored = (a: StoredSnapshot | undefined, b: StoredSnapshot) =>
    a?.read === b.read && sameSnapshot(a, b);
  const edited = (draft: ScopeDraft<T>) => JSON.stringify(draft.value) !== draft.base.json;
  const needsSave = (draft: ScopeDraft<T>) =>
    !draft.held && !draft.foreign && edited(draft) &&
    (options.changed?.(draft.value, parse(draft.base.json)) ?? true);
  const current = () => {
    published();
    const scope = options.scope();
    return scope ? drafts.get(settingsScopeKey(scope)) : undefined;
  };

  /**
   * Puts the text on a newer host value, or leaves the choice to the person where both are
   * whole values. Returns whether the draft changed.
   */
  const advance = (draft: ScopeDraft<T>, next: Snapshot): boolean => {
    const text = JSON.stringify(draft.value);
    if (draft.base.json === next.json) {
      if (draft.foreign) draft.held = false;
      else if (sameSnapshot(draft.base, next)) return false;
    } else if (text === draft.base.json || text === next.json) {
      draft.value = parse(next.json);
      draft.held = false;
    } else if (options.rebase && !draft.foreign) {
      draft.value = options.rebase(draft.value, parse(draft.base.json), parse(next.json));
    } else {
      // Without revisions the text stays on the value it was made on.
      if (next.revision === undefined || sameSnapshot(draft.foreign, next)) return false;
      draft.foreign = next;
      return true;
    }
    draft.base = next;
    draft.foreign = undefined;
    return true;
  };

  /** Takes over what the host answered to a save that sent `sent`. */
  const settle = (
    draft: ScopeDraft<T>,
    sent: { json: string; version: number },
    outcome: SettingsSaveOutcome<T>,
  ) => {
    const unchanged = draft.version === sent.version;
    if (outcome.status === "failed") {
      if (unchanged) draft.held = true;
      return;
    }
    const answer: Snapshot = { json: JSON.stringify(outcome.value), revision: outcome.revision };
    if (outcome.status === "conflict") {
      draft.held = JSON.stringify(draft.value) !== answer.json;
      if (draft.held && answer.revision !== undefined) {
        draft.foreign = answer;
        return;
      }
      draft.foreign = undefined;
    } else {
      draft.held = false;
      if (unchanged) draft.value = parse(answer.json);
      else if (options.rebase) draft.value = options.rebase(draft.value, parse(sent.json), parse(answer.json));
    }
    draft.base = answer;
  };

  /** Saves what is left, at once when nobody looks at the scope any more. */
  const proceed = (draft: ScopeDraft<T>) => {
    if (draft.running) return;
    const onScreen = !disposed && draft.key === activeKey;
    if (needsSave(draft)) {
      if (!onScreen) void saveWaiting(draft);
      else if (!unresolved) draft.scheduler.schedule();
    } else if (!onScreen && !edited(draft)) {
      drafts.delete(draft.key);
    }
  };

  const perform = (
    draft: ScopeDraft<T>,
    write: (request: SettingsSaveRequest<T>) => Promise<SettingsSaveOutcome<T>>,
  ): Promise<void> => {
    draft.scheduler.cancel();
    const sent = { json: JSON.stringify(draft.value), version: draft.version };
    const storedAtStart = draft.latest;
    const attempt = async () => untrack(() => write({
      scope: draft.scope,
      value: parse(sent.json),
      baseline: parse(draft.base.json),
      revision: draft.base.revision,
    }));
    const finish = (outcome?: SettingsSaveOutcome<T>) => {
      draft.running = undefined;
      if (outcome) settle(draft, sent, outcome);
      if (!sameStored(storedAtStart, draft.latest)) {
        draft.obsolete = undefined;
        advance(draft, draft.latest);
      } else if (outcome && outcome.status !== "failed") {
        draft.obsolete = storedAtStart;
      }
      publish();
      proceed(draft);
    };
    const run = attempt().then(finish, (error: unknown) => {
      finish();
      throw error;
    });
    draft.running = run.catch(() => undefined);
    publish();
    return run;
  };

  const saveWaiting = async (draft: ScopeDraft<T>) => {
    if (draft.running || !needsSave(draft)) return;
    await perform(draft, async (request) => {
      try {
        return await options.save(request);
      } catch {
        return { status: "failed" };
      }
    });
  };

  const receive = (stored: StoredSettings<T>) => {
    const key = settingsScopeKey(stored.scope);
    const next: StoredSnapshot = { json: JSON.stringify(stored.value), revision: stored.revision, read: stored.read };
    const draft = drafts.get(key);
    if (!draft) {
      const created: ScopeDraft<T> = {
        scope: stored.scope,
        key,
        value: parse(next.json),
        base: next,
        version: 0,
        held: false,
        foreign: undefined,
        latest: next,
        obsolete: undefined,
        running: undefined,
        scheduler: createCoalescedAsyncScheduler(() => saveWaiting(created), options.delayMs ?? 400),
      };
      drafts.set(key, created);
      publish();
      return;
    }
    draft.latest = next;
    if (draft.running) return;
    // The store can still hold what it held before the host answered the last save.
    if (sameStored(draft.obsolete, next)) return;
    draft.obsolete = undefined;
    if (!advance(draft, next)) return;
    publish();
    proceed(draft);
  };

  createEffect(
    () => {
      const draft = current();
      const scope = options.scope();
      return {
        key: scope && settingsScopeKey(scope),
        stored: options.stored(),
        // A clean draft takes over a refresh that arrived while it had unsaved text.
        settled: !draft || (!draft.running && !edited(draft)),
      };
    },
    ({ key, stored }) => {
      const previous = activeKey === undefined ? undefined : drafts.get(activeKey);
      if (key === undefined) {
        unresolved = true;
        previous?.scheduler.cancel();
        return;
      }
      if (unresolved || key !== activeKey) {
        unresolved = false;
        activeKey = key;
        if (previous) {
          previous.scheduler.cancel();
          proceed(previous);
        }
      }
      if (stored && settingsScopeKey(stored.scope) === key) receive(stored);
    },
  );

  onCleanup(() => {
    disposed = true;
    for (const draft of [...drafts.values()]) {
      draft.scheduler.cancel();
      proceed(draft);
    }
  });

  return {
    /** The text of the scope on screen; undefined until its stored value arrived. */
    value: () => current()?.value,
    saving: () => current()?.running !== undefined,
    isActive: (scope: ResolvedSettingsScope) => settingsScopeKey(scope) === activeKey,
    /** Edits the scope on screen. Without a stored value there is nothing to edit yet. */
    set(next: T | ((previous: T) => T)) {
      const draft = untrack(current);
      if (!draft) return;
      draft.value = typeof next === "function"
        ? (next as (previous: T) => T)(draft.value)
        : next;
      draft.version += 1;
      draft.held = false;
      publish();
      if (draft.running || needsSave(draft)) draft.scheduler.schedule();
    },
    /** Whether the host holds a newer value than the one the unsaved text was made on. */
    changedElsewhere: () => {
      const draft = current();
      return draft !== undefined && !draft.running && draft.foreign !== undefined;
    },
    /** Saves the text on screen over the value stored elsewhere. */
    replaceForeign() {
      const draft = untrack(current);
      if (!draft?.foreign) return;
      draft.base = draft.foreign;
      draft.foreign = undefined;
      draft.held = false;
      publish();
      proceed(draft);
    },
    /** Drops the unsaved text of the scope on screen for the newest stored value. */
    discard() {
      const draft = untrack(current);
      if (!draft) return;
      draft.scheduler.cancel();
      if (draft.foreign) {
        draft.base = draft.foreign;
        draft.foreign = undefined;
      }
      draft.value = parse(draft.base.json);
      draft.version += 1;
      draft.held = false;
      publish();
    },
    /**
     * Runs one write in place of the waiting save, after any running one. A failure
     * rejects and leaves the waiting edit to be saved.
     */
    async write(write: (request: SettingsSaveRequest<T>) => Promise<{ value: T; revision?: string }>) {
      const draft = untrack(current);
      if (!draft) return;
      while (draft.running) await draft.running;
      await perform(draft, async (request) => ({ status: "saved", ...(await write(request)) }));
    },
  };
}
