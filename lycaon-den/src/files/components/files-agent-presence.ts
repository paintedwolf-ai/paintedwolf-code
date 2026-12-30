import { createEffect, createSignal, onCleanup } from "solid-js";
import { agentColorStyle, readAgentPalette } from "../../contributions/agent-color-palette.ts";
import { type WindowColor } from "../../contributions/window-color-palette.ts";
import { watchPaletteTheme } from "../../contributions/palette-cache.ts";
import { editorShownAgentActivity, type AgentActivityKinds } from "../../settings/editor/editor-prefs.ts";
import { Linger, type LingerPhase, type Lingered } from "../../ui/linger.ts";
import {
  AGENT_FILE_STATE_TEXT,
  AGENT_LINGER_MS,
  agentFileKey,
  agentStateLingers,
  projectAgentFiles,
  type AgentChat,
  type AgentFilePresence,
  type AgentFileState,
} from "./agent-presence.ts";
import { agentPresenceFor } from "./agent-presence-store.ts";
import { workspaceRootCheckout } from "../source/files-checkout-scope.ts";

/** The file's highest-priority activity and its chat. */
export type FilesAgentChip = {
  state: AgentFileState;
  phase: LingerPhase;
  text: string;
  description: string;
  sessionId: string;
};

export type FilesAgentName = { chat: AgentChat; phase: LingerPhase; labels: readonly string[] };

export type FilesAgentPresence = {
  chip: FilesAgentChip | null;
  name: FilesAgentName | null;
  /** Every agent fact about the file, for tooltips and accessible names. */
  labels: readonly string[];
};

type ChipFact = { state: AgentFileState; chat: AgentChat; description: string };
type NameFact = {
  chat: AgentChat;
  labels: readonly string[];
  lingering: { chat: AgentChat; labels: readonly string[] } | null;
};

function sameChat(a: AgentChat, b: AgentChat): boolean {
  return a.sessionId === b.sessionId && a.slot === b.slot && a.title === b.title;
}

function sameLabels(a: readonly string[], b: readonly string[]): boolean {
  return a.length === b.length && a.every((label, index) => label === b[index]);
}

function sameChip(a: ChipFact, b: ChipFact): boolean {
  return a.state === b.state && sameChat(a.chat, b.chat) && a.description === b.description;
}

function sameName(a: NameFact, b: NameFact): boolean {
  const sameLingering = a.lingering === null && b.lingering === null
    || (a.lingering !== null && b.lingering !== null
      && sameChat(a.lingering.chat, b.lingering.chat)
      && sameLabels(a.lingering.labels, b.lingering.labels));
  return sameChat(a.chat, b.chat) && sameLabels(a.labels, b.labels) && sameLingering;
}

function chipFacts(files: ReadonlyMap<string, AgentFilePresence>): Map<string, ChipFact> {
  const out = new Map<string, ChipFact>();
  for (const [key, file] of files) {
    if (!file.state || !file.stateChat) continue;
    out.set(key, { state: file.state, chat: file.stateChat, description: file.labels[0] ?? AGENT_FILE_STATE_TEXT[file.state] });
  }
  return out;
}

function nameFacts(files: ReadonlyMap<string, AgentFilePresence>): Map<string, NameFact> {
  const out = new Map<string, NameFact>();
  for (const [key, file] of files) {
    if (!file.highlight) continue;
    const lingering = file.lingers && file.lingeringHighlight
      ? { chat: file.lingeringHighlight, labels: file.lingeringLabels }
      : null;
    out.set(key, { chat: file.highlight, labels: file.labels, lingering });
  }
  return out;
}

function shownChip({ value, phase }: Lingered<ChipFact>): FilesAgentChip {
  return { state: value.state, phase, text: AGENT_FILE_STATE_TEXT[value.state], description: value.description, sessionId: value.chat.sessionId };
}

function shownName({ value, phase }: Lingered<NameFact>): FilesAgentName {
  const shown = phase === "past" && value.lingering ? value.lingering : value;
  return { chat: shown.chat, phase, labels: shown.labels };
}

function sameKinds(a: AgentActivityKinds, b: AgentActivityKinds): boolean {
  return a.reads === b.reads && a.changes === b.changes && a.fileNames === b.fileNames;
}

const [agentPalette, setAgentPalette] = createSignal<((slot: number) => WindowColor) | null>(null);
let paletteWatchers = 0;
let stopPaletteWatch: (() => void) | undefined;

function watchAgentPalette(): () => void {
  if (typeof document === "undefined") return () => undefined;
  const root = document.documentElement;
  if (paletteWatchers++ === 0) {
    setAgentPalette(() => readAgentPalette(root));
    stopPaletteWatch = watchPaletteTheme(root, () => setAgentPalette(() => readAgentPalette(root)));
  }
  return () => {
    if (--paletteWatchers > 0) return;
    stopPaletteWatch?.();
    stopPaletteWatch = undefined;
  };
}

/** Highlights follow palette changes. */
export function agentNameStyle(chat: AgentChat): Record<string, string> {
  return agentColorStyle(agentPalette()?.(chat.slot));
}

/** Editing and reading stay shown, as past, after they end. */
export function createFilesAgentPresence(options: {
  projectId: () => string;
  openSessionId: () => string | undefined;
}): (rootId: string, path: string, branchId?: string) => FilesAgentPresence | null {
  const [shownChips, setShownChips] = createSignal<ReadonlyMap<string, FilesAgentChip>>(new Map());
  const [shownNames, setShownNames] = createSignal<ReadonlyMap<string, FilesAgentName>>(new Map());
  const chips = new Linger<ChipFact>(
    (shown) => setShownChips(new Map([...shown].map(([key, entry]) => [key, shownChip(entry)]))),
    { lingerMs: AGENT_LINGER_MS, same: sameChip, lingers: (fact) => agentStateLingers(fact.state) },
  );
  const names = new Linger<NameFact>(
    (shown) => setShownNames(new Map([...shown].map(([key, entry]) => [key, shownName(entry)]))),
    { lingerMs: AGENT_LINGER_MS, same: sameName, lingers: (fact) => fact.lingering !== null },
  );
  createEffect(() => true, watchAgentPalette);
  onCleanup(() => {
    chips.dispose();
    names.dispose();
  });
  let shownProject: string | undefined;
  let shownKinds: AgentActivityKinds | undefined;
  createEffect(() => {
    const projectId = options.projectId();
    const kinds = editorShownAgentActivity();
    const files = kinds.fileNames
      ? projectAgentFiles(agentPresenceFor(projectId), kinds, options.openSessionId())
      : new Map<string, AgentFilePresence>();
    return { projectId, kinds, files };
  }, ({ projectId, kinds, files }) => {
    // Activity from another project or a disabled kind must not linger.
    if (shownProject !== projectId || (shownKinds && !sameKinds(shownKinds, kinds))) {
      chips.clear();
      names.clear();
    }
    shownProject = projectId;
    shownKinds = kinds;
    chips.update(chipFacts(files));
    names.update(nameFacts(files));
  });
  return (rootId, path, branchId) => {
    const resolvedBranch = branchId ?? workspaceRootCheckout(options.projectId(), rootId)?.branchId ?? "";
    const key = agentFileKey(rootId, path, resolvedBranch);
    const chip = shownChips().get(key) ?? null;
    const name = shownNames().get(key) ?? null;
    if (!chip && !name) return null;
    const labels = [...(chip ? [chip.description] : []), ...(name?.labels ?? [])];
    return { chip, name, labels: [...new Set(labels)] };
  };
}

export function agentChipClasses(state: AgentFileState): Record<string, boolean> {
  return {
    "den-files-presence--waiting": state === "waiting",
    "den-files-presence--editing": state === "editing" || state === "landing" || state === "ready",
    "den-files-presence--reading": state === "reading",
    "den-files-presence--sandbox": state === "sandbox",
  };
}
