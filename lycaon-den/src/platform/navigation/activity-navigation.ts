import { confirmDestructive } from "../interaction/confirm-dialog.ts";

type Editor = {
  projectId: string;
  dirty: () => boolean;
  discard: () => void;
  saving: boolean;
  confirming: boolean;
  pending?: Destination;
};

type Destination = {
  open: () => void;
  cancel?: () => void;
};

let active: Editor | undefined;

// The shell and Activity share one departure decision. Even synchronous nested
// navigation (project, placement, focus) only retires the editor once.
function resume(editor: Editor, discard = false) {
  if (editor !== active || !editor.pending || editor.saving || editor.confirming) return;
  if (!discard && editor.dirty()) {
    editor.confirming = true;
    void confirmDestructive({
      title: "Discard changes?",
      message: "Your unsaved changes to this standing watch will be lost.",
      okLabel: "Discard changes",
      cancelLabel: "Keep editing",
      destructive: true,
    }).catch(() => false).then((approved) => {
      if (active !== editor) return;
      editor.confirming = false;
      if (approved) resume(editor, true);
      else {
        editor.pending?.cancel?.();
        editor.pending = undefined;
      }
    });
    return;
  }
  const destination = editor.pending;
  active = undefined;
  editor.discard();
  destination.open();
}

export function ownActivityDraft(projectId: string, dirty: () => boolean, discard: () => void) {
  active?.pending?.cancel?.();
  const editor: Editor = { projectId, dirty, discard, saving: false, confirming: false };
  active = editor;
  return {
    submitting() { editor.saving = true; },
    failed() {
      editor.saving = false;
      resume(editor);
    },
    saved(showSaved: () => void) {
      if (editor !== active) return;
      active = undefined;
      if (editor.pending) {
        editor.discard();
        editor.pending.open();
      } else showSaved();
    },
    retire() {
      if (editor !== active) return;
      active = undefined;
      editor.pending?.cancel?.();
    },
  };
}

export function navigateFromActivity(
  open: () => void,
  retainProject?: string,
  cancel?: () => void,
): void {
  const editor = active;
  if (!editor || editor.projectId === retainProject) return open();
  editor.pending?.cancel?.();
  editor.pending = { open, cancel };
  resume(editor);
}

// Session callers await hydration. Superseding or declining a visit settles
// that caller with false without ever starting the session switch.
export function navigateSessionFromActivity(
  open: () => Promise<boolean | void>,
  retainProject?: string,
): Promise<boolean> {
  return new Promise<boolean>((resolve, reject) => {
    navigateFromActivity(() => {
      try {
        resolve(Promise.resolve(open()).then((result) => result !== false));
      } catch (error) {
        reject(error instanceof Error ? error : new Error(String(error)));
      }
    }, retainProject, () => resolve(false));
  });
}
