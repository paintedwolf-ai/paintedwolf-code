import { Show, createEffect, createSignal } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type { ModelPolicy } from "../../api/types.ts";
import type { ProjectSettingsStore } from "../../store/settings-store.ts";
import {
  editedPolicyPatch,
  finishedModelPolicy,
  NO_MODEL_ASSIGNMENTS,
  policyHasModelAssignments,
} from "../../settings/providers/models-editor-model.ts";
import { ShowLatest } from "../primitives/ShowLatest.tsx";
import { SettingsEditorTitle, ProvidersIcon } from "../settings/SettingsEditorTitle.tsx";
import { ProjectSettingsOverrideControl } from "../settings/ProjectSettingsOverrideControl.tsx";
import { SettingsScopeLede } from "../settings/SettingsScopeLede.tsx";
import { PROJECT_SETTINGS_OVERLAY_COPY } from "../../settings/security/project-settings-overlay-copy.ts";
import { MODELS_SETTINGS_COPY } from "../../settings/providers/models-settings-copy.ts";
import { AI_PROVIDERS_SECTION_LABEL } from "../../settings/settings-nav-model.ts";
import { defineSettingsForm, useSettingsForm } from "../../settings/settings-form.ts";
import { ModelPolicyPanel } from "./ModelPolicyPanel.tsx";
import { ThinkingOverridesPanel } from "./ThinkingOverridesPanel.tsx";

type Props = {
  client: LycaonClient;
  settingsStore: ProjectSettingsStore;
  counterpartLabel?: string;
  onOpenCounterpart?: () => void;
};

const modelPolicyForm = defineSettingsForm({
  read: ({ modelPolicy }) => modelPolicy,
  finished: finishedModelPolicy,
  send: (client, fields, projectId) => client.updateModelPolicySettings(editedPolicyPatch(fields), projectId),
  receive: (actions, policy) => actions.setModelPolicy(policy),
});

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
  const form = useSettingsForm(modelPolicyForm, props);
  const draft = form.value;
  const [settingsSummary, setSettingsSummary] = createSignal("model policy");
  const [inheritedPolicy, setInheritedPolicy] = createSignal<ModelPolicy>();
  const [inheritanceError, setInheritanceError] = createSignal<string>();

  const providers = () => props.settingsStore.state.providers;
  const hasStoredAssignments = () => {
    const policy = props.settingsStore.state.modelPolicy;
    return policy ? policyHasModelAssignments(policy) : false;
  };
  const [editing, setEditing] = createSignal<ProjectSettingsStore>();
  const projectOverrideEnabled = () => hasStoredAssignments() || editing() === props.settingsStore || form.dirty();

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

  const applyProjectOverride = async (enabled: boolean) => {
    const store = props.settingsStore;
    if (enabled) {
      setEditing(store);
      return;
    }
    store.actions.setError(undefined);
    try {
      await form.submit(NO_MODEL_ASSIGNMENTS);
      setEditing((shown) => (shown === store ? undefined : shown));
    } catch (err) {
      store.actions.setError(err instanceof Error ? err.message : String(err));
    }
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
        disabled={form.saving() || !draft()}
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
              saving={form.saving()}
              onChange={form.edit}
              projectLocal
            />
          )}
        </ShowLatest>
      </Show>
      <Show when={inheritanceError()}><p class="den-settings-warn" role="alert">{inheritanceError()}</p></Show>
      <Show when={inheritedPolicy()}><ShowLatest when={props.settingsStore.state.modelPolicy}>{(policySnap) => <ThinkingOverridesPanel
        policy={policySnap()}
        inherited={inheritedPolicy()}
        scopeKey={props.settingsStore.projectId}
        providers={providers()}
        project
        saving={form.saving()}
        onChange={(thinking_overrides) => form.submit({ thinking_overrides })}
      />}</ShowLatest></Show>
    </div>
  );
}
