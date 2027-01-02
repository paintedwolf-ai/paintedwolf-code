import { createEffect, createSignal } from "solid-js";
import { isApiErrorCode } from "../../../api/http.ts";
import { findController, refreshFindResults } from "../../../find/find-controller.ts";
import { registerFindRevealHost } from "../../../find/find-reveal.ts";
import type { ChatContentAccess, ChatContentMatch } from "./chat-content-reader.ts";

const MAX_MATCHES = 10000;

/** Searches content on the host, so Find covers rows that are not loaded. */
export function bindChatContentFind(options: {
  access: () => ChatContentAccess | undefined;
  host: () => HTMLElement | null | undefined;
  collapsed: () => boolean;
  expand: () => () => void;
  reveal: (match: ChatContentMatch) => void;
  /** Receives a search the content kept changing under. */
  onError?: (cause: unknown) => void;
}) {
  const [matches, setMatches] = createSignal<readonly ChatContentMatch[]>([]);
  // A search that ended without an answer, as opposed to one that found nothing.
  const [failed, setFailed] = createSignal(false);
  const id = `chat-content-find:${crypto.randomUUID()}`;
  createEffect(options.host, (host) => {
    if (!host) return;
    return registerFindRevealHost({ id, hostEl: () => host,
      isCollapsed: options.collapsed, revealForFind: options.expand,
      remoteMatches: () => matches().map(match => ({ from: 0, to: match.length })),
      isIncomplete: failed,
      revealRemoteMatch: index => { const match = matches()[index]; if (match) options.reveal(match); },
    });
  });
  // One refresh per query: a search the content changed under runs once more on the new revision.
  let refreshedFor: string | undefined;
  createEffect(
    () => {
      const access = options.access();
      const query = findController.query();
      const sensitive = findController.caseSensitive();
      const active = findController.isOpen();
      const revision = access?.revision();
      return { access, query, sensitive, active, revision };
    },
    ({ access, query, sensitive, active }) => {
      setMatches([]);
      setFailed(false);
      if (!access || !query || !active) return;
      const search = `${query}\0${sensitive}`;
      if (refreshedFor !== undefined && refreshedFor !== search) refreshedFor = undefined;
      const abort = new AbortController();
      const collect = async () => {
        const found: ChatContentMatch[] = [];
        for (let cursor: string | undefined = undefined; ;) {
          const page = await access.find(query, cursor, sensitive, abort.signal);
          if (abort.signal.aborted) return undefined;
          found.push(...page.matches);
          if (found.length >= MAX_MATCHES || !page.next_cursor) return found;
          cursor = page.next_cursor;
        }
      };
      const publish = () => queueMicrotask(() => { if (!abort.signal.aborted) refreshFindResults(); });
      const timer = setTimeout(() => {
        void (async () => {
          // An engine restart expires cursors; the search starts over once.
          const found = await collect().catch(cause => {
            if (isApiErrorCode(cause, ["cursor_generation_expired"])) return collect();
            throw cause;
          });
          if (!found) return;
          setMatches(found.slice(0, MAX_MATCHES));
          publish();
        })().catch(async cause => {
          if (abort.signal.aborted) return;
          if (isApiErrorCode(cause, ["chat_content_changed"])) {
            if (refreshedFor !== search) {
              refreshedFor = search;
              // A new revision runs the search again; without one this search stays unanswered.
              await access.refresh(abort.signal).catch(() => { /* The reader reports read failures. */ });
              if (abort.signal.aborted) return;
            } else options.onError?.(cause);
          }
          setFailed(true);
          publish();
        });
      }, 120);
      return () => { clearTimeout(timer); abort.abort(); };
    },
  );
}
