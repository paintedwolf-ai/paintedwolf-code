import { settingAnchor, settingLabel } from "../../../settings/settings-registry.ts";
import { createSurfaceQuery } from "../../../ui/surface-query.ts";
import { For, Show, createSignal } from "solid-js";
import type { LycaonClient } from "../../../api/client.ts";
import type { LocalDataBucketStatus } from "../../../api/types.ts";
import { confirmDestructive } from "../../../platform/interaction/confirm-dialog.ts";
import { createSettingsWriter } from "../settings-write-error.ts";
import {
  CACHE_SETTINGS_COPY,
  cacheBucketCopy,
  cacheClearAllConfirm,
  cacheClearBucketConfirm,
  cachePresenceLabel,
} from "../../../settings/storage/cache-settings-copy.ts";
import { DenButton } from "../../primitives/DenButton.tsx";

type Props = {
  client: LycaonClient | null | undefined;
};

/** Advanced → Cache: measures and clears the storage groups the host lists. */
export function CacheSettingsPanel(props: Props) {
  const query = createSurfaceQuery({
    name: "local-data",
    source: () => props.client ? { client: props.client, key: "device" } : null,
    load: ({ client }) => client.getLocalData(),
  });
  const status = query.value;
  const loadError = query.error;
  const [busyId, setBusyId] = createSignal<string | null>(null);
  const [statusMessage, setStatusMessage] = createSignal<string | undefined>();
  const [actionError, setActionError] = createSignal<string | undefined>();
  const writer = createSettingsWriter({
    client: () => props.client,
    showInline: setActionError,
    formatError: (err) => (err instanceof Error ? err.message : CACHE_SETTINGS_COPY.clearError),
  });

  const reload = async () => {
    const next = await query.refresh();
    if (next === undefined && query.cause() !== undefined) {
      throw query.cause();
    }
    return next;
  };

  const confirmClear = (
    title: string,
    message: string,
    okLabel: string,
  ): Promise<boolean> =>
    confirmDestructive({
      message,
      title,
      okLabel,
      cancelLabel: CACHE_SETTINGS_COPY.cancel,
    });

  const clearTargets = async (
    bucketIds: LocalDataBucketStatus["id"][],
    title: string,
    okLabel: string,
    confirmMsg: string,
  ) => {
    const targetCount = bucketIds.length;
    if (!props.client || targetCount === 0) return;
    if (!(await confirmClear(title, confirmMsg, okLabel))) return;

    const busyKey = targetCount > 1 ? "__all__" : (bucketIds[0] ?? "__all__");
    setBusyId(busyKey);
    setActionError(undefined);
    setStatusMessage(undefined);
    await writer.run({
      setting: "Local data",
      write: async ({ client: c, markAnswered }) => {
        if (!c) return;
        const res = await c.clearLocalData({ buckets: bucketIds });
        const failed = res.results.filter((result) => !result.ok);
        if (failed.length > 0) {
          const msg =
            failed.map((r) => r.message || r.code || r.id).join("; ") ||
            CACHE_SETTINGS_COPY.clearError;
          void reload().catch(() => undefined);
          markAnswered();
          throw new Error(msg);
        }
      },
      onSuccess: () => {
        setStatusMessage(CACHE_SETTINGS_COPY.cleared);
      },
      reload: () => reload(),
      onFinally: () => {
        if (writer.isMounted()) setBusyId(null);
      },
    });
  };

  const onClearBucket = (bucket: LocalDataBucketStatus) => {
    const copy = cacheBucketCopy(bucket.id);
    void clearTargets(
      [bucket.id],
      copy.clearLabel,
      CACHE_SETTINGS_COPY.clearAction,
      cacheClearBucketConfirm(bucket),
    );
  };

  const onClearAll = () => {
    const buckets = status()?.buckets ?? [];
    void clearTargets(
      buckets.map((bucket) => bucket.id),
      CACHE_SETTINGS_COPY.clearAllLabel,
      CACHE_SETTINGS_COPY.clearAll,
      cacheClearAllConfirm(buckets),
    );
  };

  const anyPresent = () => (status()?.buckets ?? []).some((bucket) => bucket.present);

  return (
    <section class="den-settings-section" data-testid="cache-settings">
      <p class="den-settings-hint">{CACHE_SETTINGS_COPY.intro}</p>

      <Show when={!props.client}>
        <p class="den-settings-hint" data-testid="cache-connect-hint">
          {CACHE_SETTINGS_COPY.connectHint}
        </p>
      </Show>

      <Show when={props.client}>
        <Show when={loadError()}>
          <p class="den-settings-warn" data-testid="cache-load-error" role="alert">
            {loadError()}
          </p>
        </Show>
        <Show when={actionError()}>
          <p class="den-settings-warn" data-testid="cache-clear-error" role="alert">
            {actionError()}
          </p>
        </Show>
        <Show when={statusMessage()}>
          <p
            class="den-settings-hint"
            data-testid="cache-clear-status"
            role="status"
          >
            {statusMessage()}
          </p>
        </Show>
        <Show when={query.showLoading()}>
          <p class="den-settings-hint">Loading…</p>
        </Show>

        <Show when={(status()?.buckets.length ?? 0) > 0}>
          <div class="den-settings-pref-group">
            <ul class="den-settings-pref-list" data-testid="cache-bucket-list">
              <For each={status()?.buckets ?? []}>
                {(bucket) => {
                  const copy = () => cacheBucketCopy(bucket.id);
                  const busy = () =>
                    busyId() === bucket.id || busyId() === "__all__";
                  const presence = () =>
                    cachePresenceLabel(bucket.present, bucket.bytes);
                  return (
                    <li
                      class="den-settings-pref-row"
                      data-testid={`cache-bucket-${bucket.id}`}
                    >
                      <div class="den-settings-pref-copy">
                        <div class="den-settings-pref-label-row">
                          <span class="den-settings-pref-label">
                            {copy().label}
                          </span>
                          <span
                            class="den-settings-pref-badge"
                            data-testid={`cache-presence-${bucket.id}`}
                            data-present={bucket.present ? "true" : "false"}
                          >
                            {presence()}
                          </span>
                        </div>
                        <p class="den-settings-hint">{copy().hint}</p>
                      </div>
                      <div class="den-settings-pref-control">
                        <DenButton
                          type="button"
                          variant="ghost"
                          compact
                          disabled={busy() || !bucket.present}
                          data-testid={`cache-clear-${bucket.id}`}
                          aria-label={copy().clearLabel}
                          onClick={() => onClearBucket(bucket)}
                        >
                          {busyId() === bucket.id
                            ? CACHE_SETTINGS_COPY.clearing
                            : CACHE_SETTINGS_COPY.clearAction}
                        </DenButton>
                      </div>
                    </li>
                  );
                }}
              </For>
            </ul>

            <div
              class="den-settings-pref-row"
              data-testid="cache-clear-all-row"
              {...settingAnchor("clear-caches")}
            >
              <div class="den-settings-pref-copy">
                <span class="den-settings-pref-label">
                  {settingLabel("clear-caches")}
                </span>
                <p class="den-settings-hint">
                  {CACHE_SETTINGS_COPY.clearAllHint}{" "}
                  {CACHE_SETTINGS_COPY.durableKeepNote}
                </p>
              </div>
              <div class="den-settings-pref-control">
                <DenButton
                  type="button"
                  variant="danger"
                  compact
                  disabled={busyId() !== null || !anyPresent()}
                  data-testid="cache-clear-all"
                  aria-label={settingLabel("clear-caches")}
                  onClick={() => onClearAll()}
                >
                  {busyId() === "__all__"
                    ? CACHE_SETTINGS_COPY.clearing
                    : CACHE_SETTINGS_COPY.clearAll}
                </DenButton>
              </div>
            </div>
          </div>
        </Show>
      </Show>
    </section>
  );
}
