import { createSettingsDraft } from "../../settings/settings-draft.ts";
import { Show, createEffect, createSignal } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type { ModelPolicy, ModelPolicyPatch } from "../../api/types.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import type { SettingsStore } from "../../store/settings-store.ts";
import {
  assignmentPatch,
  hasAssignmentChanges,
  rebaseAssignments,
  policyHasModelAssignments,
} from "../../settings/providers/models-editor-model.ts";
import { ShowLatest } from "../primitives/ShowLatest.tsx";
import { SettingsEditorTitle, ProvidersIcon } from "../settings/SettingsEditorTitle.tsx";
import { ProjectSettingsOverrideControl } from "../settings/ProjectSettingsOverrideControl.tsx";
import { SettingsScopeLede } from "../settings/SettingsScopeLede.tsx";
import { PROJECT_SETTINGS_OVERLAY_COPY } from "../../settings/security/project-settings-overlay-copy.ts";
import { MODELS_SETTINGS_COPY } from "../../settings/providers/models-settings-copy.ts";
import { AI_PROVIDERS_SECTION_LABEL } from "../../settings/settings-nav-model.ts";
import {
  findProjectSettingsScope,
  settingNameForScope,
  settingsScopeKey,
  storedSettingsScope,
  type ResolvedSettingsScope,
} from "../../settings/settings-scope.ts";
import { createSettingsWriter } from "../settings/settings-write-error.ts";
import type { createProjectsStore } from "../../store/projects-store.ts";
import { ModelPolicyPanel } from "./ModelPolicyPanel.tsx";
import { ThinkingOverridesPanel } from "./ThinkingOverridesPanel.tsx";

type ProjectsStore = ReturnType<typeof createProjectsStore>;

type Props = {
  client: LycaonClient;
  appStore: AppStore;
  settingsStore: SettingsStore;
  projects: ProjectsStore;
  projectId: string;
  counterpartLabel?: string;
  onOpenCounterpart?: () => void;
};

const CLEAR_PROJECT_ASSIGNMENTS: ModelPolicyPatch = {
  coordinator: null,
  lite: null,
  agent_pool: { selection: "round_robin", models: [] },
};

function modelPolicySummary(policy: ModelPolicy | undefined): string {
  if (!policy) return "model policy";
  const coord = policy.coordinator;
  if (coord?.provider_id && coord.model) {
    return `${coord.provider_id} / ${coord.model}`;
  }
  return "model policy";
}

/** Project configuration → AI providers (override-gated model policy). */
export function ModelsEditor(props: Props) {
  const [settingsSummary, setSettingsSummary] = createSignal("model policy");
  const [inheritedPolicy, setInheritedPolicy] = createSignal<ModelPolicy>();
  const [inheritanceError, setInheritanceError] = createSignal<string>();
  const [editingProject, setEditingProject] = createSignal<string>();
  const writer = createSettingsWriter({
    client: () => props.client,
    surface: "stage",
    showInline: (message) => props.settingsStore.actions.setError(message),
  });

  const providers = () => props.settingsStore.state.providers;
  const projectScope = () => findProjectSettingsScope(props.projectId, props.projects.state.projects);
  const storeHolds = (scope: ResolvedSettingsScope) =>
    props.settingsStore.state.modelPolicy !== undefined &&
    settingsScopeKey(storedSettingsScope(props.settingsStore.state.modelPolicyProjectId)) === settingsScopeKey(scope);
  /** The stored policy of the project on screen, never the one of the project before. */
  const storedPolicy = () => {
    const scope = projectScope();
    return scope && storeHolds(scope) ? props.settingsStore.state.modelPolicy : undefined;
  };
  const hasStoredAssignments = () => {
    const policy = storedPolicy();
    return policy ? policyHasModelAssignments(policy) : false;
  };
  const projectOverrideEnabled = () =>
    hasStoredAssignments() || (editingProject() !== undefined && editingProject() === projectScope()?.projectId);

  createEffect(() => [props.client, props.settingsStore.state.modelPolicy] as const, ([client]) => {
    let active = true;
    void client.getModelPolicySettings(undefined, true).then((policy) => {
      if (!active) return;
      setSettingsSummary(modelPolicySummary(policy));
      setInheritedPolicy(policy);
      setInheritanceError(undefined);
    }).catch(() => {
      if (!active) return;
      setInheritedPolicy(undefined);
      setInheritanceError("Device thinking settings could not be loaded. Reopen this panel to try again.");
    });
    return () => { active = false; };
  });

  const writePolicy = async (
    scope: ResolvedSettingsScope,
    patch: ModelPolicyPatch,
    shownByCaller = false,
  ): Promise<ModelPolicy> => {
    let failure: unknown;
    const onScreen = () => writer.isMounted() && draftState.isActive(scope);
    if (onScreen()) props.settingsStore.actions.setError(undefined);
    const answer = props.settingsStore.capture();
    const updated = await writer.run({
      setting: settingNameForScope("Model policy", scope, props.projects.state.projects),
      write: ({ client }) => client.updateModelPolicySettings(patch, scope.projectId),
      isVisible: onScreen,
      isCancelled: () => shownByCaller && onScreen(),
      onSuccess: (policy) => {
        if (draftState.isActive(scope) || storeHolds(scope)) {
          answer.setModelPolicy(policy, scope.projectId);
        }
      },
      onError: (error) => { failure = error; },
    });
    if (!updated) throw failure;
    return updated;
  };

  const draftState = createSettingsDraft<ModelPolicy>({
    scope: projectScope,
    stored: () => {
      const scope = projectScope();
      const policy = storedPolicy();
      return scope && policy ? { scope, value: policy, read: props.settingsStore.state.reads?.modelPolicy ?? 0 } : undefined;
    },
    changed: hasAssignmentChanges,
    rebase: rebaseAssignments,
    save: async ({ scope, value, baseline }) => ({
      status: "saved",
      value: await writePolicy(scope, assignmentPatch(value, baseline)),
    }),
  });
  const draft = draftState.value;

  const applyProjectOverride = async (enabled: boolean) => {
    const projectId = projectScope()?.projectId;
    if (projectId === undefined) return;
    if (enabled) {
      setEditingProject(projectId);
      return;
    }
    if (hasStoredAssignments()) {
      try {
        await draftState.write(async ({ scope }) => ({
          value: await writePolicy(scope, CLEAR_PROJECT_ASSIGNMENTS),
        }));
      } catch {
        // writePolicy reported it; the override stays on.
        return;
      }
    } else {
      props.settingsStore.actions.setError(undefined);
      draftState.discard();
    }
    setEditingProject((editing) => (editing === projectId ? undefined : editing));
  };

  return (
    <div
      class="den-settings-editor--project den-settings-editor"
      data-testid="models-editor"
      data-scope="project"
    >
      <SettingsEditorTitle
        icon={<ProvidersIcon />}
        scopeBadge={PROJECT_SETTINGS_OVERLAY_COPY.badge}
      >
        {AI_PROVIDERS_SECTION_LABEL}
      </SettingsEditorTitle>

      <SettingsScopeLede
        scope="project"
        counterpartLabel={props.counterpartLabel}
        onOpenCounterpart={props.onOpenCounterpart}
      >
        <p class="den-settings-hint">{MODELS_SETTINGS_COPY.modelPolicyIntro}</p>
      </SettingsScopeLede>
      <ProjectSettingsOverrideControl
        settingsPath={PROJECT_SETTINGS_OVERLAY_COPY.settingsPath.providers}
        enabled={projectOverrideEnabled()}
        disabled={draftState.saving() || !draft()}
        followingSummary={settingsSummary()}
        onChange={(enabled) => void applyProjectOverride(enabled)}
      />

      <Show when={projectOverrideEnabled()}>
        {/* No `by`: each onChange spreads a new draft, so keying on it would
            rebuild the panel — focus and open pickers included — per keystroke. */}
        <ShowLatest when={draft()}>
          {(policySnap) => (
            <ModelPolicyPanel
              policy={policySnap()}
              providers={providers()}
              hasStoredAssignments={hasStoredAssignments()}
              saving={draftState.saving()}
              onChange={draftState.set}
              projectLocal
            />
          )}
        </ShowLatest>
      </Show>
      <Show when={inheritanceError()}><p class="den-settings-warn" role="alert">{inheritanceError()}</p></Show>
      <Show when={inheritedPolicy()}><ShowLatest when={storedPolicy()}>{(policySnap) => <ThinkingOverridesPanel
        policy={policySnap()}
        inherited={inheritedPolicy()}
        scopeKey={props.projectId}
        providers={providers()}
        project
        saving={draftState.saving()}
        onChange={async (thinking_overrides) => {
          const started = projectScope();
          try {
            await draftState.write(async ({ scope, value, baseline }) => ({
              value: await writePolicy(scope, { ...assignmentPatch(value, baseline), thinking_overrides }, true),
            }));
          } catch (error) {
            // After a project change writePolicy has reported it for its own project.
            if (started && draftState.isActive(started)) throw error;
          }
        }}
      />}</ShowLatest></Show>
    </div>
  );
}
