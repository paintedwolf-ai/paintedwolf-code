import { createSignal, type Signal } from "solid-js";
import type { SourceChatLocation } from "../../api/types.ts";

// Tree addresses use location IDs. History uses the outside namespace.
const locationsByProject = new Map<string, readonly SourceChatLocation[]>();
const locationVersions = new Map<string, Signal<number>>();
const epochs = new Map<string, number>();
const [epochsVersion, bumpEpochsVersion] = createSignal(0);

function locationVersionSignal(projectId: string): Signal<number> {
  let entry = locationVersions.get(projectId);
  if (!entry) {
    entry = createSignal(0);
    locationVersions.set(projectId, entry);
  }
  return entry;
}

export function recordChatLocations(projectId: string, locations: readonly SourceChatLocation[]): void {
  const current = locationsByProject.get(projectId) ?? [];
  if (current === locations || JSON.stringify(current) === JSON.stringify(locations)) return;
  locationsByProject.set(projectId, locations);
  locationVersionSignal(projectId)[1](value => value + 1);
}

function chatLocations(projectId: string): readonly SourceChatLocation[] {
  locationVersionSignal(projectId)[0]();
  return locationsByProject.get(projectId) ?? [];
}

export function chatLocationsVersion(projectId: string): number {
  return locationVersionSignal(projectId)[0]();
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

/** Display label for an outside path under a known chat location, e.g. `@scratch/dashboard.json`. */
export function chatLocationDisplayPath(projectId: string, outsidePath: string): string | undefined {
  const locations = chatLocations(projectId);
  for (const location of locations) {
    if (!location.label) continue;
    const row = locationRowPath(location, outsidePath);
    if (row === undefined) continue;
    return row === "." ? location.label : `${location.label}/${row}`;
  }
  return undefined;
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
