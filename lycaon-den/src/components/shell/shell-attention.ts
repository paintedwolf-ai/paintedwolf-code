import { type ShellScope } from "./shell-scope.ts";
import { createEffect, createMemo, createSignal, onCleanup } from "solid-js";
import { withoutReadFinish } from "../../attention/attention-model.ts";
import { createSeenMarker } from "../../attention/seen-marker.ts";
import {
  captureUnreadBoundary,
  noteReadThrough,
  presentedRowInstant,
} from "../../attention/unread-boundary.ts";
import { buildMruEntries, createMruTracker } from "../../chat/session/mru-switcher-model.ts";
import { clearNotificationsOnRead } from "../../notifications/clear-on-read.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { windowFocused } from "../../platform/windows/window-chrome.ts";
import { type ActiveChat } from "../../shell/stage-scope.ts";
import { type AttentionStore } from "../../store/attention-store.ts";

type Dependencies = Pick<ShellScope, "shell" | "appStore" | "projects" | "recents"> & {
  attention: AttentionStore;
  presentedChat: () => ActiveChat | null;
  workspaceMounted: () => boolean;
  conversationShown: () => boolean;
};

export function createShellAttention(props: Dependencies) {
  const { presentedChat, workspaceMounted, conversationShown } = props;
  // Shell binds the layout and residency accessors later in its setup.
  const [layoutMounted, setLayoutMounted] = createSignal(false);
  createEffect(() => undefined, () => { setLayoutMounted(true); }, { schedule: true });
  const readableSession = createMemo(() => {
    if (!layoutMounted()) return null;
    const chat = presentedChat();
    return chat && workspaceMounted() && conversationShown() && windowFocused()
      ? chat.sessionId
      : null;
  });

  /** Attention scoped to this window. */
  const attentionIndex = () =>
    withoutReadFinish(props.attention.index(), readableSession());

  /** MRU visits include chats opened only for reading. */
  const mru = createMruTracker();
  const [visitRevision, setVisitRevision] = createSignal(0);
  createEffect(() => props.shell.state.foreground, (foreground) => {
    if (!foreground) return;
    mru.visit(foreground.projectId, foreground.sessionId);
    setVisitRevision((revision) => revision + 1);
  });

  const recentChatEntries = createMemo(() => {
    visitRevision();
    const nameById = new Map(
      props.projects.state.projects.map(
        (p) => [p.id, p.name?.trim() || undefined] as const,
      ),
    );
    const attention = attentionIndex();
    const recents = [...props.recents.state.recents].sort(
      (a, b) => (b.lastActivityAt ?? 0) - (a.lastActivityAt ?? 0),
    );
    return buildMruEntries(mru, recents, {
      projectName: (projectId) => nameById.get(projectId),
      attention: (sessionId) => attention.get(sessionId),
    });
  });

  onCleanup(
    createSeenMarker({
      readable: readableSession,
      // Status changes on the readable chat refresh its seen stamp while it is being read.
      revision: () => {
        const sessionId = readableSession();
        const current = props.appStore.state.currentSession;
        return sessionId && current?.id === sessionId ? (current.status ?? "") : "";
      },
      mark: clearNotificationsOnRead(async (sessionId) => {
        const session = await getLycaonClient()?.markSessionSeen(sessionId);
        if (session) props.appStore.actions.noteSessionSeen(session);
      }),
      // Capture the previous seen stamp before this visit's stamp posts.
      onReadable: (sessionId) => {
        const current = props.appStore.state.currentSession;
        captureUnreadBoundary(
          sessionId,
          current?.id === sessionId ? current.seen_at : undefined,
          Date.now(),
        );
      },
    }),
  );

  // Record the newest displayed row anchor while readable so the unread line follows reading locally.
  createEffect(
    () => [readableSession(), presentedRowInstant(readableSession())] as const,
    ([sessionId, at]) => {
      if (sessionId && at !== null) noteReadThrough(sessionId, at);
    },
    { schedule: true },
  );

  return { attentionIndex, recentChatEntries };
}
