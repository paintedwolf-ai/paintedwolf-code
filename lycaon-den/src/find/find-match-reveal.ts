import type { FindMatch } from "./find-match.ts";
import {
  collapsedRevealHostsContaining,
  getFindRevealHost,
  listFindRevealHosts,
  type FindRevealHost,
} from "./find-reveal.ts";

/** Find reveal cleanup by host. */
const findRevealRestores = new Map<string, () => void>();

export function restoreAllFindReveals(): void {
  for (const restore of findRevealRestores.values()) {
    try {
      restore();
    } catch {
      /* The host may unmount. */
    }
  }
  findRevealRestores.clear();
}

/** Restore expanded hosts except those still needed for the active match. */
function syncFindReveals(keepIds: ReadonlySet<string>): void {
  for (const [id, restore] of [...findRevealRestores]) {
    if (keepIds.has(id)) continue;
    try {
      restore();
    } catch {
      /* The host may unmount. */
    }
    findRevealRestores.delete(id);
  }
}

/** Expand collapsed hosts and report whether rematching is needed. */
export function revealForActiveMatch(match: FindMatch | undefined): boolean {
  if (!match) {
    syncFindReveals(new Set());
    return false;
  }

  // Synthetic ranges may anchor outside their reveal host.
  const needed: FindRevealHost[] = [
    ...collapsedRevealHostsContaining(match.range.startContainer),
  ];
  let syntheticPrimary: FindRevealHost | null = null;
  if (match.revealHostId) {
    const primary = getFindRevealHost(match.revealHostId);
    if (primary && !needed.some((h) => h.id === primary.id)) {
      needed.push(primary);
      syntheticPrimary = primary;
    }
  }

  // Retain already-open ancestors while revealing a nested match.
  for (const id of findRevealRestores.keys()) {
    const ancestor = getFindRevealHost(id);
    if (ancestor?.hostEl()?.contains(match.range.startContainer) && !needed.some(host => host.id === id)) {
      needed.unshift(ancestor);
    }
  }

  const keepIds = new Set(needed.map((h) => h.id));
  syncFindReveals(keepIds);

  let needsRematch = false;
  if (match.remoteIndex != null) getFindRevealHost(match.revealHostId ?? "")?.revealRemoteMatch?.(match.remoteIndex);
  for (const host of needed) {
    if (!host.isCollapsed()) {
      if (match.remoteIndex == null && syntheticPrimary && host.id === syntheticPrimary.id) {
        needsRematch = true;
      }
      continue;
    }
    if (!findRevealRestores.has(host.id)) {
      findRevealRestores.set(host.id, host.revealForFind());
      needsRematch = true;
    }
  }
  return match.remoteIndex == null && needsRematch;
}

export function pickActiveAfterRematch(
  list: FindMatch[],
  preferHostId: string | undefined,
  previousIndex: number,
): number {
  if (list.length === 0) return -1;
  if (preferHostId) {
    const inHost = list.findIndex(
      (m) => m.revealHostId === preferHostId || hostContainsMatch(preferHostId, m),
    );
    if (inHost >= 0) return inHost;
  }
  if (previousIndex >= 0 && previousIndex < list.length) return previousIndex;
  return 0;
}

function hostContainsMatch(hostId: string, match: FindMatch): boolean {
  const host = getFindRevealHost(hostId);
  const el = host?.hostEl();
  if (!el) return match.revealHostId === hostId;
  try {
    const node = match.range.startContainer;
    const target = node instanceof Element ? node : node.parentElement;
    return Boolean(target && el.contains(target));
  } catch {
    return match.revealHostId === hostId;
  }
}

export function hasIncompleteRevealHost(root: HTMLElement): boolean {
  return listFindRevealHosts().some((host) => {
    if (!host.isIncomplete?.()) return false;
    const el = host.hostEl();
    return !!el && (root === el || root.contains(el));
  });
}
