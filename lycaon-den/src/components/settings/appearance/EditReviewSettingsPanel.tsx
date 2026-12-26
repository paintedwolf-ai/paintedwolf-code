import { For, Show, createMemo } from "solid-js";
import type { LycaonClient } from "../../../api/client.ts";
import type { ContentReviewRule } from "../../../api/types.ts";
import type { SettingsStore } from "../../../store/settings-store.ts";
import { defineSettingsForm, useSettingsForm } from "../../../settings/settings-form.ts";
import { SETTINGS_EDITOR_COPY } from "../../../settings/editor/settings-editor-copy.ts";
import { DenButton } from "../../primitives/DenButton.tsx";
import { DenInput } from "../../primitives/DenInput.tsx";
import { SettingsEditorTitle, EditReviewIcon } from "../SettingsEditorTitle.tsx";
import { chromeProps } from "../../../styling/ui-chrome.ts";
import { ProjectSettingsRejected } from "../ProjectSettingsRejected.tsx";
import { SettingsGovernedGroup } from "../SettingsGovernedGroup.tsx";
import { PROJECT_SETTINGS_REJECTED_COPY } from "../../../settings/project-settings-rejected-copy.ts";

type Props = {
  client: LycaonClient;
  settingsStore: SettingsStore;
};

function normalizeRule(rule: ContentReviewRule): ContentReviewRule {
  const next: ContentReviewRule = { ...rule };
  if (!next.tool) delete next.tool;
  return next;
}

/** The host trims each rule and keeps only those that name a path. */
function finishedRules(rules: readonly ContentReviewRule[]): ContentReviewRule[] {
  return rules.flatMap((rule) => {
    const path = rule.path.trim();
    if (!path) return [];
    const tool = rule.tool?.trim() ?? "";
    const next: ContentReviewRule = { ...rule, path };
    if (tool) next.tool = tool;
    else delete next.tool;
    return [next];
  });
}

const reviewForm = defineSettingsForm({
  read: ({ review }) => review && { review_paths: review.review_paths },
  finished: ({ review_paths }) => ({ review_paths: finishedRules(review_paths) }),
  locked: ({ review }) => (review?.rejected?.length ?? 0) > 0,
  send: (client, fields, projectId) => client.updateReviewSettings(fields, projectId),
  receive: (actions, review) => actions.setReview(review),
});

export function EditReviewSettingsPanel(props: Props) {
  const form = useSettingsForm(reviewForm, props);
  const rules = () => form.value()?.review_paths ?? [];
  const setRules = (review_paths: ContentReviewRule[]) => form.edit({ review_paths });
  const rejected = () => props.settingsStore.state.review?.rejected ?? [];

  const indices = createMemo(() => Array.from({ length: rules().length }, (_, index) => index));

  const addRule = () => {
    setRules([...rules(), { path: "" }]);
  };

  const updateRule = (index: number, patch: Partial<ContentReviewRule>) => {
    setRules(rules().map((row, i) => (i === index ? normalizeRule({ ...row, ...patch }) : row)));
  };

  const removeRule = (index: number) => {
    setRules(rules().filter((_, i) => i !== index));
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

      <Show when={form.saving()}>
        <p class="den-settings-hint" data-testid="edit-review-saving">
          {SETTINGS_EDITOR_COPY.saving}
        </p>
      </Show>
    </div>
  );
}
