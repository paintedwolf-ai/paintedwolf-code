import { For, Show, createSignal } from "solid-js";
import type { LycaonClient } from "../../../api/client.ts";
import type {
  ApprovalOverlayRejectedRow,
  ApprovalPosture,
  ManagedApprovalRule,
  UpdateApprovalsSettingsRequest,
} from "../../../api/types.ts";
import type { SettingsStore } from "../../../store/settings-store.ts";
import {
  APPROVALS_SETTINGS_COPY,
  APPROVAL_POSTURE_CARDS,
  approvalsFollowingSummary,
  postureLabel,
  type ApprovalsSettingsTab,
} from "../../../settings/security/approvals-settings-copy.ts";
import { PROJECT_SETTINGS_OVERLAY_COPY } from "../../../settings/security/project-settings-overlay-copy.ts";
import { DenCheckbox } from "../../primitives/DenCheckbox.tsx";
import { DenButton } from "../../primitives/DenButton.tsx";
import { DenRadioControl } from "../../primitives/DenRadio.tsx";
import { ApprovalsIcon, SettingsEditorTitle } from "../SettingsEditorTitle.tsx";
import { ProjectSettingsOverrideControl } from "../ProjectSettingsOverrideControl.tsx";
import { SettingsScopeLede } from "../SettingsScopeLede.tsx";
import { SavedApprovalsPanel } from "./SavedApprovalsPanel.tsx";
import { DetectionsPanel } from "./DetectionsPanel.tsx";
import { UnderlineTabs } from "../UnderlineTabs.tsx";
import { followSettingRevealTab } from "../../../settings/settings-reveal.ts";
import { settingAnchor, settingLabel } from "../../../settings/settings-registry.ts";
import { APPROVAL_CATEGORY, APPROVAL_FIELD_SOURCE } from "../../../api/vocab.generated.ts";
import { createSettingsWriter } from "../settings-write-error.ts";

type Props = {
  client: LycaonClient;
  settingsStore: SettingsStore;
  /** Optional initial tab — defaults to When we ask. Global only. */
  initialTab?: ApprovalsSettingsTab;
  /** Project Configuration overlay (always project scope). */
  projectId?: string;
  sessionId?: string;
  alwaysProjectScope?: boolean;
  /** Jump to the counterpart surface (Settings ↔ project). */
  counterpartLabel?: string;
  onOpenCounterpart?: () => void;
};

const TABS: { id: ApprovalsSettingsTab; label: string }[] = [
  { id: "ask", label: APPROVALS_SETTINGS_COPY.tabAsk },
  { id: "saved", label: APPROVALS_SETTINGS_COPY.tabSaved },
  { id: "detections", label: APPROVALS_SETTINGS_COPY.tabDetections },
];


/** Local service grants are created only from device settings. */
export function ApprovalsPanel(props: Props) {
  const [tab, setTab] = createSignal<ApprovalsSettingsTab>(
    props.initialTab ?? (props.alwaysProjectScope ? "saved" : "ask"),
  );
  const [busy, setBusy] = createSignal(false);

  const projectLocal = () => props.alwaysProjectScope === true;
  followSettingRevealTab("approvals", (next) => {
    if (!projectLocal()) setTab(next);
  });

  const writer = createSettingsWriter({
    client: () => props.client,
    projectId: () => (projectLocal() ? props.projectId : undefined),
    surface: "stage",
    showInline: (m) => props.settingsStore.actions.setError(m),
    formatError: (err) => (err instanceof Error ? err.message : APPROVALS_SETTINGS_COPY.saveError),
  });
  const applyPatch = async (patch: UpdateApprovalsSettingsRequest) => {
    setBusy(true);
    props.settingsStore.actions.setError(undefined);
    const answer = props.settingsStore.capture();
    await writer.run({
      setting: "Approvals policy",
      write: ({ client: c, projectId }) =>
        c.updateApprovalsSettings(patch, typeof projectId === "string" ? projectId : undefined),
      onSuccess: (updated) => {
        answer.setApprovals(updated);
      },
      onFinally: () => {
        setBusy(false);
      },
    });
  };

  const rejectedParts = (): ApprovalOverlayRejectedRow[] =>
    projectLocal() ? props.settingsStore.state.approvals?.rejected ?? [] : [];

  // The host refuses to save over parts it could not apply.
  const editingLocked = () => busy() || rejectedParts().length > 0;

  const projectOverrideEnabled = (): boolean => {
    const sources = props.settingsStore.state.approvals?.field_sources;
    if (!sources) return false;
    return Object.values(sources).some((source) => source === APPROVAL_FIELD_SOURCE.OVERRIDE);
  };

  // Each value is the host's; an unloaded setting selects nothing.
  const approvals = () => props.settingsStore.state.approvals;

  const posture = (): ApprovalPosture | undefined => approvals()?.approval_posture;

  const neverAsk = (): boolean => approvals()?.never_ask === true;

  const postureName = (): string => {
    const current = posture();
    return current === undefined ? "" : postureLabel(current);
  };

  const devicePosture = (): ApprovalPosture | undefined =>
    approvals()?.defaults?.approval_posture ?? posture();

  const deviceNeverAsk = (): boolean =>
    approvals()?.defaults?.never_ask ?? neverAsk();

  const availablePostureCards = () => {
    if (!projectLocal()) return APPROVAL_POSTURE_CARDS;
    const minimum = APPROVAL_POSTURE_CARDS.findIndex(
      (card) => card.id === devicePosture(),
    );
    return APPROVAL_POSTURE_CARDS.slice(Math.max(0, minimum));
  };

  const applyPosture = async (next: ApprovalPosture) => {
    if (posture() === next) return;
    await applyPatch({ approval_posture: next });
  };

  const aiRationaleEnabled = (): boolean => approvals()?.ai_rationale_enabled === true;

  const applyAIRationale = async (next: boolean) => {
    if (aiRationaleEnabled() === next) return;
    await applyPatch({ ai_rationale_enabled: next });
  };

  const followingSummary = (): string => {
    const cfg = approvals();
    if (!cfg) return "";
    const device = cfg.defaults ?? cfg;
    return approvalsFollowingSummary({
      posture: device.approval_posture,
      aiRationaleEnabled: device.ai_rationale_enabled,
      neverAsk: device.never_ask,
    });
  };

  const applyProjectOverride = async (enabled: boolean) => {
    if (enabled === projectOverrideEnabled()) return;
    if (!enabled) {
      await applyPatch({
        approval_posture: null,
        ai_rationale_enabled: null,
        never_ask: null,
      });
      return;
    }
    const cfg = approvals();
    if (!cfg) return;
    // Seed overrides from the effective device values.
    await applyPatch({
      approval_posture: cfg.approval_posture,
      ai_rationale_enabled: cfg.ai_rationale_enabled,
      ...(deviceNeverAsk() ? { never_ask: false } : {}),
    });
  };

  const restoreProjectApprovals = async () => {
    await applyPatch({ never_ask: false });
  };

  const managedRules = (): ManagedApprovalRule[] =>
    props.settingsStore.state.approvals?.managed_rules ?? [];

  const managedRulesSection = () => (
    <section
      class="den-approvals-block"
      data-testid="approval-managed-rules"
      {...settingAnchor("extension-policies")}
    >
      <h3 class="den-settings-overline">
        {settingLabel("extension-policies")}
      </h3>
      <p class="den-settings-hint">
        {projectLocal()
          ? APPROVALS_SETTINGS_COPY.managedRulesProjectIntro
          : APPROVALS_SETTINGS_COPY.managedRulesIntro}
      </p>
      <Show
        when={managedRules().length > 0}
        fallback={
          <p class="den-settings-hint" data-testid="approval-managed-rules-empty">
            {APPROVALS_SETTINGS_COPY.managedRulesEmpty}
          </p>
        }
      >
        <ul class="den-approval-policy-list">
          <For each={managedRules()}>
            {(rule) => (
              <li
                class="den-approval-policy-rule"
                data-testid={`approval-managed-rule-${rule.unit_id}`}
              >
                <div class="den-approval-policy-rule__head">
                  <code>{rule.pattern}</code>
                  <span class="den-settings-badge" data-effect={rule.effect}>
                    {APPROVALS_SETTINGS_COPY.managedRuleEffect(rule.effect, neverAsk())}
                  </span>
                  <span class="den-settings-badge">
                    {APPROVALS_SETTINGS_COPY.managedRuleScope(rule.scope)}
                  </span>
                </div>
                <p class="den-settings-hint">
                  {rule.category} · {rule.pack_id} · {rule.unit_id}
                </p>
                <Show when={rule.category === APPROVAL_CATEGORY.PATH}>
                  <p class="den-settings-hint">{APPROVALS_SETTINGS_COPY.managedRulePathCover}</p>
                </Show>
              </li>
            )}
          </For>
        </ul>
      </Show>
    </section>
  );

  const rejectedSection = () => (
    <Show when={rejectedParts().length > 0}>
      <section class="den-approvals-block" role="alert" data-testid="approval-rejected">
        <h3 class="den-settings-overline">
          {APPROVALS_SETTINGS_COPY.rejectedHeading}
        </h3>
        <p class="den-settings-hint">{APPROVALS_SETTINGS_COPY.rejectedHint}</p>
        <ul class="den-approval-policy-list">
          <For each={rejectedParts()}>
            {(row, index) => (
              <li
                class="den-approval-policy-rule"
                data-testid={`approval-rejected-row-${index()}`}
                data-code={row.code}
              >
                <div class="den-approval-policy-rule__head">
                  <code>{APPROVALS_SETTINGS_COPY.rejectedEntryLabel(row.entry)}</code>
                </div>
                <p class="den-settings-hint">
                  {APPROVALS_SETTINGS_COPY.rejectedReason(row.code)}
                </p>
                <p class="den-settings-hint">{row.detail}</p>
              </li>
            )}
          </For>
        </ul>
      </section>
    </Show>
  );

  const askEditors = () => (
    <>
      <p class="den-settings-hint">{APPROVALS_SETTINGS_COPY.askIntro}</p>

      <Show when={neverAsk()}>
        <aside class="den-approvals-explain" role="status" data-testid="approvals-off-notice">
          <p class="den-settings-warn">
            {projectLocal()
              ? APPROVALS_SETTINGS_COPY.projectOffNotice
              : APPROVALS_SETTINGS_COPY.offNotice(postureName())}
          </p>
          <Show when={projectLocal()}>
            <DenButton
              variant="primary"
              compact
              disabled={editingLocked()}
              data-testid="approvals-project-restore"
              onClick={() => void restoreProjectApprovals()}
            >
              {APPROVALS_SETTINGS_COPY.projectRestore}
            </DenButton>
          </Show>
        </aside>
      </Show>

      <section class="den-approvals-block" {...settingAnchor("approval-level")}>
        <h3 class="den-settings-overline">
          {settingLabel("approval-level")}
        </h3>
        <fieldset class="den-approvals-posture-cards" disabled={editingLocked()}>
          <For each={availablePostureCards()}>
            {(card) => (
              <label
                class="den-approvals-posture-card"
                data-testid={`approval-posture-${card.id}`}
              >
                <span class="den-approvals-posture-card-head">
                  <DenRadioControl
                    name="approval-posture"
                    checked={posture() === card.id}
                    onChange={() => void applyPosture(card.id)}
                  />
                  <strong>{card.label}</strong>
                </span>
                <span class="den-settings-hint">{card.tagline}</span>
              </label>
            )}
          </For>
        </fieldset>
      </section>

      <section class="den-approvals-block">
        <h3 class="den-settings-overline">
          {APPROVALS_SETTINGS_COPY.optionsHeading}
        </h3>
        <div class="den-settings-pref-group">
          <div
            class="den-settings-pref-row"
            data-testid="approval-ai-rationale-setting"
            {...settingAnchor("approval-ai-note")}
          >
            <div class="den-settings-pref-copy">
              <span class="den-settings-pref-label">
                {settingLabel("approval-ai-note")}
              </span>
              <p class="den-settings-hint">
                {APPROVALS_SETTINGS_COPY.aiRationaleHint}
              </p>
            </div>
            <DenCheckbox
              checked={aiRationaleEnabled()}
              disabled={editingLocked()}
              data-testid="approval-ai-rationale-toggle"
              onChange={({ currentTarget }) => {
                const next = currentTarget.checked;
                // Keep displaying the host setting while the save is pending.
                currentTarget.checked = aiRationaleEnabled();
                void applyAIRationale(next);
              }}
            >
              <span class="sr-only">
                {settingLabel("approval-ai-note")}
              </span>
            </DenCheckbox>
          </div>
        </div>
      </section>

      <section class="den-approvals-block" data-testid="approval-baseline">
        <h3 class="den-settings-overline">
          {APPROVALS_SETTINGS_COPY.baselineHeading}
        </h3>
        <div class="den-approvals-baseline-card">
          <For each={APPROVALS_SETTINGS_COPY.baselineLines}>
            {(line) => <p class="den-settings-hint">{line}</p>}
          </For>
        </div>
      </section>
    </>
  );

  return (
    <div
      class={["den-settings-editor", { "den-settings-editor--project": projectLocal() }]}
      data-testid="approvals-settings"
      data-scope={projectLocal() ? "project" : "global"}
    >
      <SettingsEditorTitle
        icon={<ApprovalsIcon />}
        scopeBadge={
          projectLocal() ? PROJECT_SETTINGS_OVERLAY_COPY.badge : undefined
        }
      >
        {APPROVALS_SETTINGS_COPY.title}
      </SettingsEditorTitle>

      <Show when={!projectLocal() || tab() === "ask"}>
        <SettingsScopeLede
          scope={projectLocal() ? "project" : "device"}
          counterpartLabel={props.counterpartLabel}
          onOpenCounterpart={props.onOpenCounterpart}
        >
          <p class="den-settings-hint">{APPROVALS_SETTINGS_COPY.intro}</p>
        </SettingsScopeLede>
      </Show>

        <UnderlineTabs aria-label={APPROVALS_SETTINGS_COPY.tabsAriaLabel}>
          <For each={projectLocal() ? TABS.filter((item) => item.id !== "detections") : TABS}>
            {(t) => (
              <button
                type="button"
                role="tab"
                id={`approvals-tab-${t.id}`}
                aria-selected={tab() === t.id ? "true" : "false"}
                aria-controls={`approvals-panel-${t.id}`}
                class="den-underline-tab"
                data-active={tab() === t.id}
                data-testid={`approvals-tab-${t.id}`}
                onClick={() => setTab(t.id)}
              >
                {t.label}
              </button>
            )}
          </For>
        </UnderlineTabs>

        <div
          id="approvals-panel-ask"
          role="tabpanel"
          aria-labelledby="approvals-tab-ask"
          hidden={tab() !== "ask"}
          class="den-approvals-ask"
          data-testid="approvals-panel-ask"
        >
          <Show when={projectLocal()}
            fallback={askEditors()}
          >
            {rejectedSection()}
            <ProjectSettingsOverrideControl
              settingsPath={PROJECT_SETTINGS_OVERLAY_COPY.settingsPath.approvals}
              enabled={projectOverrideEnabled()}
              disabled={editingLocked()}
              followingSummary={followingSummary()}
              onChange={(enabled) => void applyProjectOverride(enabled)}
            />
            <Show when={projectOverrideEnabled()}>
              {askEditors()}
            </Show>
          </Show>
          {managedRulesSection()}
        </div>

        <div
          id="approvals-panel-saved"
          role="tabpanel"
          aria-labelledby="approvals-tab-saved"
          hidden={tab() !== "saved"}
          data-testid="approvals-panel-saved"
        >
          <Show when={tab() === "saved"}>
            <SavedApprovalsPanel client={props.client} projectId={projectLocal() ? props.projectId : undefined} sessionId={projectLocal() ? props.sessionId : undefined} />
          </Show>
        </div>

        <Show when={!projectLocal()}><div
          id="approvals-panel-detections"
          role="tabpanel"
          aria-labelledby="approvals-tab-detections"
          hidden={tab() !== "detections"}
          data-testid="approvals-panel-detections"
        >
          <Show when={tab() === "detections"}>
            <DetectionsPanel client={props.client} approvalsOff={neverAsk()} />
          </Show>
        </div></Show>
    </div>
  );
}
