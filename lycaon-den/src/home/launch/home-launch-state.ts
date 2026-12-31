import { createStore } from "solid-js";
import type { CompositionRecord, HostBinding, LaunchRecord } from "./home-launch-model.ts";
import { homeOutbox } from "./home-outbox.ts";

/** What currently keeps a launch from progressing, and how the person resolves it. */
export type LaunchBlocker =
  | { code: "engine_offline" }
  | { code: "transport_failed"; message: string }
  | { code: "host_outdated" }
  | { code: "destination_changed" }
  | { code: "attachments"; chips: string[] }
  | { code: "host_failed"; failure: string; resumable: boolean }
  | { code: "chat_failed" }
  | { code: "provider"; message: string }
  | { code: "send_refused"; message: string }
  | { code: "stopped" }
  | { code: "retired" }
  | { code: "unknown"; message: string };

export type LaunchStep =
  | "starting"
  | "creating"
  | "preparing"
  | "attaching"
  | "sending"
  | "sent";

/** Session-local progress; never persisted. */
export type LaunchRuntime = {
  step: LaunchStep;
  blocker?: LaunchBlocker;
  save: "pending" | "saved" | "failed";
  saveError?: string;
  /** Set while a transient stall has lasted long enough to mention. */
  slow?: boolean;
};

type State = {
  loaded: boolean;
  records: Record<string, LaunchRecord>;
  runtime: Record<string, LaunchRuntime>;
  knownHost?: HostBinding;
  foregroundLaunchId?: string;
};

export type CompositionContent = Pick<CompositionRecord, "text" | "mode" | "chips">;

export type CompositionSaveOutcome =
  | { status: "saved" }
  | { status: "refused"; stored: CompositionRecord }
  | { status: "superseded" };

export type PendingCompositionSave = {
  kind: "save";
  composition: CompositionRecord;
  base: CompositionContent | null;
  predecessor?: PendingCompositionSave;
  outcome?: CompositionSaveOutcome;
};

export type PendingCompositionClear = {
  kind: "clear";
  id?: string;
  maxRevision?: number;
  expected: CompositionContent | null;
  predecessor?: PendingCompositionSave;
  outcome?: CompositionSaveOutcome;
};

export type PendingCompositionWrite = PendingCompositionSave | PendingCompositionClear;

const [state, setState] = createStore<State>({ loaded: false, records: {}, runtime: {} });

export const launchStore = {
  state,
  setState,
  /** Launches removed in this window; persistence drops them from the shared manifest. */
  removedHere: new Set<string>(),
  pendingSubmissions: new Map<string, Promise<void>>(),
  submittedContent: new Map<string, Pick<CompositionRecord, "text" | "mode" | "chips">>(),
  takenCompositionBases: new Map<string, CompositionContent>(),
  failedStateFields: new Set<string>(),
  heldBytes: new Map<string, Blob>(),
  compositionToSave: undefined as PendingCompositionWrite | undefined,
  writeChain: Promise.resolve(),
  outbox: homeOutbox,
};
