import { createEffect, createSignal, onCleanup, untrack } from "solid-js";
import { createCoalescedAsyncScheduler, type CoalescedAsyncScheduler } from "../store/coalesced-async.ts";
import { settingsScopeKey, type ResolvedSettingsScope } from "./settings-scope.ts";

/** A host value together with the scope it was read from. */
export type StoredSettings<T> = {
  scope: ResolvedSettingsScope;
  value: T;
  revision?: string;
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
  /** Writes to `request.scope` and reports its own errors. */
  save: (request: SettingsSaveRequest<T>) => Promise<SettingsSaveOutcome<T>>;
  delayMs?: number;
};

type ScopeDraft<T> = {
  readonly scope: ResolvedSettingsScope;
  readonly key: string;
  value: T;
  baseline: string;
  revision: string | undefined;
  /** Counts edits, so a reply can tell whether the text moved on. */
  version: number;
  /** The host refused this text; only another edit sends it again. */
  held: boolean;
  /** A newer revision stored elsewhere under this text; only the person decides between them. */
  foreign: { baseline: string; revision: string } | undefined;
  /** The stored value seen last, and the one a host reply has made obsolete since. */
  seen: string;
  obsolete: string | undefined;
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
  const edited = (draft: ScopeDraft<T>) => JSON.stringify(draft.value) !== draft.baseline;
  const needsSave = (draft: ScopeDraft<T>) =>
    !draft.held && !draft.foreign && edited(draft) &&
    (options.changed?.(draft.value, parse(draft.baseline)) ?? true);
  const current = () => {
    published();
    const scope = options.scope();
    return scope ? drafts.get(settingsScopeKey(scope)) : undefined;
  };

  const settle = (draft: ScopeDraft<T>, sentVersion: number, outcome: SettingsSaveOutcome<T>) => {
    const unchanged = draft.version === sentVersion;
    if (outcome.status === "failed") {
      if (unchanged) draft.held = true;
      return;
    }
    draft.obsolete = draft.seen;
    const baseline = JSON.stringify(outcome.value);
    if (outcome.status === "conflict" && !unchanged && outcome.revision !== undefined) {
      draft.foreign = { baseline, revision: outcome.revision };
      return;
    }
    draft.baseline = baseline;
    draft.revision = outcome.revision;
    draft.held = outcome.status === "conflict";
    if (outcome.status === "saved" && unchanged) draft.value = parse(draft.baseline);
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
    const sentVersion = draft.version;
    const sent = JSON.stringify(draft.value);
    const attempt = async () => write({
      scope: draft.scope,
      value: parse(sent),
      baseline: parse(draft.baseline),
      revision: draft.revision,
    });
    const run = attempt().then(
      (outcome) => {
        draft.running = undefined;
        settle(draft, sentVersion, outcome);
        publish();
        proceed(draft);
      },
      (error: unknown) => {
        draft.running = undefined;
        publish();
        proceed(draft);
        throw error;
      },
    );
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
    const baseline = JSON.stringify(stored.value);
    const seen = JSON.stringify([baseline, stored.revision]);
    const draft = drafts.get(key);
    if (!draft) {
      const created: ScopeDraft<T> = {
        scope: stored.scope,
        key,
        value: parse(baseline),
        baseline,
        revision: stored.revision,
        version: 0,
        held: false,
        foreign: undefined,
        seen,
        obsolete: undefined,
        running: undefined,
        scheduler: createCoalescedAsyncScheduler(() => saveWaiting(created), options.delayMs ?? 400),
      };
      drafts.set(key, created);
      publish();
      return;
    }
    draft.seen = seen;
    // The store can still hold what it held before the host answered the last save.
    if (draft.obsolete === seen) return;
    draft.obsolete = undefined;
    if (draft.baseline === baseline) {
      draft.revision = stored.revision;
      return;
    }
    const same = JSON.stringify(draft.value) === baseline;
    if (!same && (draft.running || edited(draft))) {
      // Unsaved text stays on the value it was made on. Where the host counts revisions,
      // a save replaces the whole value, so it waits for the person's decision.
      if (draft.running || stored.revision === undefined || draft.foreign?.baseline === baseline) return;
      draft.scheduler.cancel();
      draft.foreign = { baseline, revision: stored.revision };
      publish();
      return;
    }
    draft.baseline = baseline;
    draft.revision = stored.revision;
    draft.held = false;
    draft.foreign = undefined;
    if (!same) draft.value = parse(baseline);
    publish();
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
      draft.baseline = draft.foreign.baseline;
      draft.revision = draft.foreign.revision;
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
        draft.baseline = draft.foreign.baseline;
        draft.revision = draft.foreign.revision;
        draft.foreign = undefined;
      }
      draft.value = parse(draft.baseline);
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
