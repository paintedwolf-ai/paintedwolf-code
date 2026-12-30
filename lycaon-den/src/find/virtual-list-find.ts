import { createEffect, createSignal, untrack } from "solid-js";
import { findController, refreshFindResults } from "./find-controller.ts";
import { findLiteralOffsets } from "./find-match.ts";
import { registerFindRevealHost } from "./find-reveal.ts";

export type VirtualListMatch = { from: number; to: number; field?: string; toolCallId?: string };
export type VirtualListSearchResult = VirtualListMatch[] | { matches: VirtualListMatch[]; incomplete?: boolean };

/** Find uses the virtual list data, so scrolling never changes its match count. */
export function bindVirtualListFind<T>(options: {
  items: () => readonly T[];
  host: () => HTMLElement | undefined;
  enabled: () => boolean;
  ownsCorpus?: boolean | (() => boolean);
  corpus?: (item: T) => string;
  search?: (item: T, query: string, sensitive: boolean, signal: AbortSignal) => Promise<VirtualListSearchResult>;
  reveal: (index: number, match: VirtualListMatch) => void;
}) {
  type Match = VirtualListMatch & { index: number };
  let currentMatches: Match[] = [];
  let currentIncomplete = false;
  const [matchesRevision, bumpMatchesRevision] = createSignal(0);
  const matches = () => {
    void matchesRevision();
    return currentMatches;
  };
  const isIncomplete = () => {
    void matchesRevision();
    return currentIncomplete;
  };
  const setResults = (next: Match[], incomplete: boolean) => {
    // Find recomputes immediately after a search publishes its matches.
    currentMatches = next;
    currentIncomplete = incomplete;
    bumpMatchesRevision((revision) => revision + 1);
  };
  let active = -1;
  const id = `virtual-list-find:${crypto.randomUUID()}`;
  createEffect(() => {
    const host = options.host();
    if (!host || !options.enabled()) return undefined;
    const ownsCorpus = typeof options.ownsCorpus === "function" ? options.ownsCorpus() : (options.ownsCorpus ?? true);
    return { host, ownsCorpus };
  }, (binding) => {
    if (!binding) return;
    const { host, ownsCorpus } = binding;
    return registerFindRevealHost({ id, ownsCorpus, hostEl: () => host,
      isCollapsed: () => false, revealForFind: () => () => {}, remoteMatches: matches,
      isIncomplete,
      revealRemoteMatch: index => {
        if (active === index) return;
        active = index;
        const match = matches()[index]; if (match) options.reveal(match.index, match);
      },
    });
  });
  createEffect(() => ({
    query: findController.query(), sensitive: findController.caseSensitive(),
    isOpen: findController.isOpen(), items: options.items(), enabled: options.enabled(),
  }), ({ query, sensitive, isOpen, items, enabled }) => {
    active = -1;
    setResults([], false);
    if (!query || !isOpen || !enabled) return;
    const abort = new AbortController();
    const timer = setTimeout(() => {
      void (async () => {
        const found: Match[] = [];
        let hadError = false;
        for (let index = 0; index < items.length && found.length < 10000; index++) {
          if (abort.signal.aborted) return;
          const item = items[index]!;
          try {
            const result = options.search
              ? await options.search(item, query, sensitive, abort.signal)
              : findLiteralOffsets(options.corpus?.(item) ?? "", query, sensitive, 10000 - found.length).map(match => ({ from: match.start, to: match.start + match.length }));
            const matches = Array.isArray(result) ? result : result.matches;
            if (!Array.isArray(result) && result.incomplete) hadError = true;
            found.push(...matches.slice(0, 10000 - found.length).map(match => ({ ...match, index })));
          } catch {
            if (abort.signal.aborted) return;
            hadError = true;
          }
        }
        if (abort.signal.aborted) return;
        setResults(found, hadError);
        untrack(refreshFindResults);
      })();
    }, 120);
    return () => { clearTimeout(timer); abort.abort(); };
  });
}
