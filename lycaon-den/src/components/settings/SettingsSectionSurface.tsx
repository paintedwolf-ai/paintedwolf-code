import { createEffect } from "solid-js";
import type { JSX } from "@solidjs/web";
import type { LycaonClient } from "../../api/client.ts";
import type { Project } from "../../api/types.ts";
import type { SettingsStore } from "../../store/settings-store.ts";
import { loadSettingsPanel, type SettingsStorePanel } from "../../settings/settings-actions.ts";
import { usePresentationParticipant } from "../../ui/presentation-context.tsx";
import { useResidentLive } from "../../ui/resident-activity.ts";

/** Starts required section acquisition before evaluating the section's render tree. */
export function SettingsSectionSurface(props: {
  panel?: SettingsStorePanel;
  client: LycaonClient | null;
  store: SettingsStore;
  projects: readonly Project[];
  projectId?: string;
  projectDir?: string;
  projectScope?: boolean;
  /** Changes when the host reports that these settings changed; the panel is then read again. */
  revision?: number;
  children: JSX.Element;
}) {
  const live = useResidentLive();
  usePresentationParticipant("settings-data", () => !props.panel || !props.client || props.store.panelReady(props.client, props.panel), {
    notice: () => {
      const message = props.client && props.panel ? props.store.panelError(props.client, props.panel) : undefined;
      return message ? { tone: "error", message } : null;
    },
    retry: () => {
      if (!props.client || !props.panel) return;
      props.store.invalidate();
      void loadSettingsPanel(props.store, props.client, props.projects, props.panel, props.projectDir, {
        alwaysProjectScope: props.projectScope,
        projectId: props.projectId,
      });
    },
  });
  let activated = false;
  let readRevision: number | undefined;
  createEffect(
    () => [live(), props.client, props.panel, props.store, props.projectId, props.revision] as const,
    ([active, client, panel, store, projectId, revision]) => {
      if (!active || !client || !panel) return;
      const changedOnHost = activated && revision !== readRevision;
      if (activated) store.invalidate();
      activated = true;
      readRevision = revision;
      void loadSettingsPanel(store, client, props.projects, panel, props.projectDir, {
        alwaysProjectScope: props.projectScope,
        projectId,
        bypassSharedRead: changedOnHost,
      });
    },
  );
  return <>{props.children}</>;
}
