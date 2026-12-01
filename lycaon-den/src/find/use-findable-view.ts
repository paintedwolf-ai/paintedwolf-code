import { createEffect, untrack } from "solid-js";
import type { EditorView } from "@codemirror/view";
import {
  registerFindableView,
  setPrimaryFindableView,
  type FindableView,
} from "./find-controller.ts";
import {
  registerFindRevealHost,
  type FindRevealHost,
} from "./find-reveal.ts";
import type { FindMatch } from "./find-match.ts";
import type { FindProviderKind } from "./find-provider.ts";
import { revealElementInScrollport } from "../platform/scrolling/scrollport-motion.ts";

export function scrollFindMatchIntoView(match: FindMatch): void {
  try {
    const node = match.range.startContainer;
    const el = node instanceof Element ? node : node.parentElement;
    if (!el) return;
    revealElementInScrollport(el);
  } catch {
    /* The match may detach. */
  }
}

export type BindFindableViewOptions = {
  id: string | (() => string);
  root: () => HTMLElement | null | undefined;
  provider?: FindProviderKind;
  getEditorView?: () => EditorView | null | undefined;
  primary?: boolean | (() => boolean);
  enabled?: () => boolean;
  scrollMatchIntoView?: (match: FindMatch) => void;
};

export function bindFindableView(opts: BindFindableViewOptions): void {
  createEffect(
    () => {
      const root = opts.root();
      if (!root || !(opts.enabled?.() ?? true)) return;
      const primary = typeof opts.primary === "function" ? opts.primary() : Boolean(opts.primary);
      const id = typeof opts.id === "function" ? opts.id() : opts.id;
      return { id, primary, provider: opts.provider ?? "dom" };
    },
    (binding) => {
      if (!binding) return;
      const { id, primary, provider } = binding;
      const view: FindableView = {
        id,
        provider,
        rootEl: () => opts.root() ?? null,
        scrollMatchIntoView: opts.scrollMatchIntoView ?? scrollFindMatchIntoView,
        ...(opts.getEditorView ? { getEditorView: opts.getEditorView } : {}),
      };
      const unregister = registerFindableView(view);
      if (primary) setPrimaryFindableView(id);
      return () => untrack(unregister, false);
    },
  );
}

export type BindFindRevealHostOptions = {
  id: string | (() => string);
  hostEl: () => HTMLElement | null | undefined;
  isCollapsed: () => boolean;
  revealForFind: () => () => void;
  collapsedCorpus?: () => string;
  collapsedCorpusAnchor?: () => Node | null | undefined;
};

export function bindFindRevealHost(opts: BindFindRevealHostOptions): void {
  const source = opts.id;
  const id = typeof source === "function" ? source : () => source;
  createEffect(() => ({ element: opts.hostEl(), id: id() }), ({ element, id }) => {
    if (!element) return;
    const host: FindRevealHost = {
      id,
      hostEl: () => element,
      isCollapsed: opts.isCollapsed,
      revealForFind: opts.revealForFind,
      collapsedCorpus: opts.collapsedCorpus,
      collapsedCorpusAnchor: opts.collapsedCorpusAnchor,
    };
    return registerFindRevealHost(host);
  });
}
