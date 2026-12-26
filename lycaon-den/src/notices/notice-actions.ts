import { currentContinuationId } from "./continuation-notices.ts";
import { createSignal } from "solid-js";
import { invalidateContributionFrame } from "../contributions/contribution-store.ts";
import type { NavigationTarget, NoticeAction } from "../api/types.ts";
import type { NoticeScope } from "./notice-scope.ts";
import { NOTICE_ACTION } from "../api/vocab.generated.ts";

/** A catalog-declared action resolved to a button. */
type NoticeActionButton = {
  id: NoticeAction;
  label: string;
  variant?: "primary" | "secondary";
  run: () => void;
};

/** Shell-level navigation sinks; they act on no particular chat. */
export type ShellNoticeActionSinks = {
  openAIProviders?: () => void;
  openFile?: (target: NavigationTarget) => void;
  createOverlayFormat?: (target: NavigationTarget) => void;
};

/** Prompt recovery handlers registered by one mounted chat. */
export type SessionPromptActions = {
  retry: () => void;
  keepGoing: (continuationId?: string) => void;
  rewindAndRetry: () => void;
};

let shellSinks: ShellNoticeActionSinks | null = null;
const [actionRevision, setActionRevision] = createSignal(0);
const notifyActionChange = () => setActionRevision(revision => revision + 1);

/** Each session keeps a stack so an overlapping remount never drops the surviving registration. */
const sessionActions = new Map<string, readonly SessionPromptActions[]>();

export function setShellNoticeActionSinks(next: ShellNoticeActionSinks | null): void {
  shellSinks = next;
  notifyActionChange();
}

/** Registers one chat's prompt recovery handlers under its own session id. */
export function registerSessionPromptActions(
  sessionId: string,
  handlers: SessionPromptActions,
): () => void {
  sessionActions.set(sessionId, [...(sessionActions.get(sessionId) ?? []), handlers]);
  notifyActionChange();
  return () => {
    const stack = sessionActions.get(sessionId);
    if (!stack?.includes(handlers)) return;
    const rest = stack.filter((h) => h !== handlers);
    if (rest.length > 0) sessionActions.set(sessionId, rest);
    else sessionActions.delete(sessionId);
    notifyActionChange();
  };
}

export function resetNoticeActionSinksForTest(): void {
  shellSinks = null;
  sessionActions.clear();
  notifyActionChange();
}

function promptActionsFor(scope: NoticeScope | undefined): SessionPromptActions | null {
  if (scope?.kind !== "session") return null;
  const stack = sessionActions.get(scope.sessionId);
  return stack?.[stack.length - 1] ?? null;
}

const NOTICE_ACTIONS = {
  open_ai_providers: true,
  open_file: true,
  create_overlay_format: true,
  retry_contribution_frame: true,
  prompt_retry: true,
  prompt_keep_going: true,
  prompt_rewind_and_retry: true,
} as const satisfies Record<NoticeAction, true>;

function isNoticeAction(value: string): value is NoticeAction {
  return Object.hasOwn(NOTICE_ACTIONS, value);
}

function actionFor(
  kind: NoticeAction,
  notice: ActionableNotice,
): NoticeActionButton | null {
  const { scope, code } = notice;
  switch (kind) {
    case NOTICE_ACTION.OPEN_AI_PROVIDERS: {
      const open = shellSinks?.openAIProviders;
      return open
        ? { id: kind, label: "Open AI providers", variant: "secondary", run: open }
        : null;
    }
    case NOTICE_ACTION.OPEN_FILE: {
      const open = shellSinks?.openFile;
      const target = notice.openTarget;
      if (!open || !target) return null;
      return { id: kind, label: "Open file", variant: "primary", run: () => open(target) };
    }
    case NOTICE_ACTION.CREATE_OVERLAY_FORMAT: {
      const create = shellSinks?.createOverlayFormat;
      const target = notice.openTarget;
      if (!create || !target) return null;
      return { id: kind, label: "Create overlay.yaml", variant: "primary", run: () => create(target) };
    }
    case NOTICE_ACTION.RETRY_CONTRIBUTION_FRAME:
      return {
        id: kind,
        label: "Retry",
        variant: "primary",
        run: () => void invalidateContributionFrame(),
      };
    case NOTICE_ACTION.PROMPT_RETRY: {
      const chat = promptActionsFor(scope);
      return chat ? { id: kind, label: "Retry", variant: "primary", run: chat.retry } : null;
    }
    case NOTICE_ACTION.PROMPT_KEEP_GOING: {
      const id = code === "coordinator_not_continued" && scope?.kind === "session" ? currentContinuationId(scope.sessionId) : undefined;
      const chat = promptActionsFor(scope);
      return chat
        ? { id: kind, label: "Keep going", variant: "primary", run: id ? () => chat.keepGoing(id) : chat.keepGoing }
        : null;
    }
    case NOTICE_ACTION.PROMPT_REWIND_AND_RETRY: {
      const chat = promptActionsFor(scope);
      return chat
        ? {
            id: kind,
            label: "Rewind and retry",
            variant: "secondary",
            run: chat.rewindAndRetry,
          }
        : null;
    }
  }
}

type ActionableNotice = {
  code?: string;
  actions?: readonly string[];
  openTarget?: NavigationTarget;
  /** Prompt actions resolve only against the chat a session scope names. */
  scope?: NoticeScope;
};

/** Returns all in-app actions for catalog-declared destinations on a notice. */
export function noticeActions(notice: ActionableNotice): readonly NoticeActionButton[] {
  if (!notice.actions || notice.actions.length === 0) {
    return [];
  }

  actionRevision();
  const result: NoticeActionButton[] = [];
  for (const a of notice.actions) {
    const kind = a.trim();
    if (isNoticeAction(kind)) {
      const act = actionFor(kind, notice);
      if (act) {
        result.push(act);
      }
    }
  }
  return result;
}

/** Returns the primary in-app action for a catalog-declared destination. */
export function noticeAction(notice: ActionableNotice): NoticeActionButton | null {
  return noticeActions(notice)[0] ?? null;
}
