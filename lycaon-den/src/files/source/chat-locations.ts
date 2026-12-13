import { createSignal } from "solid-js";
import type { SourceChatLocation } from "../../api/types.ts";

// Tree addresses use location IDs. History uses the outside namespace.
const locationsByProject = new Map<string, readonly SourceChatLocation[]>();
const locationsStateByProject = new Map<string, { chatId?: string; settled: boolean; epoch: number }>();
const [locationsVersion, bumpLocationsVersion] = createSignal(0);
const epochs = new Map<string, number>();
const [epochsVersion, bumpEpochsVersion] = createSignal(0);

export function recordChatLocations(
  projectId: string,
  locations: readonly SourceChatLocation[],
  state?: { chatId?: string; settled?: boolean },
): void {
  const current = locationsByProject.get(projectId) ?? [];
  const epoch = epochs.get(projectId) ?? 0;
  const nextState = state
    ? { chatId: state.chatId, settled: Boolean(state.settled), epoch }
    : locations.length > 0
      ? { chatId: locations[0]?.session_id, settled: true, epoch }
      : { chatId: undefined, settled: false, epoch };
  const prevState = locationsStateByProject.get(projectId);
  const sameLocations = current === locations || JSON.stringify(current) === JSON.stringify(locations);
  const sameState =
    prevState?.chatId === nextState.chatId &&
    prevState?.settled === nextState.settled &&
    prevState?.epoch === nextState.epoch;
  if (sameLocations && sameState) return;
  locationsByProject.set(projectId, locations);
  if (nextState.settled || nextState.chatId !== undefined) {
    locationsStateByProject.set(projectId, nextState);
  } else {
    locationsStateByProject.delete(projectId);
  }
  bumpLocationsVersion(value => value + 1);
}

export function chatLocationsSettled(projectId: string, chatId?: string): boolean {
  locationsVersion();
  epochsVersion();
  const entry = locationsStateByProject.get(projectId);
  if (!entry || !entry.settled) return false;
  if (entry.epoch !== (epochs.get(projectId) ?? 0)) return false;
  return chatId === undefined ? entry.chatId === undefined : entry.chatId === chatId;
}

function chatLocations(projectId: string): readonly SourceChatLocation[] {
  locationsVersion();
  return locationsByProject.get(projectId) ?? [];
}

export function chatLocation(projectId: string, rootId: string): SourceChatLocation | undefined {
  return chatLocations(projectId).find((location) => location.id === rootId);
}

export function chatLocationsEpoch(projectId: string): number {
  epochsVersion();
  return epochs.get(projectId) ?? 0;
}

export function refreshChatLocations(projectId: string): void {
  epochs.set(projectId, (epochs.get(projectId) ?? 0) + 1);
  bumpEpochsVersion(value => value + 1);
}

function parentPath(path: string): string {
  const slash = path.lastIndexOf("/");
  return slash < 0 ? "" : path.slice(0, slash);
}

function baseName(path: string): string {
  return path.slice(path.lastIndexOf("/") + 1);
}

// An exact-file root displays the containing folder.
function locationLedgerPath(location: SourceChatLocation, path: string): string {
  if (location.kind === "file") return path === "." ? parentPath(location.anchor) : location.anchor;
  return path === "." ? location.anchor : `${location.anchor}/${path}`;
}

/** The row under a location that names an outside path, or undefined when it is not covered. */
export function locationRowPath(location: SourceChatLocation, outsidePath: string): string | undefined {
  if (location.kind === "file") return outsidePath === location.anchor ? baseName(location.anchor) : undefined;
  if (outsidePath === location.anchor) return ".";
  return outsidePath.startsWith(`${location.anchor}/`) ? outsidePath.slice(location.anchor.length + 1) : undefined;
}

/** Source history's address for a tree row; project rows pass through. */
export function ledgerAddress(projectId: string, outsideRootId: string | undefined, rootId: string, path: string): { rootId: string; path: string } {
  const location = chatLocation(projectId, rootId);
  if (!location || !outsideRootId) return { rootId, path };
  return { rootId: outsideRootId, path: locationLedgerPath(location, path) };
}

/** The tree row for a source-history address; outside paths no location covers have none. */
export function treeAddress(projectId: string, outsideRootId: string | undefined, rootId: string, path: string): { rootId: string; path: string } | undefined {
  if (!outsideRootId || rootId !== outsideRootId) return { rootId, path };
  const locations = chatLocations(projectId);
  const exact = locations.find(location => location.kind === "file" && location.anchor === path);
  if (exact) return { rootId: exact.id, path: baseName(exact.anchor) };
  for (const location of locations) {
    const row = locationRowPath(location, path);
    if (row !== undefined) return { rootId: location.id, path: row };
  }
  return undefined;
}
