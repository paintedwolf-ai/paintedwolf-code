import { Show, createEffect, createMemo, createSignal } from "solid-js";
import type { AppStore } from "../../store/app-state-model.ts";
import { useSettingsBackend } from "../../settings/settings-backend.ts";
import { BrowseStagePanel } from "../browse/BrowseStagePanel.tsx";
import type { StageBack } from "../shell/StageBackChip.tsx";
import { ExtensionsSettingsPanel } from "../settings/extensions/ExtensionsSettingsPanel.tsx";
import { requestFirstTimeTip } from "../../first-time-tips/first-time-tips-service.ts";

type Props = {
  projectId: string;
  appStore: AppStore;
  onOpenScanners?: () => void;
  /** Set when a routed jump (Crossbar go-to, card CTA) landed here. */
  back?: StageBack | null;
};

/** Project Context → Extensions — Active / Installed / Config for this workspace. */
export function ProjectExtensionsView(props: Props) {
  const { client } = useSettingsBackend(props.appStore);
  const target = createMemo(() => {
    const connection = client();
    return connection ? { connection, projectId: props.projectId } : undefined;
  }, { equals: (a, b) => a?.connection === b?.connection && a?.projectId === b?.projectId });
  const [readyFor, setReadyFor] = createSignal<NonNullable<ReturnType<typeof target>>>();
  const catalogReady = () => !!target() && readyFor() === target();
  createEffect(() => undefined, () => { requestFirstTimeTip("project-extensions"); });

  return (
    <section
      class="project-extensions-view"
      data-testid="project-extensions-view"
    >
      <BrowseStagePanel
        appStore={props.appStore}
        back={props.back}
        scrollHost="main"
        contentReady={catalogReady}
      >
        <Show when={target()} keyed>
          {(view) => (
            <ExtensionsSettingsPanel
              client={view.connection}
              surface="project"
              projectId={view.projectId}
              extensionsRevision={() => props.appStore.state.extensionsRevision}
              onOpenScanners={props.onOpenScanners}
              onReadyChange={(ready) => setReadyFor(ready ? view : undefined)}
            />
          )}
        </Show>
      </BrowseStagePanel>
    </section>
  );
}
