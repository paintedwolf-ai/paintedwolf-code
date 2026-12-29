import { Show } from "solid-js";
import { WATCH_CONDITION_KIND, WATCH_GATE_KIND } from "../../api/vocab.generated.ts";
import {
  RUN_LIMITS, draftLimits, targetProblem, type WatchDraft,
} from "../../watches/watch-draft.ts";
import type { StandingWatchEditorSeed } from "../../watches/watch-schedule-preview.ts";
import { SCHEMA_CONSTANTS } from "../../api/schema-bounds.generated.ts";
import { formatNanoUsdShort } from "../../watches/watch-format.ts";
import { ShowLatest } from "../primitives/ShowLatest.tsx";
import { ThemeIcon } from "../primitives/ThemeIcon.tsx";
import { DenButton } from "../primitives/DenButton.tsx";
import { DenCheckbox } from "../primitives/DenCheckbox.tsx";
import { DenField } from "../primitives/DenField.tsx";
import { DenInput } from "../primitives/DenInput.tsx";
import { DenNumberInput } from "../primitives/DenNumberInput.tsx";
import { DenSelect } from "../primitives/DenSelect.tsx";
import { WatchSelectorFields, type WatchFields } from "./WatchSelectorFields.tsx";

const targets = [
  { value: "new_chat", label: "New chat each run" },
  { value: "existing_chat", label: "Existing chat" },
];
const gates = [
  { value: "", label: "No gate" },
  { value: WATCH_GATE_KIND.GIT_REF, label: "Git ref changed" },
  { value: WATCH_GATE_KIND.FILE_CHANGE, label: "Files changed" },
];

type Props = {
  fields: WatchFields;
  hasPrimaryRoot: boolean | undefined;
  draft: WatchDraft;
  seed?: StandingWatchEditorSeed;
  change: (patch: Partial<WatchDraft>) => void;
  workflows: readonly string[];
  workflowError?: string;
  reloadWorkflows: () => void;
  expanded: boolean;
  toggle: () => void;
};

export function hasSettings(draft: WatchDraft) {
  return Boolean(draft.gate || draft.targetKind !== "new_chat" || draft.workflowId !== SCHEMA_CONSTANTS.DefaultWorkflowId
    || draft.modelId || draft.allowUnpriced);
}

export function WatchRunFields(props: Props) {
  const { id, describedBy } = props.fields;
  const estimate = () => {
    if (props.draft.allowUnpriced) return "No daily spend limit";
    const limits = draftLimits(props.draft, props.seed);
    if ("field" in limits) return "";
    return "Estimated limit " + formatNanoUsdShort(limits.cap * limits.spendNanoUsd) + " a day";
  };
  const timerOnly = () => props.draft.conditions.every(c => c.kind === WATCH_CONDITION_KIND.TIMER);
  const gateOptions = () => gates.map(gate => ({ ...gate, disabled: !!gate.value && !timerOnly() }));
  const changeGate = (kind: string) => {
    if (!kind) props.change({ gate: null });
    else if (kind !== props.draft.gate?.kind && (kind === WATCH_GATE_KIND.GIT_REF || kind === WATCH_GATE_KIND.FILE_CHANGE)) {
      props.change({ gate: { kind, root_id: "" } });
    }
  };
  const targetIssue = () => targetProblem(props.draft.targetKind, props.hasPrimaryRoot);
  const summary = () => [
    targets.find(t => t.value === props.draft.targetKind)?.label,
    gates.find(g => g.value === (props.draft.gate?.kind ?? ""))?.label,
  ].join(" · ");
  const workflowOptions = () => {
    const options = props.workflows.map(value => ({ value, label: value, disabled: false }));
    const selected = props.draft.workflowId;
    if (selected && !props.workflows.includes(selected)) options.push({ value: selected, label: selected + " (unavailable)", disabled: true });
    return options;
  };
  return (
    <>
      <fieldset class="den-stage-activity-group">
        <legend class="den-stage-activity-heading">
          <span>Run limits</span>
          <span class="den-stage-activity-hint" data-testid="standing-watch-ceiling">{estimate()}</span>
        </legend>
        <div class="den-stage-activity-columns">
          <DenField label="Minimum gap (minutes)">
            <DenNumberInput id={id("gap")} aria-describedby={describedBy("gap")}
              min={RUN_LIMITS.gap.minimum} max={RUN_LIMITS.gap.maximum} step={1} value={props.draft.minGapMinutes}
              onInput={event => props.change({ minGapMinutes: event.currentTarget.value })} />
          </DenField>
          <DenField label="Spend per run (USD)">
            <DenNumberInput id={id("spend")} aria-describedby={describedBy("spend")}
              min={RUN_LIMITS.spendCents.min / 100} max={RUN_LIMITS.spendCents.max / 100} step={0.01} value={props.draft.spendUsd}
              onInput={event => props.change({ spendUsd: event.currentTarget.value })} />
          </DenField>
          <DenField label="Daily run cap">
            <DenNumberInput id={id("cap")} aria-describedby={describedBy("cap")}
              min={RUN_LIMITS.cap.minimum} max={RUN_LIMITS.cap.maximum} step={1} value={props.draft.dailyRunCap}
              onInput={event => props.change({ dailyRunCap: event.currentTarget.value })} />
          </DenField>
        </div>
        <p class="den-stage-activity-hint">The gap applies to file and Git changes. Estimates use the configured limits.</p>
      </fieldset>
      <DenButton type="button" variant="ghost" class="den-stage-activity-heading" aria-expanded={props.expanded}
        aria-controls={id("settings")} onClick={props.toggle}>
        <span class="inline-flex items-center gap-den-1">
          <ThemeIcon slot="chevron-down" size={12} class={props.expanded ? "" : "-rotate-90"} />
          Run settings
        </span>
        <span class="den-stage-activity-hint">{summary()}</span>
      </DenButton>
      <Show when={!describedBy("target") && targetIssue()}>
        {issue => <p id={id("target-hint")} class="den-stage-activity-hint">{issue().reason}</p>}
      </Show>
      <div id={id("settings")} hidden={!props.expanded}>
        <div class="den-stage-activity-columns">
          <DenField label="Target">
            <DenSelect id={id("target")} aria-label="Target"
              aria-describedby={describedBy("target") ?? (targetIssue() ? id("target-hint") : undefined)}
              options={targets} value={props.draft.targetKind}
              onValueChange={value => props.change({ targetKind: value === "existing_chat" ? value : "new_chat" })} />
          </DenField>
          <Show when={props.draft.targetKind === "existing_chat"} fallback={
            <>
              <DenField label="Workflow">
                <DenSelect id={id("workflow")} aria-describedby={describedBy("workflow")} aria-label="Workflow"
                  options={workflowOptions()} value={props.draft.workflowId}
                  onValueChange={workflowId => props.change({ workflowId })} />
              </DenField>
              <DenField label="Model (optional)">
                <DenInput placeholder="Follow project" value={props.draft.modelId}
                  onInput={event => props.change({ modelId: event.currentTarget.value })} />
              </DenField>
              <Show when={props.workflowError}>
                <p class="den-stage-activity-wide" role="status">Could not load additional workflows.
                  <DenButton type="button" variant="link" onClick={props.reloadWorkflows}>Retry</DenButton>
                </p>
              </Show>
            </>
          }>
            <DenField label="Session ID">
              <DenInput id={id("session")} aria-describedby={describedBy("session")} value={props.draft.targetSessionId}
                onInput={event => props.change({ targetSessionId: event.currentTarget.value })} />
            </DenField>
            <p class="den-stage-activity-hint">Workflow and model follow the existing chat.</p>
          </Show>
          <DenField label="Gate">
            <DenSelect id={id("gate")} aria-describedby={describedBy("gate")} aria-label="Gate"
              options={gateOptions()} disabled={!timerOnly() && !props.draft.gate}
              value={props.draft.gate?.kind ?? ""} onValueChange={changeGate} />
          </DenField>
          <Show when={!timerOnly()}>
            <p class="den-stage-activity-hint">Only timer conditions can use a gate.</p>
          </Show>
          <ShowLatest when={props.draft.gate}>
            {selector => <WatchSelectorFields fields={props.fields} prefix="gate" label="Gate" selector={selector()}
              onChange={gate => props.change({ gate })} />}
          </ShowLatest>
          <DenCheckbox class="den-stage-activity-wide" checked={props.draft.allowUnpriced}
            onChange={event => props.change({ allowUnpriced: event.currentTarget.checked })}>
            Allow unpriced models. Spend limits cannot be enforced for these models.
          </DenCheckbox>
        </div>
      </div>
    </>
  );
}
