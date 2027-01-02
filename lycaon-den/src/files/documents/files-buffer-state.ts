import type { FileBufferSource } from "./file-buffer-source.ts";
import { workerFileScope, type FileBufferKind } from "./project-files-buffer-kind.ts";
import { type ChatContentDocument } from "../../chat/transcript/content/chat-content-document.ts";
import { beginSourceNavigation } from "../../platform/navigation/source-navigation-intent.ts";
import { $PROXY, createSignal, createStore, getObserver, runWithOwner, type StoreSetter } from "solid-js";
import type { ProjectSourceReadResponse, SourceEncoding, WorkerWorkspaceChangeKind } from "../../api/types.ts";
import { type IndentInfo } from "../../components/source/editor/indent-detect.ts";
import type { EditorConfigProps } from "../../components/source/editor/editorconfig.ts";
import { type EolKind } from "../../components/source/editor/eol.ts";
import type { FormatSources } from "../../components/source/editor/format-settings.ts";
import { type FileBufferKey } from "../components/project-files-model.ts";
import type { FileVersionView } from "../history/file-version.ts";
import type { ContentNotice } from "../source/source-content-availability.ts";
import type { FileDocumentOpening } from "./file-document-opening.ts";
import type { WalkGroupStep } from "../walk/walk-model.ts";
import { type DiffsAddress } from "../review/diffs-address.ts";
import type { EditorEditingBlock } from "./editor-draft.ts";

let payloadGeneration = 0;
let openingIdentity = 0;

/** Typed lifecycle fault on an open worker document. */
export type WorkerFault = "replaced" | "cleared" | "gone" | "volume_unavailable";

export type FileBufferContent =
  | { state: "unloaded" }
  | { state: "source"; text: string; base: string }
  | { state: "document"; generation: number }
  | { state: "suspended"; generation: number };

export type BufferOpenIntent = "transient" | "permanent";

export type GitReviewSelection = { movement?: boolean; parent?: number };

export type FileDiffPreview = {
  version: FileVersionView;
  title?: string;
  detail?: string;
  notice?: ContentNotice;
  walkStep?: WalkGroupStep;
  walkSelection?: GitReviewSelection;
};

export type FileBuffer = FileBufferSource & {
  key: FileBufferKey;
  rootId: string;
  rootLabel: string;
  /** Physical workspace identity that resolved this buffer's checkout. */
  workspaceId?: string;
  /** Durable branch identity ("" for trunk/project folder, "worktree:<id>" for linked checkouts). */
  branchId?: string;
  /** Explicit checkout UUID addressing this buffer. */
  worktreeId?: string;
  /** Human-readable checkout label when disambiguating tabs. */
  checkoutLabel?: string;
  /** Live backing checkout was removed or replaced on disk; retained draft stays copyable/exportable. */
  checkoutUnavailable?: boolean;
  /** Host file identity, when available. */
  fileId: string | null;
  /** Root-relative slash path; non-file tabs have no source address. */
  path: string;
  name: string;
  editorParticipants?: number;
  editorResolving?: boolean;
  editorEditingBlock?: EditorEditingBlock | null;
  /** The host's last refusal of this window's edits; cleared by the next accepted delivery. */
  editorRefusal?: string | null;
  editorSynchronization?: "preserving" | "pending" | "accepted" | "error";
  editorOpening?: FileDocumentOpening;
  /** Host document identity for editable text. */
  documentId: string | null;
  documentRevision: number | null;
  /** Worker workspace key addressing this worker's own copy of the project. */
  workspaceKey?: string;
  /** Incarnation token of the worker workspace when resolved/loaded. */
  incarnation?: string;
  /** Human label for the worker workspace. */
  workerLabel?: string;
  /** Display prefix for Copy path ("", or "@label/" for non-primary roots). */
  workerDisplayPrefix?: string;
  /** Structured change kind in this worker workspace. */
  workerChange?: WorkerWorkspaceChangeKind;
  /** Previous path when workerChange is renamed. */
  workerRenamedFrom?: string;
  /** True when change status could not be computed for this worker workspace. */
  workerChangesUnavailable?: boolean;
  /** True when change status was observed for this worker file in a ready workspace. */
  workerChangeKnown?: boolean;
  /** Typed lifecycle fault on an open worker document. */
  workerFault?: WorkerFault | null;
  /** Scroll and emphasis target, cleared after presentation. */
  revealLine?: number | null;
  /** 1-based column paired with revealLine (quick-open `:line:col`). */
  revealColumn?: number | null;
  /** Inclusive end line when revealing a selection range. */
  revealEndLine?: number | null;
  /** Keyboard attention on presentation, cleared with the reveal target. */
  revealFocus?: boolean;
  /** Fold unchanged runs once the selected comparison loads. */
  condenseContext?: boolean;
  loading: boolean;
  loadError: string | null;
  /** Current-file presence established by the source read, independent of text hashes. */
  sourcePresent: boolean;
  /** The host document holds a draft for a path whose file left the disk. */
  absent?: boolean;
  deleted?: ProjectSourceReadResponse["deleted"];
  content: FileBufferContent;
  /** Monotonic identity stamped when a tab is opened; preserved across content suspension. */
  openingId?: number;
  payloadGeneration: number;
  /** Wire EOL restored on save. */
  eol: EolKind;
  /** EOL selected when baseSha256 was loaded or last saved. */
  baseEol: EolKind;
  /** Mixed endings were detected on load and will normalize on save. */
  mixedEol: boolean;
  /** Whether the base bytes contained mixed endings. */
  baseMixedEol: boolean;
  /** Indent detected from the loaded file; undefined ⇒ use prefs. */
  detectedIndent: IndentInfo | undefined;
  /** Session-only override from the status-bar chip menu. */
  indentOverride: IndentInfo | undefined;
  /** Resolved `.editorconfig` props for this path (undefined = none / pending). */
  editorConfig: EditorConfigProps | undefined;
  /** Every tool's formatting settings for this path (undefined = pending). */
  formatSources: FormatSources | undefined;
  baseSha256: string | null;
  sizeBytes: number;
  kind: FileBufferKind;
  mime: string | null;
  /** Host grammar bound to the path whose metadata was read. */
  language?: { path: string; name: string };
  mtime: string | null;
  overLimit: boolean;
  /** Exact UTF-8 or UTF-16 representation returned by the host read. */
  encoding: SourceEncoding | null;
  /** Write access reported by the host; null until loaded. */
  writable: boolean | null;
  /** Encoding label from an unsupported source read. */
  unsupportedEncodingDetected: string | null;
  dirty: boolean;
  /** Monotonic edit generation for rejecting stale completions. */
  editRevision: number;
  /** At most one preview tab per project. */
  preview: boolean;
  pinned: boolean;
  /** Host-reported mismatch between the saved base and disk. */
  diverged: boolean;
  /** Retained state holding an agent edit disk never received. */
  heldAgentVersionId: string | null;
  /** Error retained when closing the tab fails. */
  closeError: string | null;
  /** Immutable version rendered by the version editor. */
  diffPreview?: FileDiffPreview;
  /** Group step presented by this Walk page. */
  walkStep?: WalkGroupStep;
  /** Comparison this diffs page reads. */
  diffs?: DiffsAddress;
  walkGitSelection?: GitReviewSelection;
  chatContent?: ChatContentDocument;
  /** The evidence record a briefing page reads. */
  briefingRecordId?: string;
};

/** Explicit navigation takes precedence over background presentation changes. */
export type AimOrigin = "reader" | "presentation";

/** The checkout a workspace root resolved to in the latest published workspace. */
export type WorkspaceRootCheckout = {
  path: string;
  /** "" for the project folder, "worktree:<id>" for a worktree. */
  branchId: string;
  repoId?: string;
  worktreeId?: string;
};

export type ProjectFilesState = {
  /** Root checkout facts by root id; written only by `adoptFilesWorkspaceRoots`. */
  rootCheckouts: Record<string, WorkspaceRootCheckout>;
  order: FileBufferKey[];
  byKey: Record<FileBufferKey, FileBuffer>;
  /** The buffer the editor is presenting; moves only to one that has content. */
  activeKey: FileBufferKey | null;
  /** The buffer the reader asked for while it loads; the tab strip follows it. */
  pendingKey: FileBufferKey | null;
  /** Provenance of the current aim (`pendingKey ?? activeKey`). */
  aimOrigin: AimOrigin | null;
  /** Each admitted navigation, including another click on the same file. */
  aimRevision: number;
};

/** Fresh containers per project namespace. */
export function emptyFilesState(): ProjectFilesState {
  return { rootCheckouts: {}, order: [], byKey: {}, activeKey: null, pendingKey: null, aimOrigin: null, aimRevision: 0 };
}

/** Read-only stand-in for a project with no buffers yet. */
const EMPTY: ProjectFilesState = Object.freeze(emptyFilesState());

function createFilesStore(initial: ProjectFilesState) {
  const [store, mutate] = createStore(initial);
  let pending = false;
  let editing = false;
  const views = new WeakMap<object, object>();

  // Keep native property subscriptions while commands can read pending draft
  // changes, including a load that promoted its provisional key.
  function readCurrent<T>(read: () => T): T {
    if (!pending || editing || getObserver()) return read();
    let value!: T;
    runWithOwner(null, () => mutate(() => { value = read(); }));
    return value;
  }

  function currentView<T>(value: T): T {
    if (!value || typeof value !== "object" || !Reflect.get(value, $PROXY)) return value;
    const cached = views.get(value);
    if (cached) return cached as T;
    const view = new Proxy(value, {
      get(target, key, receiver) {
        return currentView(readCurrent(() => Reflect.get(target, key, receiver)));
      },
      has(target, key) {
        return readCurrent(() => Reflect.has(target, key));
      },
      ownKeys(target) {
        return readCurrent(() => Reflect.ownKeys(target));
      },
      getOwnPropertyDescriptor(target, key) {
        return readCurrent(() => Reflect.getOwnPropertyDescriptor(target, key));
      },
    });
    views.set(value, view);
    return view;
  }

  const write: StoreSetter<ProjectFilesState> = (update) => {
    const nested = editing;
    editing = true;
    try {
      mutate(update);
    } finally {
      editing = nested;
      if (!pending) {
        pending = true;
        queueMicrotask(() => { pending = false; });
      }
    }
  };
  return { state: currentView(store), write };
}

const projects = new Map<string, ReturnType<typeof createFilesStore>>();
const [projectRevision, setProjectRevision] = createSignal(0);

export function setFilesStore(
  projectId: string,
  update: ProjectFilesState | ((state: ProjectFilesState) => void | ProjectFilesState),
): void {
  const project = projects.get(projectId);
  if (project) {
    project.write(typeof update === "function" ? update : () => update);
  } else if (typeof update !== "function") {
    projects.set(projectId, createFilesStore(update));
    setProjectRevision((revision) => revision + 1);
  }
}

export function projectFilesState(projectId: string): ProjectFilesState {
  return projectFilesStateIfPresent(projectId) ?? EMPTY;
}

export function projectFilesStateIfPresent(projectId: string): ProjectFilesState | undefined {
  projectRevision();
  return projects.get(projectId)?.state;
}

export function openFilesProjectIds(): string[] {
  projectRevision();
  return [...projects.keys()];
}

export function ensureProject(projectId: string): void {
  if (!projects.has(projectId)) {
    setFilesStore(projectId, emptyFilesState());
  }
}

export function clearFilesStoresForTests(): void {
  projects.clear();
  setProjectRevision((revision) => revision + 1);
}

/** Releases bodies while preserving tab identity and host status. */
export function suspendFilesBufferContent(projectId: string, key: string, resume = false): void {
  setFilesStore(projectId, state => {
    const buffer = state.byKey[key];
    if (!buffer) return;
    if (buffer.content.state !== "suspended") {
      buffer.content = { state: "suspended", generation: buffer.editRevision };
      buffer.payloadGeneration = ++payloadGeneration;
    }
    buffer.loading = resume;
    buffer.editorOpening = undefined;
  });
}

export function filesBufferNeedsBody(buffer: FileBuffer): boolean {
  return buffer.content.state === "unloaded" || buffer.content.state === "suspended";
}

/** Cold tabs follow accepted status while their local recovery stays on disk. */
export function applyFilesBufferDocumentStatus(projectId: string, document: import("../../api/types.ts").EditorDocumentStatus | import("../../api/types.ts").EditorDocumentEvent | import("../../api/types.ts").EditorDocument, synchronized = false): void {
  setFilesStore(projectId, state => {
    for (const buffer of Object.values(state.byKey)) {
      if (buffer.documentId !== document.id || !filesBufferNeedsBody(buffer) || (buffer.documentRevision ?? 0) > document.revision) continue;
      buffer.documentRevision = document.revision;
      buffer.diverged = document.diverged;
      buffer.absent = document.absent;
      if ("branch_id" in document && typeof document.branch_id === "string") {
        buffer.branchId = document.branch_id;
        if (document.branch_id.startsWith("worktree:")) {
          buffer.worktreeId = document.branch_id.slice("worktree:".length) || buffer.worktreeId;
        }
      }
      if ("workspace_id" in document && typeof document.workspace_id === "string" && document.workspace_id) {
        buffer.workspaceId = document.workspace_id;
      }
      if ("checkout_unavailable" in document) {
        buffer.checkoutUnavailable = Boolean(document.checkout_unavailable);
      }
      buffer.sourcePresent = !document.absent && !buffer.checkoutUnavailable;
      buffer.heldAgentVersionId = document.held_agent_version_id ?? null;
      if (synchronized) buffer.editorSynchronization = "accepted";
      buffer.dirty = document.dirty || buffer.editorSynchronization !== "accepted";
      buffer.sizeBytes = document.size_bytes;
      if (buffer.editorSynchronization === "accepted") {
        buffer.baseSha256 = document.base_sha256;
        buffer.eol = document.eol;
        buffer.baseEol = document.base_eol;
        buffer.mixedEol = document.mixed_eol;
        buffer.baseMixedEol = document.base_mixed_eol;
      }
    }
  });
}

export function nextBufferPayloadGeneration(): number { return ++payloadGeneration; }
export function nextBufferOpeningId(): number { return ++openingIdentity; }

/** Text an open response carried inside its editor document, with the host's line-ending facts. */
export type LoadedDocumentText = { text: string; eol: EolKind; mixed: boolean; dirty: boolean; absent?: boolean; checkoutUnavailable?: boolean; branchId?: string; workspaceId?: string };

type ReplicaSnapshot = { currentText: string; baseText: string; dirty: boolean };
let replicaReader: ((documentId: string | null | undefined) => ReplicaSnapshot | undefined) | undefined;

export function registerFilesBufferReplicaReader(
  reader: (documentId: string | null | undefined) => ReplicaSnapshot | undefined,
): void {
  replicaReader = reader;
}

/** Text materialization is deferred until read. */
export function filesBufferText(buffer: Pick<FileBuffer, "content" | "documentId" | "editRevision">): string {
  void buffer.editRevision;
  if (buffer.content.state === "source") return buffer.content.text;
  return replicaReader?.(buffer.documentId)?.currentText ?? "";
}

export function filesBufferBase(buffer: Pick<FileBuffer, "content" | "documentId">): string {
  if (buffer.content.state === "source") return buffer.content.base;
  return replicaReader?.(buffer.documentId)?.baseText ?? "";
}

export function bufferKeyAtAddress(
  state: ProjectFilesState, rootId: string, path: string, jobId?: string, branchId?: string, workspaceKey?: string,
): FileBufferKey | null {
  const wantedScope = workerFileScope({ workspaceKey, jobId });
  const wantedBranch = wantedScope ? undefined : (branchId ?? state.rootCheckouts[rootId]?.branchId);
  const matches = (candidate: FileBufferKey) => {
    const buffer = state.byKey[candidate];
    if (!buffer || (buffer.source && buffer.source !== "worker_job") || buffer.rootId !== rootId || buffer.path !== path) return false;
    if (workerFileScope(buffer) !== wantedScope) return false;
    if (wantedBranch !== undefined && buffer.branchId !== undefined && buffer.branchId !== wantedBranch) return false;
    return true;
  };
  // Pending navigation takes precedence over the displayed buffer.
  const aimed = state.pendingKey ?? state.activeKey;
  if (aimed && matches(aimed)) return aimed;
  for (let index = state.order.length - 1; index >= 0; index -= 1) {
    const candidate = state.order[index];
    if (candidate && matches(candidate)) return candidate;
  }
  return null;
}

export function filesBufferKeyAtAddress(
  projectId: string, rootId: string, path: string, jobId?: string, branchId?: string,
): FileBufferKey | null {
  return bufferKeyAtAddress(projectFilesState(projectId), rootId, path, jobId, branchId);
}

export function markFilesBufferCheckoutUnavailable(
  projectId: string, key: FileBufferKey, unavailable = true,
): void {
  setFilesStore(projectId, (state) => {
    const buffer = state.byKey[key];
    if (!buffer) return;
    buffer.checkoutUnavailable = unavailable;
    if (unavailable) buffer.sourcePresent = false;
  });
}

/** Aim the editor at `key`, presenting it once it has content. */
export function focusBuffer(state: ProjectFilesState, key: FileBufferKey, origin: AimOrigin): void {
  const aimedKey = state.pendingKey ?? state.activeKey;
  const aimed = aimedKey ? state.byKey[aimedKey] : undefined;
  // Pending reader navigation takes precedence over presentation changes.
  if (origin === "presentation" && state.aimOrigin === "reader" && aimed?.loading && aimedKey !== key) return;
  if (origin === "reader") beginSourceNavigation();
  state.aimRevision++;
  const target = state.byKey[key];
  if (target?.content.state === "suspended") { target.loading = true; target.loadError = null; }
  const presenting = state.activeKey ? state.byKey[state.activeKey] : undefined;
  // A presentation that is itself loading holds nothing on screen.
  const retaining = presenting != null && !presenting.loading;
  // Re-aiming the reader's own file keeps the reader's claim on it.
  if (aimedKey !== key || origin === "reader") state.aimOrigin = origin;
  if (!target || !target.loading || !retaining) {
    state.activeKey = key;
    state.pendingKey = null;
    return;
  }
  state.pendingKey = key;
}

/** Present a buffer that finished loading, successfully or not. */
export function settleBufferPresentation(state: ProjectFilesState, key: FileBufferKey): void {
  if (state.pendingKey !== key) return;
  state.activeKey = key;
  state.pendingKey = null;
}

export function markFilesDocumentUnavailable(projectId: string, documentId: string): void {
  setFilesStore(projectId, state => {
    for (const buffer of Object.values(state.byKey)) {
      if (buffer.documentId !== documentId || !filesBufferNeedsBody(buffer)) continue;
      buffer.loadError = "This document is no longer available from the host. Preserved edits remain in local storage.";
    }
  });
}
