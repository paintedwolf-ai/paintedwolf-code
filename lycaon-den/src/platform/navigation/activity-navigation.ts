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
  cancel: () => void;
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
        editor.pending?.cancel();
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
  active?.pending?.cancel();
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
      editor.pending?.cancel();
    },
  };
}

export function navigateFromActivity<T>(
  open: () => T,
  retainProject?: string,
): T | Promise<Awaited<T> | undefined> {
  const editor = active;
  if (!editor || editor.projectId === retainProject) return open();
  editor.pending?.cancel();
  return new Promise<Awaited<T> | undefined>((resolve, reject) => {
    editor.pending = {
      open: () => {
        try { void Promise.resolve(open()).then(resolve, reject); }
        catch (error) { reject(error); }
      },
      cancel: () => resolve(undefined),
    };
    resume(editor);
  });
}
