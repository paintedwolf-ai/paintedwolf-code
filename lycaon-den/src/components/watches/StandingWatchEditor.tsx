import { Show, createSignal, onCleanup, onSettled } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import { isApiErrorCode } from "../../api/http.ts";
import type { StandingWatch } from "../../api/types.ts";
import { observeSharedContentBox } from "../../layout/shared-resize-observer.ts";
import { focusWithoutScroll } from "../../platform/interaction/focus.ts";
import { navigateFromActivity, ownActivityDraft } from "../../platform/navigation/activity-navigation.ts";
import { useNow } from "../../time/now.ts";
import { editPatch, usesFolders } from "../../watches/watch-draft.ts";
import { formatHostWatchError } from "../../watches/watch-format.ts";
import type { StandingWatchEditorSeed } from "../../watches/watch-schedule-preview.ts";
import { saveStandingDraft } from "../../watches/watch-submission.ts";
import { projectWatchesFor, refreshProjectWatches, sessionWatchesFor } from "../../watches/watches-store.ts";
import { DenButton } from "../primitives/DenButton.tsx";
import { DenCheckbox } from "../primitives/DenCheckbox.tsx";
import { DenField } from "../primitives/DenField.tsx";
import { DenInput } from "../primitives/DenInput.tsx";
import { DenTextarea } from "../primitives/DenTextarea.tsx";
import { Scrollport } from "../primitives/Scrollport.tsx";
import { StandingWatchConditionFields } from "./StandingWatchConditionFields.tsx";
import { WatchPreview } from "./WatchPreview.tsx";
import { WatchRunFields } from "./WatchRunFields.tsx";
import { createWatchForm } from "./watch-form.ts";

type Props = {
  projectId: string;
  seed: StandingWatchEditorSeed;
  existingWatch?: StandingWatch;
  client: () => LycaonClient | null;
  canSave: boolean;
  onReload: () => void;
  onDiscard: () => void;
  onSaved: (watch: StandingWatch) => void;
  onCancel: () => void;
};

export function StandingWatchEditor(props: Props) {
  const seed = props.seed;
  const form = createWatchForm(props.projectId, props.client, seed);
  const { fields, draft, change } = form;
  const [saving, setSaving] = createSignal(false);
  const [conflict, setConflict] = createSignal(false);
  const [error, setError] = createSignal<string | null>(null);
  let submitting = false;
  let retired = false;
  let nameInput!: HTMLInputElement;
  const owner = ownActivityDraft(props.projectId, () => conflict() || form.dirty(), props.onDiscard);
  onCleanup(() => {
    retired = true;
    owner.retire();
  });
  let viewport!: HTMLElement;
  const keepFieldInView = () => {
    const focused = document.activeElement;
    if (!focused || !viewport.contains(focused)) return;
    const field = focused.closest("label") ?? focused;
    const box = viewport.getBoundingClientRect();
    const bounds = field.getBoundingClientRect();
    if (bounds.height > box.height) return;
    if (bounds.bottom > box.bottom) viewport.scrollTop += Math.ceil(bounds.bottom - box.bottom);
    else if (bounds.top < box.top) viewport.scrollTop -= Math.ceil(box.top - bounds.top);
  };
  onSettled(() => {
    focusWithoutScroll(nameInput);
    return observeSharedContentBox(viewport, keepFieldInView);
  });

  const now = useNow("minute", () => Boolean(seed.keepSource));
  const missing = (at = now()) => {
    if (seed.watchId) {
      const current = projectWatchesFor(props.projectId).standingById.get(seed.watchId);
      if (!current || current.state === "completed") return true;
    }
    const source = seed.keepSource;
    if (!source) return false;
    const watch = sessionWatchesFor(source.sessionId).byHandle.get(source.handle);
    return !watch?.keepable || Date.parse(watch.expires_at) <= at || watch.state !== "live" || watch.project_id !== props.projectId
      || watch.standing_draft?.replaces !== seed.watchId;
  };
  const blocked = () => !props.canSave || conflict() || missing() ||
    (!!seed.watchId && !(seed.revision && seed.revision > 0));
  const takeover = () => seed.enableDisabledTakeover || props.existingWatch?.state === "disabled";
  const submit = async (event: SubmitEvent) => {
    event.preventDefault();
    const client = props.client();
    if (!client || submitting || blocked() || missing(Date.now())) return;
    const snapshot = draft();
    const local = form.validate(snapshot);
    setError(null);
    if ("field" in local) return form.report(local);
    if (seed.mode === "keep" && takeover() && !snapshot.enable) {
      return form.report({ field: "enable", reason: "Acknowledge that you will enable this watch and take ownership." });
    }
    submitting = true;
    owner.submitting();
    setSaving(true);
    try {
      const value = usesFolders(snapshot) ? await form.revalidate(snapshot, client) : local;
      if (retired) return;
      if (blocked() || client !== props.client() || draft() !== snapshot) {
        owner.failed();
        return;
      }
      if ("field" in value) {
        form.report(value);
        owner.failed();
        return;
      }
      if (seed.mode === "edit" && seed.watchId && seed.revision && seed.revision > 0) {
        const patch = editPatch(seed, value, seed.revision, snapshot.enable);
        if (Object.keys(patch).length <= 1) {
          const existing = props.existingWatch;
          if (existing) owner.saved(() => props.onSaved(existing));
          else owner.saved(() => props.onCancel());
          return;
        }
      }
      const saved = await saveStandingDraft(client, props.projectId, seed, value, snapshot.enable);
      owner.saved(() => props.onSaved(saved));
    } catch (caught) {
      if (retired) return;
      if (isApiErrorCode(caught, ["watch_revision_conflict"])) {
        setConflict(true);
        void refreshProjectWatches(client, props.projectId);
      }
      setError(formatHostWatchError(caught));
      owner.failed();
    } finally {
      submitting = false;
      if (!retired) setSaving(false);
    }
  };
  return (
    <form class="den-stage-activity-editor" data-testid="standing-watch-editor" novalidate onSubmit={event => void submit(event)}>
      <Scrollport class="den-stage-activity-scroll" contentClass="den-stage-activity-content"
        viewportRef={element => { viewport = element; }}
        viewport={{ "data-testid": "activity-editor-viewport", onFocusIn: keepFieldInView }}>
        <Show when={!props.client()}><p class="den-stage-activity-hint" role="status">Reconnecting to backend…</p></Show>
        <Show when={missing()}><p role="alert">This watch is no longer available.</p></Show>
        <Show when={seed.mode === "keep" && seed.watchId}>
          <p class="den-stage-activity-hint">Replacing this watch resets its timing and cancels runs that haven’t been admitted.</p>
        </Show>
        <Show when={seed.mode === "edit" && seed.watchId}>
          <p class="den-stage-activity-hint" data-testid="standing-watch-edit-cancel-hint">
            Saving changes cancels pending or queued runs that haven’t started.
          </p>
        </Show>
        <fieldset disabled={saving()} class="den-stage-activity-fields" inert={saving()}>
          <legend class="sr-only">Standing watch</legend>
          <DenField label={seed.changedFields.has("name") ? "Name (changed)" : "Name"}>
            <DenInput id={fields.id("name")} ref={nameInput} placeholder="Review failed checks" required aria-describedby={fields.describedBy("name")}
              data-testid="standing-watch-name-input" value={draft().name}
              onInput={event => change({ name: event.currentTarget.value })} />
          </DenField>
          <DenField label={seed.changedFields.has("prompt") ? "Prompt (changed)" : "Prompt"}>
            <DenTextarea id={fields.id("prompt")} required rows={3} placeholder="What should the agent do each time this watch runs?" aria-describedby={fields.describedBy("prompt")}
              data-testid="standing-watch-prompt-input" value={draft().prompt}
              onInput={event => change({ prompt: event.currentTarget.value })} />
          </DenField>
          <StandingWatchConditionFields fields={fields} conditions={draft().conditions} zone={draft().timeZone}
            highlighted={seed.changedFields.has("schedule")} onChange={conditions => change({ conditions })} />
          <WatchPreview fields={fields} draft={draft()} seed={seed} basis={props.existingWatch}
            editing={form.zone()} edit={form.editZone} change={timeZone => change({ timeZone })} />
          <WatchRunFields hasPrimaryRoot={form.hasPrimaryRoot()} fields={fields} draft={draft()} seed={seed} change={change} workflows={form.workflows()}
            workflowError={form.workflowError()} reloadWorkflows={form.reloadWorkflows}
            expanded={form.settings()} toggle={form.toggleSettings} />
          <Show when={takeover()}>
            <DenCheckbox data-testid="standing-watch-enable-takeover" id={fields.id("enable")}
              aria-describedby={fields.describedBy("enable")} checked={draft().enable}
              onChange={event => change({ enable: event.currentTarget.checked })}>
              Enable and take ownership{seed.mode === "keep" ? " (required)" : ""}
            </DenCheckbox>
          </Show>
        </fieldset>
      </Scrollport>
      <footer class="den-stage-activity-footer">
        <Show when={form.problem()?.reason || error()}>
          <p role="alert" id={fields.id("error")} class="text-den-caption text-den-err" data-testid="standing-watch-editor-error">
            {form.problem()?.reason || error()}
          </p>
        </Show>
        <Show when={conflict() && !missing()}>
          <DenButton type="button" variant="secondary" compact disabled={!props.canSave}
            onClick={() => void navigateFromActivity(props.onReload)}>Reload latest</DenButton>
        </Show>
        <DenButton type="button" variant="secondary" compact disabled={saving()}
          data-testid="standing-watch-editor-cancel" onClick={() => {
            if (!submitting) props.onCancel();
          }}>Cancel</DenButton>
        <DenButton type="submit" variant="primary" compact disabled={saving() || blocked()}
          data-testid="standing-watch-editor-save">
          {saving() ? "Saving…" : seed.mode === "keep" ? "Keep" : "Save standing watch"}
        </DenButton>
      </footer>
    </form>
  );
}
