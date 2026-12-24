import { createEffect, createRoot, onCleanup } from "solid-js";
import type { LycaonClient } from "../api/client.ts";
import type { AttentionStore } from "../store/attention-store.ts";
import {
  cancelNotificationsForSessions, ensureNotificationPermission,
  onNotificationActivated, sendNotification,
} from "../platform/desktop/notifications.ts";
import { windowFocused } from "../platform/windows/window-chrome.ts";
import { setWaitingBadge } from "../platform/desktop/badge.ts";
import { isTauriRuntime } from "../platform/runtime.ts";
import { recordNotificationPermission, notificationPrefsLive } from "../settings/chat/notification-prefs.ts";
import { createNotificationService } from "./notification-service.ts";
import { finishedRun } from "./finished-run.ts";
import { openSessionFromNotification } from "./notification-open.ts";
import { ATTENTION_CLASS } from "../api/vocab.generated.ts";

export type NotificationMountStores = {
  attention: Pick<AttentionStore, "state">;
  getClient: () => LycaonClient | null;
};

export function mountNotificationService(stores: NotificationMountStores): () => void {
  if (!isTauriRuntime()) return () => undefined;
  return createRoot((dispose) => {
    const svc = createNotificationService({
      isFocused: () => windowFocused(),
      prefs: () => notificationPrefsLive(),
      connection: stores.getClient,
      finishedRun: async (row, signal) => {
        const client = stores.getClient();
        if (!client) return undefined;
        const snapshot = await client.getSessionBootstrap(row.session_id, { signal });
        if (signal.aborted || client !== stores.getClient()) return undefined;
        return finishedRun(snapshot, row);
      },
      send: sendNotification,
      cancel: cancelNotificationsForSessions,
      ensurePermission: ensureNotificationPermission,
      onPermissionResult: recordNotificationPermission,
    });
    createEffect(
      () => ({ rows: stores.attention.state.rows, loaded: stores.attention.state.loaded }),
      ({ rows, loaded }) => svc.observe(rows, loaded),
    );
    createEffect(
      () => stores.attention.state.rows.filter(row => row.class === ATTENTION_CLASS.NEEDS_YOU).length,
      (count) => { void setWaitingBadge(count); },
    );
    const unsubClick = onNotificationActivated((sessionId) => {
      openSessionFromNotification(sessionId);
    });
    onCleanup(() => { unsubClick(); svc.dispose(); });
    return dispose;
  });
}
