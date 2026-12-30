import { For, Show, createEffect, createMemo, createSignal, onCleanup, untrack } from "solid-js";
import type { LycaonClient } from "../../../api/client.ts";
import { LycaonApiError } from "../../../api/http.ts";
import type { ContentReviewRule, ReviewSettingsResponse } from "../../../api/types.ts";
import { API_ERROR_CODE } from "../../../api/vocab.generated.ts";
import type { AppStore } from "../../../store/app-state-model.ts";
import type { SettingsStore } from "../../../store/settings-store.ts";
import { createSettingsAutoSave } from "../../../settings/settings-auto-save.ts";
import { createSettingsWriter } from "../settings-write-error.ts";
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

function ownedRulesOf(review: ReviewSettingsResponse | undefined): ContentReviewRule[] {
  if (!review) return [];
  return cloneRules(review.owned_review_paths ?? []);
}

export function EditReviewSettingsPanel(props: Props) {
  const writer = createSettingsWriter({
    client: () => props.client,
    surface: "stage",
    showInline: (m) => props.settingsStore.actions.setError(m),
  });
  const [rules, setRulesSignal] = createSignal<ContentReviewRule[]>([]);
  const [staleReview, setStaleReviewSignal] = createSignal<ReviewSettingsResponse | undefined>(undefined);
  let currentStaleReview: ReviewSettingsResponse | undefined;
  let draftVersion = 0;
  let lastSyncedVersion = 0;
  let draftBaseRevision: string | undefined;
  let baseRulesJson = "[]";
  let inFlightSaves = 0;
  let saveSeq = 0;
  let inFlightSaveId: number | undefined;
  let inFlightScopeKey: string | undefined;
  let inFlightPayloadJson: string | undefined;
  let pendingTrailingSave:
    | {
        waitsForSaveId: number;
        projectId: string | undefined;
        scopeKey: string;
        payloadRules: ContentReviewRule[];
        savedVersion: number;
      }
    | undefined;
  let failedVersion: number | undefined;
  let lastScopeKey: string | undefined;
  let lastScopeProjectId: string | undefined;
  let lastReview: ReviewSettingsResponse | undefined;

  const syncRulesFromReview = (next: ContentReviewRule[], revision?: string) => {
    baseRulesJson = JSON.stringify(next);
    draftBaseRevision = revision;
    lastSyncedVersion = draftVersion;
    autoSave.runSynced(() => setRulesSignal(next));
  };

  const draftRevisionDiverged = () => {
    const rev = props.settingsStore.state.review?.revision;
    return Boolean(draftBaseRevision && rev && draftBaseRevision !== rev);
  };

  const setStaleReview = (next: ReviewSettingsResponse | undefined) => {
    currentStaleReview = next;
    setStaleReviewSignal(next);
  };

  const setRules = (
    next: ContentReviewRule[] | ((previous: ContentReviewRule[]) => ContentReviewRule[]),
  ) => {
    draftVersion += 1;
    failedVersion = undefined;
    setRulesSignal((previous) => (typeof next === "function" ? next(previous) : next));
  };

  const activeScope = () => {
    if (props.alwaysProjectScope && props.projectId !== undefined) {
      const id = props.projectId.trim();
      if (!id || !props.projects.state.projects.some((entry) => entry.id === id)) {
        return null;
      }
    }
    return resolveEditorSettingsScope(
      props.alwaysProjectScope,
      undefined,
      props.projects.state.projects,
      props.projectId,
    );
  };
  const activeScopeKey = () => {
    const scope = activeScope();
    return scope ? (scope.projectId ?? "global") : "unresolved";
  };
  const expectedScopeName = () => {
    const scope = activeScope();
    return scope ? (scope.projectId ? "project" : "global") : null;
  };
  const reviewIsStale = () => {
    const review = props.settingsStore.state.review;
    return review != null && review === staleReview();
  };
  const reviewMatchesActiveScope = () => {
    const expected = expectedScopeName();
    const review = props.settingsStore.state.review;
    if (!expected || !review || reviewIsStale()) return false;
    return review.scope === expected;
  };
  const rejected = () => (reviewIsStale() ? [] : props.settingsStore.state.review?.rejected ?? []);
  const inheritedRules = () =>
    reviewMatchesActiveScope() ? props.settingsStore.state.review?.inherited_review_paths ?? [] : [];

  const saveReviewForScope = async (
    projectId: string | undefined,
    saveScopeKey: string,
    currentReview: ReviewSettingsResponse,
    payloadRules: ContentReviewRule[],
    savedVersion: number,
    explicitExpectedRevision?: string,
  ) => {
    props.settingsStore.actions.setError(undefined);
    inFlightSaves += 1;
    const saveId = ++saveSeq;
    inFlightSaveId = saveId;
    const expectedRevision = explicitExpectedRevision ?? draftBaseRevision ?? currentReview.revision;
    inFlightScopeKey = saveScopeKey;
    inFlightPayloadJson = JSON.stringify(payloadRules);
    let nextReviewForTrailing: ReviewSettingsResponse | undefined;
    let conflictRefresh: ReviewSettingsResponse | undefined;
    await writer.run({
      setting: "Review settings",
      isVisible: () => writer.isMounted() && activeScopeKey() === saveScopeKey,
      write: async ({ client: startClient }) => {
        try {
          return await startClient.updateReviewSettings(
            {
              review_paths: payloadRules,
              ...(expectedRevision ? { expected_revision: expectedRevision } : {}),
            },
            projectId,
          );
        } catch (err) {
          if (
            activeScopeKey() === saveScopeKey &&
            err instanceof LycaonApiError &&
            err.code === API_ERROR_CODE.SOURCE_WRITE_CONFLICT
          ) {
            try {
              conflictRefresh = await startClient.getReviewSettings(projectId);
            } catch {
              // Keep conflict error visible even if reload fails.
            }
          }
          throw err;
        }
      },
      onError: () => {
        if (activeScopeKey() === saveScopeKey) {
          failedVersion = savedVersion;
          if (conflictRefresh) {
            baseRulesJson = JSON.stringify(ownedRulesOf(conflictRefresh));
            if (draftVersion === savedVersion) {
              draftBaseRevision = conflictRefresh.revision;
              lastSyncedVersion = savedVersion;
            }
            props.settingsStore.actions.setReview(conflictRefresh);
          }
        }
      },
      onSuccess: (updated) => {
        nextReviewForTrailing = updated;
        if (activeScopeKey() === saveScopeKey) {
          baseRulesJson = JSON.stringify(ownedRulesOf(updated));
          draftBaseRevision = updated.revision;
          if (draftVersion === savedVersion) {
            lastSyncedVersion = savedVersion;
          }
          props.settingsStore.actions.setReview(updated);
        }
      },
      onFinally: () => {
        inFlightSaves -= 1;
        if (inFlightSaves === 0) {
          inFlightSaveId = undefined;
          inFlightScopeKey = undefined;
          inFlightPayloadJson = undefined;
        }
        if (!nextReviewForTrailing && pendingTrailingSave?.waitsForSaveId === saveId) {
          pendingTrailingSave = undefined;
        }
      },
    });
    if (
      nextReviewForTrailing &&
      pendingTrailingSave &&
      pendingTrailingSave.waitsForSaveId === saveId &&
      pendingTrailingSave.scopeKey === saveScopeKey
    ) {
      const trailing = pendingTrailingSave;
      pendingTrailingSave = undefined;
      await saveReviewForScope(
        trailing.projectId,
        trailing.scopeKey,
        nextReviewForTrailing,
        trailing.payloadRules,
        trailing.savedVersion,
        nextReviewForTrailing.revision,
      );
    }
  };

  const autoSave = createSettingsAutoSave({
    isReady: () => reviewMatchesActiveScope() && rejected().length === 0 && !draftRevisionDiverged(),
    isDirty: () => {
      if (!reviewMatchesActiveScope()) return false;
      if (draftRevisionDiverged()) return false;
      if (failedVersion !== undefined && draftVersion === failedVersion) return false;
      const review = props.settingsStore.state.review;
      if (!review) return false;
      const compareJson =
        inFlightSaves > 0 && inFlightScopeKey === activeScopeKey() && inFlightPayloadJson !== undefined
          ? inFlightPayloadJson
          : JSON.stringify(ownedRulesOf(review));
      return compareJson !== JSON.stringify(rules());
    },
    save: async () => {
      if (!reviewMatchesActiveScope() || draftRevisionDiverged()) return;
      const scope = activeScope();
      if (!scope) return;
      const { projectId } = scope;
      const saveScopeKey = projectId ?? "global";
      const currentReview = props.settingsStore.state.review;
      if (!currentReview || currentReview.scope !== (projectId ? "project" : "global")) return;
      const savedVersion = draftVersion;
      const payloadRules = cloneRules(rules());
      await saveReviewForScope(projectId, saveScopeKey, currentReview, payloadRules, savedVersion);
    },
  });

  createEffect(
    () => [props.settingsStore.state.review, activeScopeKey(), activeScope()?.projectId] as const,
    ([review, scopeKey, scopeProjectId]) => {
      const scopeChanged = lastScopeKey !== undefined && lastScopeKey !== scopeKey;
      const prevScopeKey = lastScopeKey;
      const prevProjectId = lastScopeProjectId;
      const prevReview = lastReview;
      const prevWasStale = prevReview != null && prevReview === currentStaleReview;
      lastScopeKey = scopeKey;
      lastScopeProjectId = scopeProjectId;
      lastReview = review;

      if (scopeChanged) {
        const prevRules = cloneRules(untrack(rules));
        const prevExpectedScope = prevProjectId ? "project" : "global";
        const prevDiverged = Boolean(
          draftBaseRevision && prevReview?.revision && draftBaseRevision !== prevReview.revision,
        );
        const prevCompareJson =
          inFlightSaves > 0 && inFlightScopeKey === prevScopeKey && inFlightPayloadJson !== undefined
            ? inFlightPayloadJson
            : JSON.stringify(ownedRulesOf(prevReview));
        const prevValid =
          prevScopeKey !== undefined &&
          prevScopeKey !== "unresolved" &&
          prevReview != null &&
          !prevWasStale &&
          !prevDiverged &&
          prevReview.scope === prevExpectedScope &&
          (prevReview.rejected?.length ?? 0) === 0 &&
          (failedVersion === undefined || draftVersion !== failedVersion) &&
          prevCompareJson !== JSON.stringify(prevRules);
        if (prevValid && prevScopeKey !== undefined) {
          if (inFlightSaves > 0 && inFlightScopeKey === prevScopeKey && inFlightSaveId !== undefined) {
            autoSave.cancel();
            pendingTrailingSave = {
              waitsForSaveId: inFlightSaveId,
              projectId: prevProjectId,
              scopeKey: prevScopeKey,
              payloadRules: prevRules,
              savedVersion: draftVersion,
            };
          } else if (autoSave.hasPending()) {
            autoSave.cancel();
            void saveReviewForScope(
              prevProjectId,
              prevScopeKey,
              prevReview,
              prevRules,
              draftVersion,
              draftBaseRevision ?? prevReview.revision,
            );
          }
        }
        const isStaleFromPreviousScope = review != null && review === prevReview;
        setStaleReview(isStaleFromPreviousScope ? review : undefined);
        failedVersion = undefined;
        const expected = scopeKey === "global" ? "global" : scopeKey === "unresolved" ? null : "project";
        const matches =
          expected !== null &&
          !isStaleFromPreviousScope &&
          review != null &&
          review.scope === expected;
        syncRulesFromReview(matches ? ownedRulesOf(review) : [], matches ? review.revision : undefined);
        return;
      }

      if (currentStaleReview !== undefined && review !== currentStaleReview) {
        setStaleReview(undefined);
      }
      const expected = scopeKey === "global" ? "global" : scopeKey === "unresolved" ? null : "project";
      const matchesScope =
        expected !== null &&
        review != null &&
        review !== currentStaleReview &&
        (review.scope === expected || (review.rejected?.length ?? 0) > 0);
      const draftMatchesBase =
        inFlightSaves === 0 && JSON.stringify(untrack(rules)) === baseRulesJson;
      if (matchesScope && (draftVersion === lastSyncedVersion || draftMatchesBase)) {
        syncRulesFromReview(ownedRulesOf(review), review.revision);
      }
    },
  );
  createEffect(
    () => [rules(), props.settingsStore.state.review, activeScopeKey(), autoSave.saving()] as const,
    ([, , , isSaving]) => {
      if (!isSaving) untrack(autoSave.schedule);
    },
  );
  onCleanup(() => {
    if (inFlightSaves > 0 && inFlightScopeKey !== undefined && inFlightScopeKey === activeScopeKey()) {
      const scope = activeScope();
      const review = props.settingsStore.state.review;
      const currentRules = cloneRules(untrack(rules));
      if (
        scope &&
        review &&
        reviewMatchesActiveScope() &&
        rejected().length === 0 &&
        !draftRevisionDiverged() &&
        inFlightSaveId !== undefined &&
        inFlightPayloadJson !== undefined &&
        inFlightPayloadJson !== JSON.stringify(currentRules)
      ) {
        autoSave.cancel();
        pendingTrailingSave = {
          waitsForSaveId: inFlightSaveId,
          projectId: scope.projectId,
          scopeKey: inFlightScopeKey,
          payloadRules: currentRules,
          savedVersion: draftVersion,
        };
      }
    }
  });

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

      <Show when={inheritedRules().length > 0}>
        <section class="den-settings-section" data-testid="edit-review-inherited">
          <h3 class="den-settings-subhead" {...chromeProps()}>Inherited rules (read-only)</h3>
          <p class="den-settings-hint">
            Applied from global or bundled defaults. Edit them in Global settings.
          </p>
          <ul class="den-settings-rules den-settings-rules-pairs">
            <For each={inheritedRules()}>
              {(rule) => (
                <li>
                  <div class="den-settings-rules-row">
                    <span>{rule.tool || "any"}</span>
                    <span>{rule.path}</span>
                    <span />
                  </div>
                </li>
              )}
            </For>
          </ul>
        </section>
      </Show>

      <Show when={reviewMatchesActiveScope() ? props.settingsStore.state.review?.merged_from : undefined}>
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
