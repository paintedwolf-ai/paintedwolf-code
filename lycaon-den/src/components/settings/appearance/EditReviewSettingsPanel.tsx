import { settingsChangedMeanwhile } from "../../../settings/settings-changed.ts";
import { createSettingsDraft } from "../../../settings/settings-draft.ts";
import { For, Show, createEffect, createMemo, untrack } from "solid-js";
import type { LycaonClient } from "../../../api/client.ts";
import type { ContentReviewRule, InheritedContentReviewRule } from "../../../api/types.ts";
import type { AppStore } from "../../../store/app-state-model.ts";
import type { SettingsStore } from "../../../store/settings-store.ts";
import { createSettingsAutoSave } from "../../../settings/settings-auto-save.ts";
import { SETTINGS_EDITOR_COPY } from "../../../settings/editor/settings-editor-copy.ts";
import { resolveEditorSettingsScope } from "../../../settings/settings-scope.ts";
import type { createProjectsStore } from "../../../store/projects-store.ts";
import { revealTypedPathInFileManager } from "../../../platform/files/reveal-in-file-manager.ts";
import { DenButton } from "../../primitives/DenButton.tsx";
import { DenInput } from "../../primitives/DenInput.tsx";
import { SettingsEditorTitle, EditReviewIcon } from "../SettingsEditorTitle.tsx";
import { chromeProps } from "../../../styling/ui-chrome.ts";
import { ProjectSettingsRejected } from "../ProjectSettingsRejected.tsx";
import { SettingsGovernedGroup } from "../SettingsGovernedGroup.tsx";
import { PROJECT_SETTINGS_REJECTED_COPY } from "../../../settings/project-settings-rejected-copy.ts";

const EDIT_REVIEW_ORIGIN_COPY: Record<InheritedContentReviewRule["origin"], string> = {
  bundled: "Built in",
  global: "All projects",
};

type ProjectsStore = ReturnType<typeof createProjectsStore>;

type Props = {
  client: LycaonClient;
  appStore: AppStore;
  settingsStore: SettingsStore;
  projects: ProjectsStore;
  projectDir?: string;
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

  const showStored = async (projectId?: string) => {
    const review = await props.client.getReviewSettings(projectId).catch(() => undefined);
    if (!review) return;
    draftState.replace(cloneRules(review.review_paths), review.review_paths_version);
    props.settingsStore.actions.setReview(review);
  };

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
        props.projectDir,
        props.projects.state.projects,
      );
      props.settingsStore.actions.setError(undefined);
      try {
        const updated = await props.client.updateReviewSettings(
          { review_paths: rules(), review_paths_version: draftState.version() },
          projectId,
        );
        draftState.stored(updated.review_paths_version);
        props.settingsStore.actions.setReview(updated);
      } catch (err) {
        if (settingsChangedMeanwhile(err)) await showStored(projectId);
        props.settingsStore.actions.setError(
          err instanceof Error ? err.message : String(err),
        );
      }
    },
  });

  createEffect(() => props.settingsStore.state.review, (review) => {
    if (review) draftState.receive(cloneRules(review.review_paths), autoSave.runSynced, review.review_paths_version);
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

  const removeSkip = async (id: string) => {
    const { projectId } = resolveEditorSettingsScope(
      props.alwaysProjectScope,
      props.projectDir,
      props.projects.state.projects,
    );
    if (!projectId) return;
    props.settingsStore.actions.setError(undefined);
    try {
      props.settingsStore.actions.setReview(await props.client.deleteReviewSkip(id, projectId));
    } catch (err) {
      props.settingsStore.actions.setError(err instanceof Error ? err.message : String(err));
    }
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
          <For each={props.settingsStore.state.review?.inherited_review_paths}>
            {(inherited) => (
              <li data-testid="edit-review-inherited">
                <div class="den-settings-rules-row">
                  <DenInput kind="rules" aria-label="Tool" placeholder="any" disabled value={inherited.rule.tool ?? ""} />
                  <DenInput kind="rules" aria-label="Path glob" disabled value={inherited.rule.path} />
                  <Show when={inherited.file} keyed fallback={<span>{EDIT_REVIEW_ORIGIN_COPY[inherited.origin]}</span>}>
                    {(file) => (
                      <DenButton variant="secondary" onClick={() => void revealTypedPathInFileManager(file)}>
                        {EDIT_REVIEW_ORIGIN_COPY[inherited.origin]}
                      </DenButton>
                    )}
                  </Show>
                </div>
              </li>
            )}
          </For>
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

      <Show when={props.settingsStore.state.review?.skips.length}>
        <section class="den-settings-section" data-testid="edit-review-skips">
          <h3 class="den-settings-subhead" {...chromeProps()}>Skipped files</h3>
          <ul class="den-settings-rules den-settings-rules-pairs">
            <For each={props.settingsStore.state.review?.skips}>
              {(skip) => (
                <li>
                  <div class="den-settings-rules-row">
                    <DenInput kind="rules" aria-label="Skipped file" disabled value={skip.path} />
                    <span />
                    <DenButton variant="danger" onClick={() => void removeSkip(skip.id)}>
                      Remove
                    </DenButton>
                  </div>
                </li>
              )}
            </For>
          </ul>
        </section>
      </Show>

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
