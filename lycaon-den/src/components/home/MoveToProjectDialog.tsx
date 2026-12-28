import { ChromeDragSurface } from "../shell/ChromeDragSurface.tsx";
import { chromeProps } from "../../styling/ui-chrome.ts";
import { Show, createEffect, createSignal } from "solid-js";
import { DenButton } from "../primitives/DenButton.tsx";
import { DenCheckboxControl } from "../primitives/DenCheckbox.tsx";
import {
  createModalFocusTrap,
  shellChromeInertTargets,
} from "../../platform/interaction/modal-focus-trap.ts";
import { focusRegion } from "../../shortcuts/focus-region.ts";

type Props = {
  open: boolean;
  busy?: boolean;
  error?: string | null;
  onPickFolder: () => Promise<string | null>;
  onSubmit: (args: { rootPath: string; initGit: boolean }) => void;
  onClose: () => void;
};

/** Moves a draft's scratch work into a chosen empty folder and saves the project. */
export function MoveToProjectDialog(props: Props) {
  let dialogEl: HTMLDivElement | undefined;
  const [folder, setFolder] = createSignal("");
  const [initGit, setInitGit] = createSignal(true);
  const [picking, setPicking] = createSignal(false);
  let openEpoch = 0;

  createEffect(() => props.open, () => {
    openEpoch += 1;
    setFolder("");
    setInitGit(true);
    setPicking(false);
  });

  const pick = async () => {
    if (props.busy || picking() || !props.open) return;
    const epoch = openEpoch;
    setPicking(true);
    try {
      const picked = await props.onPickFolder();
      if (epoch !== openEpoch || !props.open) return;
      if (picked) setFolder(picked);
    } finally {
      if (epoch === openEpoch) setPicking(false);
    }
  };

  createModalFocusTrap(
    () => props.open,
    () => dialogEl,
    {
      onEscape: () => {
        if (!props.busy) props.onClose();
      },
      inertTarget: () => shellChromeInertTargets(),
      fallbackFocus: () => focusRegion("composer"),
    },
  );

  return (
    <Show when={props.open}>
      <div
        class="den-dialog-backdrop"
        onClick={(e) => {
          if (e.target === e.currentTarget && !props.busy) props.onClose();
        }}
      >
        <ChromeDragSurface class="den-dialog-backdrop__chrome-drag" />
        <div ref={dialogEl} class="den-dialog" role="dialog" aria-modal="true" aria-labelledby="move-project-title" data-testid="move-project-dialog">
          <header class="den-dialog__header" {...chromeProps()}>
            <h2 id="move-project-title">Move this chat into a project</h2>
          </header>
          <p class="den-dialog__hint">
            Pick an empty folder to keep your work. Everything from this chat moves in,
            and the project tracks that folder from now on.
          </p>

          <label class="den-dialog__label">Destination folder</label>
          <div class="den-dialog__pick">
            <span
              class={["den-dialog__pick-path", { "den-dialog__pick-path--empty": !folder() }]}
              data-testid="move-project-folder"
            >
              {folder() || "No folder chosen"}
            </span>
            <DenButton
              variant="secondary"
              compact
              data-testid="move-project-choose"
              onClick={() => void pick()}
              disabled={props.busy || picking()}
            >
              Choose…
            </DenButton>
          </div>

          <label class="den-dialog__check">
            <DenCheckboxControl
              checked={initGit()}
              onChange={(e) => setInitGit(e.currentTarget.checked)}
              data-testid="move-project-init-git"
            />
            Initialise git in the folder
          </label>

          <Show when={props.error}>
            <p class="den-dialog__error" data-testid="move-project-error">{props.error}</p>
          </Show>

          <footer class="den-dialog__footer">
            <DenButton data-testid="cancel" variant="ghost" onClick={() => props.onClose()} disabled={props.busy}>
              Cancel
            </DenButton>
            <DenButton
              variant="primary"
              data-testid="move-project-submit"
              disabled={!folder().trim() || props.busy}
              onClick={() => props.onSubmit({ rootPath: folder().trim(), initGit: initGit() })}
            >
              {props.busy ? "Moving…" : "Move & keep project"}
            </DenButton>
          </footer>
        </div>
      </div>
    </Show>
  );
}
