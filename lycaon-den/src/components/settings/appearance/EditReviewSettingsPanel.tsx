import { createSettingsDraft } from "../../../settings/settings-draft.ts";
import { For, Show, createEffect, createMemo, untrack } from "solid-js";
import type { LycaonClient } from "../../../api/client.ts";
import type { ContentReviewRule } from "../../../api/types.ts";
import type { AppStore } from "../../../store/app-state-model.ts";
import type { SettingsStore } from "../../../store/settings-store.ts";
import { createSettingsAutoSave } from "../../../settings/settings-auto-save.ts";
import { SETTINGS_EDITOR_COPY } from "../../../settings/editor/settings-editor-copy.ts";
import { resolveEditorSettingsScope } from "../../../settings/settings-scope.ts";
import type { createProjectsStore } from "../../../store/projects-store.ts";
import { DenButton } from "../../primitives/DenButton.tsx";
import { DenInput } from "../../primitives/DenInput.tsx";
import { SettingsEditorTitle, EditReviewIcon } from "../SettingsEditorTitle.tsx";
import { chromeProps } from "../../../styling/ui-chrome.ts";
import { ProjectSettingsRejected } from "../ProjectSettingsRejected.tsx";
import { SettingsGovernedGroup } from "../SettingsGovernedGroup.tsx";
import { PROJECT_SETTINGS_REJECTED_COPY } from "../../../settings/project-settings-rejected-copy.ts";

type ProjectsStore = ReturnType<typeof createProjectsStore>;

type Props = {
  client: LycaonClient;
  appStore: AppStore;
  settingsStore: SettingsStore;
  projects: ProjectsStore;
  projectId?: string;
  alwaysProjectScope?: boolean;
};

function cloneRules(rules: readonly ContentReviewRule[]): ContentReviewRule[] {
  return JSON.parse(JSON.stringify(rules)) as ContentReviewRule[];
}

export function EditReviewSettingsPanel(props: Props) {
  const draftState = createSettingsDraft<ContentReviewRule[]>([]);
  const rules = draftState.value;
  const setRules = draftState.set;
  const rejected = () => props.settingsStore.state.review?.rejected ?? [];

  const autoSave = createSettingsAutoSave({
    isReady: () => props.settingsStore.state.review != null && rejected().length === 0,
    isDirty: () => {
      const review = props.settingsStore.state.review;
      if (!review) return false;
      return JSON.stringify(review.review_paths) !== JSON.stringify(rules());
    },
    save: async () => {
      const { projectId } = resolveEditorSettingsScope(
        props.alwaysProjectScope,
        undefined,
        props.projects.state.projects,
        props.projectId,
      );
      props.settingsStore.actions.setError(undefined);
      try {
        const updated = await props.client.updateReviewSettings({ review_paths: rules() }, projectId);
        props.settingsStore.actions.setReview(updated);
      } catch (err) {
        props.settingsStore.actions.setError(
          err instanceof Error ? err.message : String(err),
        );
      }
    },
  });

  createEffect(() => props.settingsStore.state.review, (review) => {
    if (review) draftState.receive(cloneRules(review.review_paths), autoSave.runSynced);
  });
  createEffect(
    () => [rules(), props.settingsStore.state.review] as const,
    () => untrack(autoSave.schedule),
  );

  const indices = createMemo(() => Array.from({ length: rules().length }, (_, index) => index));

  const addRule = () => {
    setRules((prev) => [...prev, { tool: "", path: "" }]);
  };

  const updateRule = (index: number, patch: Partial<ContentReviewRule>) => {
    setRules((prev) =>
      prev.map((row, i) => (i === index ? { ...row, ...patch } : row)),
    );
  };

  const removeRule = (index: number) => {
    setRules((prev) => prev.filter((_, i) => i !== index));
  };

  return (
    <div class="den-settings-editor" data-testid="edit-review-settings">
      <SettingsEditorTitle icon={<EditReviewIcon />}>Edit review</SettingsEditorTitle>
      <p class="den-settings-hint">
        Edits whose path matches a rule below pause for review before they land on
        disk. Everything else applies directly.
      </p>
      <ProjectSettingsRejected
        rows={rejected()}
        consequence={PROJECT_SETTINGS_REJECTED_COPY.review}
        testId="edit-review-rejected"
      />

      <SettingsGovernedGroup label="Review these paths" active={rejected().length === 0} inset={false}>
      <section class="den-settings-section">
        <h3 class="den-settings-subhead" {...chromeProps()}>Review these paths</h3>
        <p class="den-settings-hint">
          Path glob is required; leave Tool blank to review any edit to that path.
        </p>
        <ul class="den-settings-rules den-settings-rules-pairs">
          <li class="den-settings-rules-head" aria-hidden="true">
            <div class="den-settings-rules-row">
              <span>Tool (optional)</span>
              <span>Path glob</span>
              <span />
            </div>
          </li>
          <For each={indices()}>
            {(index) => (
              <li>
                <div class="den-settings-rules-row">
                  <DenInput
                    kind="rules"
                    aria-label="Tool"
                    placeholder="any"
                    value={rules()[index]?.tool ?? ""}
                    onInput={(e) =>
                      updateRule(index, { tool: e.currentTarget.value })
                    }
                  />
                  <DenInput
                    kind="rules"
                    aria-label="Path glob"
                    data-testid={`edit-review-path-${index}`}
                    placeholder="infra/**"
                    value={rules()[index]?.path ?? ""}
                    onInput={(e) =>
                      updateRule(index, { path: e.currentTarget.value })
                    }
                  />
                  <DenButton variant="danger" onClick={() => removeRule(index)}>
                    Remove
                  </DenButton>
                </div>
              </li>
            )}
          </For>
        </ul>
        <div class="den-settings-actions">
          <DenButton
            variant="secondary"
            data-testid="edit-review-add-rule"
            onClick={addRule}
          >
            Add path
          </DenButton>
        </div>
      </section>
      </SettingsGovernedGroup>

      <Show when={props.settingsStore.state.review?.merged_from}>
        {(mergedFrom) => (
          <p class="den-settings-hint">Merged from: {mergedFrom().join(", ")}</p>
        )}
      </Show>

      <Show when={autoSave.saving()}>
        <p class="den-settings-hint" data-testid="edit-review-saving">
          {SETTINGS_EDITOR_COPY.saving}
        </p>
      </Show>
    </div>
  );
}
