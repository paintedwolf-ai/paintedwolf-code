import { Show, onCleanup } from "solid-js";
import type { JSX } from "@solidjs/web";
import type { LycaonClient } from "../../api/client.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { useSettingsBackend } from "../../settings/settings-backend.ts";
import {
  isRegionEntry,
  regionEntryTarget,
  registerFocusRegion,
  releaseFocusRegion,
} from "../../shortcuts/focus-region.ts";
import { surfaceRevealDom, useSurfaceReveal } from "../../ui/surface-reveal.ts";
import { ChromeCloseButton } from "../shell/ChromeCloseButton.tsx";
import { StageBackChip, type StageBack } from "../shell/StageBackChip.tsx";
import { SettingsErrorHostContext, createMountedGuard } from "./settings-write-error.ts";

type Props = {
  appStore: AppStore;
  /** Set when a routed jump (card CTA, Crossbar go-to) landed here. */
  back?: StageBack | null;
  error?: string;
  errorTestId?: string;
  before?: JSX.Element;
  /** Panels that render without a connected client (e.g. local-only debug). */
  offline?: JSX.Element;
  children?: JSX.Element | ((client: LycaonClient) => JSX.Element);
  /** Exit the Settings stage (same as Escape). */
  onClose?: () => void;
  closeLabel?: string;
};

const SETTINGS_ENTRY_PRIORITY = ["input, select, textarea, button, [tabindex='0']"] as const;

/** Full-bleed settings and configuration stage. */
export function SettingsStagePanel(props: Props) {
  const { backendConnecting, client } = useSettingsBackend(props.appStore);
  const stageMounted = createMountedGuard();
  const settingsFocusClaim = {};
  let detachFocus: (() => void) | undefined;
  onCleanup(() => detachFocus?.());
  const setPanel = (element: HTMLDivElement) => {
    detachFocus?.();
    registerFocusRegion("settings", element, settingsFocusClaim);
    const onFocus = () => {
      if (!isRegionEntry(element)) return;
      regionEntryTarget(element, SETTINGS_ENTRY_PRIORITY)?.focus();
    };
    element.addEventListener("focus", onFocus);
    detachFocus = () => {
      element.removeEventListener("focus", onFocus);
      releaseFocusRegion("settings", settingsFocusClaim);
    };
  };

  // Reveal after connection settles; panels keep local loading state.
  const boot = useSurfaceReveal({
    ready: () => !backendConnecting(),
    name: "settings-stage",
  });

  const bootAttrs = () => surfaceRevealDom(boot);

  return (
    <SettingsErrorHostContext.Provider value={{ isMounted: stageMounted }}>
    <div
      class={["den-settings-panel", bootAttrs().classList]}
      tabindex="-1"
      data-boot={bootAttrs()["data-boot"]}
      aria-busy={bootAttrs()["aria-busy"] ? "true" : "false"}
      aria-hidden={bootAttrs()["aria-hidden"] ? "true" : "false"}
      inert={bootAttrs().inert}
      ref={setPanel}
    >
      <Show when={props.back} keyed>
        {(back) => (
          <div class="den-settings-stage-back">
            <StageBackChip back={back} />
          </div>
        )}
      </Show>
      <Show when={props.onClose != null}>
        <ChromeCloseButton
          class="den-settings-stage-close den-inset-icon-btn"
          label={props.closeLabel ?? "Close settings"}
          testId="settings-stage-close"
          onClick={() => props.onClose?.()}
        />
      </Show>
      {props.before}
      <Show when={props.error}>
        <p class="den-settings-warn" data-testid={props.errorTestId} role="alert">
          {props.error}
        </p>
      </Show>
      <Show when={backendConnecting()}>
        <p class="den-settings-hint" role="status">Connecting to backend…</p>
      </Show>
      {props.offline}
      <Show when={client()} keyed>
        {(c) =>
          typeof props.children === "function" ? props.children(c) : props.children
        }
      </Show>
    </div>
    </SettingsErrorHostContext.Provider>
  );
}
