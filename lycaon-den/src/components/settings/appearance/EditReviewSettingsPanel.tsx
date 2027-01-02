import { For, Show, createMemo } from "solid-js";
import type { LycaonClient } from "../../../api/client.ts";
import { LycaonApiError } from "../../../api/http.ts";
import type { ContentReviewRule, InheritedContentReviewRule, ReviewSettingsResponse } from "../../../api/types.ts";
import { API_ERROR_CODE } from "../../../api/vocab.generated.ts";
import type { AppStore } from "../../../store/app-state-model.ts";
import type { SettingsStore } from "../../../store/settings-store.ts";
import { createSettingsDraft, type SettingsSaveOutcome } from "../../../settings/settings-draft.ts";
import { createSettingsWriter } from "../settings-write-error.ts";
import { SETTINGS_EDITOR_COPY } from "../../../settings/editor/settings-editor-copy.ts";
import {
  findProjectSettingsScope,
  resolveEditorSettingsScope,
  settingNameForScope,
  settingsScopeKey,
  storedSettingsScope,
  type ResolvedSettingsScope,
} from "../../../settings/settings-scope.ts";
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
  projectId?: string;
  alwaysProjectScope?: boolean;
};

const NO_RULES: ContentReviewRule[] = [];

function ownedRulesOf(review: ReviewSettingsResponse): ContentReviewRule[] {
  return review.owned_review_paths ?? [];
}

export function EditReviewSettingsPanel(props: Props) {
  const writer = createSettingsWriter({
    client: () => props.client,
    surface: "stage",
    showInline: (m) => props.settingsStore.actions.setError(m),
  });

  const activeScope = (): ResolvedSettingsScope | undefined =>
    props.alwaysProjectScope && props.projectId !== undefined
      ? findProjectSettingsScope(props.projectId, props.projects.state.projects)
      : resolveEditorSettingsScope(
          props.alwaysProjectScope,
          undefined,
          props.projects.state.projects,
          props.projectId,
        );
  const storeHolds = (scope: ResolvedSettingsScope) =>
    props.settingsStore.state.review !== undefined &&
    settingsScopeKey(storedSettingsScope(props.settingsStore.state.reviewProjectId)) === settingsScopeKey(scope);
  /** The stored review of the scope on screen, never the one of the scope before. */
  const storedReview = () => {
    const scope = activeScope();
    return scope && storeHolds(scope) ? props.settingsStore.state.review : undefined;
  };
  const rejected = () => storedReview()?.rejected ?? [];
  const inheritedRules = () => storedReview()?.inherited_review_paths ?? [];

  const draft = createSettingsDraft<ContentReviewRule[]>({
    scope: activeScope,
    stored: () => {
      const scope = activeScope();
      const review = storedReview();
      return scope && review
        ? {
            scope,
            value: ownedRulesOf(review),
            revision: review.revision,
            read: props.settingsStore.state.reads?.review ?? 0,
          }
        : undefined;
    },
    save: async ({ scope, value, revision }): Promise<SettingsSaveOutcome<ContentReviewRule[]>> => {
      let refreshed: ReviewSettingsResponse | undefined;
      const onScreen = () => writer.isMounted() && draft.isActive(scope);
      const captured = props.settingsStore.capture();
      const skipIds = () =>
        new Set((storeHolds(scope) ? (props.settingsStore.state.review?.skips ?? []) : []).map((skip) => skip.id));
      const skipsAtStart = skipIds();
      const publish = (review: ReviewSettingsResponse) => {
        if (!draft.isActive(scope) && !storeHolds(scope)) return;
        // The answer still lists a skip that was removed while this save ran.
        const remaining = storeHolds(scope) ? skipIds() : skipsAtStart;
        const skips = review.skips.filter((skip) => !skipsAtStart.has(skip.id) || remaining.has(skip.id));
        captured.setReview({ ...review, skips }, scope.projectId);
      };
      if (onScreen()) props.settingsStore.actions.setError(undefined);
      const updated = await writer.run({
        setting: settingNameForScope("Review settings", scope, props.projects.state.projects),
        isVisible: onScreen,
        write: async ({ client }) => {
          try {
            return await client.updateReviewSettings(
              { review_paths: value, ...(revision ? { expected_revision: revision } : {}) },
              scope.projectId,
            );
          } catch (err) {
            if (err instanceof LycaonApiError && err.code === API_ERROR_CODE.SOURCE_WRITE_CONFLICT) {
              try {
                refreshed = await client.getReviewSettings(scope.projectId);
              } catch {
                // Keep the conflict error visible even if the reload fails.
              }
            }
            throw err;
          }
        },
        rollback: () => {
          if (refreshed) publish(refreshed);
        },
        onSuccess: publish,
      });
      const answer = updated ?? refreshed;
      if (!answer) return { status: "failed" };
      return {
        status: updated ? "saved" : "conflict",
        value: ownedRulesOf(answer),
        revision: answer.revision,
      };
    },
  });
  const rules = () => draft.value() ?? NO_RULES;
  const editable = () => draft.value() !== undefined && rejected().length === 0;
  const setRules = (next: (previous: ContentReviewRule[]) => ContentReviewRule[]) => {
    if (editable()) draft.set(next);
  };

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

  const skips = () => storedReview()?.skips ?? [];

  const removeSkip = async (id: string) => {
    const scope = activeScope();
    if (!scope?.projectId) return;
    const projectId = scope.projectId;
    const current = () => writer.isMounted() && activeScope()?.projectId === projectId && storedReview() !== undefined;
    await writer.run({
      setting: settingNameForScope("Review settings", scope, props.projects.state.projects),
      isVisible: current,
      write: ({ client }) => client.deleteReviewSkip(id, projectId),
      onSuccess: () => {
        if (!current()) return;
        const review = props.settingsStore.state.review;
        if (review?.skips.some((skip) => skip.id === id)) {
          props.settingsStore.capture().setReview(
            { ...review, skips: review.skips.filter((skip) => skip.id !== id) },
            projectId,
          );
        }
      },
    });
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
      <Show when={rejected().length === 0 && draft.changedElsewhere()}>
        <section class="den-settings-section" role="alert" data-testid="edit-review-changed-elsewhere">
          <p class="den-settings-hint">
            These rules were changed elsewhere while you were editing. Your edits are not saved.
          </p>
          <DenButton
            variant="secondary"
            compact
            data-testid="edit-review-use-saved"
            onClick={() => {
              props.settingsStore.actions.setError(undefined);
              draft.discard();
            }}
          >
            Discard my edits
          </DenButton>
          <DenButton
            variant="secondary"
            compact
            data-testid="edit-review-save-mine"
            onClick={() => draft.replaceForeign()}
          >
            Replace with my rules
          </DenButton>
        </section>
      </Show>

      <SettingsGovernedGroup label="Review these paths" active={editable()} inset={false}>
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

      <Show when={inheritedRules().length > 0}>
        <section class="den-settings-section" data-testid="edit-review-inherited">
          <h3 class="den-settings-subhead" {...chromeProps()}>Inherited rules (read-only)</h3>
          <p class="den-settings-hint">
            Applied from global or bundled defaults. Edit them in Global settings.
          </p>
          <ul class="den-settings-rules den-settings-rules-pairs">
            <For each={inheritedRules()}>
              {(inherited) => (
                <li>
                  <div class="den-settings-rules-row">
                    <span>{inherited.rule.tool || "any"}</span>
                    <span>{inherited.rule.path}</span>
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
          </ul>
        </section>
      </Show>

      <Show when={skips().length > 0}>
        <section class="den-settings-section" data-testid="edit-review-skips">
          <h3 class="den-settings-subhead" {...chromeProps()}>Skipped files</h3>
          <ul class="den-settings-rules den-settings-rules-pairs">
            <For each={skips()}>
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

      <Show when={storedReview()?.merged_from}>
        {(mergedFrom) => (
          <p class="den-settings-hint">Merged from: {mergedFrom().join(", ")}</p>
        )}
      </Show>

      <Show when={draft.saving()}>
        <p class="den-settings-hint" data-testid="edit-review-saving">
          {SETTINGS_EDITOR_COPY.saving}
        </p>
      </Show>
    </div>
  );
}
