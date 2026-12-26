import { Show, createEffect, createSignal, untrack } from "solid-js";
import { DenButton } from "../../components/primitives/DenButton.tsx";
import type { FileVersionTarget } from "../commands/file-mutations.ts";
import {
  dismissFileUndoToast,
  getFileUndoToast,
  subscribeFileUndoToast,
} from "./file-undo-toast.ts";

type Props = {
  projectId: string;
  onUndo: (undo: FileVersionTarget) => void;
};

export function FileUndoToast(props: Props) {
  const [toast, setToast] = createSignal(getFileUndoToast(untrack(() => props.projectId)));
  createEffect(() => props.projectId.trim(), (projectId) => {
    setToast(getFileUndoToast(projectId));
    return subscribeFileUndoToast((id) => {
      if (id === projectId) setToast(getFileUndoToast(projectId));
    });
  });

  return (
    <Show keyed when={toast()}>
      {(held) => (
        <div
          class="den-file-undo-toast"
          data-testid="file-undo-toast"
          role="status"
        >
          <span class="den-file-undo-toast__label">{held.label}</span>
          <DenButton
            variant="primary"
            compact
            data-testid="file-undo-action"
            onClick={() => {
              const undo = held.undo;
              dismissFileUndoToast(props.projectId, held.id);
              props.onUndo(undo);
            }}
          >
            Undo
          </DenButton>
        </div>
      )}
    </Show>
  );
}
