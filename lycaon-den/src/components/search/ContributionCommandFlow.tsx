import { CONTRIBUTION_RESULT_TREATMENT } from "../../api/vocab.generated.ts";
import { For, Match, Show, Switch, createEffect, createMemo, createSignal, createUniqueId, onCleanup, untrack } from "solid-js";
import type {
  ContributionChoice,
  ContributionCommand,
  ContributionInputField,
  ContributionInteractionStep,
} from "../../api/types.ts";
import {
  dispatchContributionCommand,
  commandInvokeContext,
  dispatchFailureMessage,
  type DispatchDeps,
} from "../../contributions/dispatch.ts";
import { contributionFrame } from "../../contributions/contribution-store.ts";
import { DenCheckbox } from "../primitives/DenCheckbox.tsx";
import { DenNumberInput } from "../primitives/DenNumberInput.tsx";
import { DenRadio } from "../primitives/DenRadio.tsx";
import { DenSelect } from "../primitives/DenSelect.tsx";
import { ThemeIcon } from "../primitives/ThemeIcon.tsx";
import { Scrollport } from "../primitives/Scrollport.tsx";
import { copyToClipboard } from "../../utils/clipboard.ts";

type Props = {
  command: ContributionCommand;
  frameRevision?: string;
  deps: DispatchDeps;
  onBack: () => void;
  onClose: () => void;
  initialAnswers?: Record<string, unknown>;
  autoSubmit?: boolean;
};

export function ContributionCommandFlow(props: Props) {
  // A form keeps the editor target and frame revision the person saw when opening it.
  const invocationContext = untrack(() => commandInvokeContext(props.deps.projectId), false) ?? {};
  const shownFrameRevision = untrack(
    () => props.frameRevision ?? props.deps.expectedFrameRevision ?? contributionFrame()?.frame_revision,
    false,
  );
  const initialAnswers = untrack(() => {
    const values = { ...props.initialAnswers };
    for (const field of props.command.input ?? []) {
      if (field.default === undefined || values[field.id] !== undefined) continue;
      values[field.id] = field.default;
      for (const step of props.command.interaction?.steps ?? []) {
        if (!predicateHolds(step, values)) delete values[step.id];
      }
    }
    return values;
  }, false);
  const [answers, setAnswers] = createSignal<Record<string, unknown>>(initialAnswers);
  const [stepIndex, setStepIndex] = createSignal(0);
  const [running, setRunning] = createSignal(false);
  const [loadingChoices, setLoadingChoices] = createSignal(false);
  const busy = () => running() || loadingChoices();
  const [error, setError] = createSignal("");
  const [output, setOutput] = createSignal<string | null>(null);
  const [choices, setChoices] = createSignal<Record<string, ContributionChoice[]>>({});
  let dynamicController: AbortController | null = null;
  let flowElement: HTMLDivElement | undefined;
  // Ignore in-flight completions after the flow unmounts.
  let disposed = false;
  onCleanup(() => {
    disposed = true;
  });

  const steps = createMemo(() =>
    (props.command.interaction?.steps ?? []).filter((step) => predicateHolds(step, answers())),
  );
  const currentStep = createMemo(() => steps()[stepIndex()]);

  const update = (id: string, value: unknown) => {
    const previousAnswers = answers();
    if (Object.is(previousAnswers[id], value)) {
      setError("");
      return;
    }
    const nextAnswers = { ...previousAnswers, [id]: value };
    const allSteps = props.command.interaction?.steps ?? [];
    const changedIds = new Set<string>([id]);
    const invalidatedChoiceStepIds = new Set<string>();

    let changed = true;
    while (changed) {
      changed = false;
      for (const step of allSteps) {
        if (!predicateHolds(step, nextAnswers)) {
          if (Object.hasOwn(nextAnswers, step.id)) {
            delete nextAnswers[step.id];
            changedIds.add(step.id);
            changed = true;
          }
          if (step.source && !invalidatedChoiceStepIds.has(step.id)) {
            invalidatedChoiceStepIds.add(step.id);
            changedIds.add(step.id);
            changed = true;
          }
          continue;
        }
        if (
          step.source &&
          Object.values(step.source.inputs ?? {}).some((inputId) => changedIds.has(inputId))
        ) {
          if (!invalidatedChoiceStepIds.has(step.id)) {
            invalidatedChoiceStepIds.add(step.id);
            changedIds.add(step.id);
            changed = true;
          }
          if (Object.hasOwn(nextAnswers, step.id)) {
            delete nextAnswers[step.id];
            changedIds.add(step.id);
            changed = true;
          }
        }
      }
    }

    setAnswers(nextAnswers);
    if (invalidatedChoiceStepIds.size > 0) {
      setChoices((current) => {
        const next = { ...current };
        for (const stepId of invalidatedChoiceStepIds) {
          delete next[stepId];
        }
        return next;
      });
      dynamicController?.abort();
      dynamicController = null;
      setLoadingChoices(false);
    }
    setError("");
  };

  let invoking = false;
  const invoke = async () => {
    if (invoking) return;
    invoking = true;
    setRunning(true);
    setError("");
    const result = await dispatchContributionCommand(
      props.command.id,
      shownFrameRevision !== undefined
        ? { ...props.deps, expectedFrameRevision: shownFrameRevision }
        : props.deps,
      invocationContext,
      answers(),
    );
    invoking = false;
    if (disposed) return;
    setRunning(false);
    if (!result.ok) {
      setError(dispatchFailureMessage(result) ?? "The command could not be run.");
      return;
    }
    if (props.command.result_treatment === CONTRIBUTION_RESULT_TREATMENT.OUTPUT && result.output != null) {
      setOutput(result.output);
      return;
    }
    props.onClose();
  };

  const submitForm = async (event: SubmitEvent) => {
    event.preventDefault();
    const invalid = validateFields(props.command.input ?? [], answers());
    if (invalid) { setError(invalid); return; }
    await invoke();
  };

  const advanceInteraction = async () => {
    const step = currentStep();
    if (!step) { await invoke(); return; }
    const invalid = validateStep(step, answers()[step.id]);
    if (invalid) { setError(invalid); return; }
    if (stepIndex() + 1 < steps().length) {
      setStepIndex((index) => index + 1);
      setError("");
      return;
    }
    await invoke();
  };

  /** The host refuses answers to steps that come after the question or do not apply. */
  const answersBefore = (step: ContributionInteractionStep): Record<string, unknown> => {
    const given = answers();
    const active = steps();
    const earlier = active.slice(0, active.findIndex((candidate) => candidate.id === step.id));
    return Object.fromEntries(
      earlier.filter(({ id }) => given[id] !== undefined).map(({ id }) => [id, given[id]]),
    );
  };

  const loadChoices = async (step: ContributionInteractionStep) => {
    const client = props.deps.client;
    const projectId = props.deps.projectId;
    const frame = contributionFrame();
    if (!client || !projectId || !frame) { setError("This choice source needs an open project."); return; }
    if (shownFrameRevision !== undefined && frame.frame_revision !== shownFrameRevision) {
      setError(dispatchFailureMessage({ ok: false, reason: "stale_frame" }) ?? "This command changed after it was opened.");
      return;
    }
    dynamicController?.abort();
    const controller = new AbortController();
    dynamicController = controller;
    const inputKey = choiceInputKey(step, answers());
    const requestRevision = shownFrameRevision ?? frame.frame_revision;
    setLoadingChoices(true); setError("");
    try {
      const response = await client.resolveContributionChoices(
        projectId, props.command.id, step.id,
        { frame_revision: requestRevision, answers: answersBefore(step) },
        controller.signal,
      );
      if (
        dynamicController === controller &&
        inputKey === choiceInputKey(step, answers()) &&
        (shownFrameRevision === undefined || contributionFrame()?.frame_revision === shownFrameRevision)
      ) {
        setChoices((current) => ({ ...current, [step.id]: response.choices }));
      }
    } catch (cause) {
      if (dynamicController === controller && !controller.signal.aborted) {
        setError(cause instanceof Error ? cause.message : String(cause));
      }
    } finally {
      if (dynamicController === controller) {
        dynamicController = null;
        setLoadingChoices(false);
      }
    }
  };

  createEffect(
    () => shownFrameRevision !== undefined && contributionFrame()?.frame_revision !== shownFrameRevision,
    (stale) => {
      if (!stale || !dynamicController) return;
      dynamicController.abort();
      dynamicController = null;
      setLoadingChoices(false);
    },
  );

  createEffect(() => undefined, () => {
    untrack(() => {
      if (props.autoSubmit || !(props.command.input?.length || props.command.interaction)) void invoke();
    }, false);
  });
  createEffect(() => {
    const count = steps().length;
    return count > 0 && stepIndex() >= count ? count - 1 : undefined;
  }, (last) => {
    if (last !== undefined) setStepIndex(last);
  });
  createEffect(() => [stepIndex(), output()], () => {
    queueMicrotask(() => flowElement?.querySelector<HTMLElement>(
      ".den-command-flow__result pre, .den-command-flow__body input, .den-command-flow__body select, .den-command-flow__body textarea, .den-command-flow__body button",
    )?.focus());
  });
  onCleanup(() => dynamicController?.abort());

  return (
    <div class="den-command-flow" data-testid="contribution-command-flow" ref={(element) => (flowElement = element)}>
      <header class="den-command-flow__header">
        <button type="button" class="den-command-flow__icon-button den-inset-icon-btn" aria-label="Back to results" data-testid="contribution-command-back" onClick={props.onBack}>
          <ThemeIcon slot="back" size={14} />
        </button>
        <div>
          <div class="den-command-flow__title">{props.command.title}</div>
          <div class="den-command-flow__provider">{props.command.category || "Other"} · {props.command.provider}</div>
        </div>
        <button type="button" class="den-command-flow__icon-button den-command-flow__close den-inset-icon-btn" aria-label="Close" onClick={props.onClose}>
          <ThemeIcon slot="dismiss" size={14} />
        </button>
      </header>

      <Show when={output() !== null} fallback={
        <Show when={props.command.interaction} fallback={
          <Scrollport
            class="den-command-flow__body"
            contentAs="form"
            contentClass="den-command-flow__content"
            content={{ onSubmit: (event) => void submitForm(event) }}
          >
            <For each={props.command.input ?? []}>{(field) =>
              <InputField field={field} value={answers()[field.id]} onValue={(value) => update(field.id, value)} />
            }</For>
            <Show when={error()}><div class="den-command-flow__error" role="alert">{error()}</div></Show>
            <button class="den-command-flow__primary" type="submit" data-testid="contribution-command-run" disabled={busy()}>{running() ? "Running…" : "Run"}</button>
          </Scrollport>
        }>
          <Scrollport class="den-command-flow__body" contentClass="den-command-flow__content">
            <Show when={currentStep()} keyed fallback={<div role="status">{running() ? "Running…" : "Preparing…"}</div>}>
              {(step) => <InteractionStepView
                step={step}
                value={answers()[step.id]}
                choices={step.values ?? choices()[step.id] ?? []}
                busy={busy()}
                loading={loadingChoices()}
                onValue={(value) => update(step.id, value)}
                onLoad={() => void loadChoices(step)}
              />}
            </Show>
            <Show when={error()}><div class="den-command-flow__error" role="alert">{error()}</div></Show>
            <div class="den-command-flow__actions">
              <button type="button" data-testid="contribution-command-step-back" onClick={() => stepIndex() > 0 ? setStepIndex((index) => index - 1) : props.onBack()}>Back</button>
              <button type="button" class="den-command-flow__primary" data-testid="contribution-command-step-primary" disabled={busy()} onClick={() => void advanceInteraction()}>
                {stepIndex() + 1 < steps().length ? "Next" : running() ? "Running…" : "Run"}
              </button>
            </div>
          </Scrollport>
        </Show>
      }>
        <Scrollport class="den-command-flow__body den-command-flow__result" contentClass="den-command-flow__content">
          <pre data-testid="contribution-command-output" tabindex="-1" aria-label="Command output">{output()}</pre>
          <div class="den-command-flow__actions">
            <button type="button" data-testid="contribution-command-result-back" onClick={props.onBack}>Back</button>
            <button data-testid="copy" type="button" onClick={() => void copyToClipboard(output() ?? "")}>Copy</button>
            <button type="button" class="den-command-flow__primary" onClick={props.onClose}>Close</button>
          </div>
        </Scrollport>
      </Show>
    </div>
  );
}

type FieldWidget = "checkbox" | "text" | "number" | "select" | "list";

const FIELD_WIDGET = {
  boolean: "checkbox",
  string: "text",
  project_path: "text",
  number: "number",
  enum: "select",
  string_list: "list",
} as const satisfies Record<ContributionInputField["type"], FieldWidget>;

/** A field type this version does not know has no widget, rather than a guessed text box. */
function fieldWidget(type: string | undefined): FieldWidget | "unsupported" {
  return type && Object.hasOwn(FIELD_WIDGET, type) ? FIELD_WIDGET[type as ContributionInputField["type"]] : "unsupported";
}

function InputField(props: { field: Omit<ContributionInputField, "type"> & { type: string | undefined }; value: unknown; onValue: (value: unknown) => void; labelledBy?: string }) {
  const field = () => props.field;
  const title = () => `${field().title}${field().required ? " *" : ""}`;
  const widget = () => fieldWidget(field().type);
  return <Show when={widget() === "checkbox"} fallback={
    <label class="den-command-flow__field">
      <span>{title()}</span>
      <Show when={field().description}><small>{field().description}</small></Show>
      <Switch>
        <Match when={widget() === "text"}>
          <input
            type="text"
            aria-labelledby={props.labelledBy}
            value={String(props.value ?? "")}
            onInput={(event) => props.onValue(event.currentTarget.value)}
          />
        </Match>
        <Match when={widget() === "number"}>
          <DenNumberInput
            aria-labelledby={props.labelledBy}
            value={String(props.value ?? "")}
            min={field().min}
            max={field().max}
            // Clearing a number field removes its answer.
            onNumber={(n) => props.onValue(n ?? undefined)}
          />
        </Match>
        <Match when={widget() === "list"}>
          <StringListField value={props.value} onValue={props.onValue} labelledBy={props.labelledBy} />
        </Match>
        <Match when={widget() === "select"}>
          <DenSelect
            aria-label={field().title ?? "Choice"}
            value={String(props.value ?? "")}
            placeholder="Select…"
            options={(field().values ?? []).map((value) => ({ value, label: value }))}
            onValueChange={props.onValue}
          />
        </Match>
        <Match when={widget() === "unsupported"}>
          <small data-testid="contribution-command-field-unsupported">This version of Painted Wolf Code can't ask for this answer.</small>
        </Match>
      </Switch>
    </label>
  }>
    <DenCheckbox
      aria-labelledby={props.labelledBy}
      class="den-command-flow__field"
      checked={props.value === true}
      onChange={(event) => props.onValue(event.currentTarget.checked)}
    >
      {title()}
      <Show when={field().description}><small>{field().description}</small></Show>
    </DenCheckbox>
  </Show>;
}

/** Local text preserves trailing newlines while typing. */
function StringListField(props: { value: unknown; onValue: (value: unknown) => void; labelledBy?: string }) {
  const parseList = (text: string) =>
    text.split("\n").map((entry) => entry.trim()).filter(Boolean);
  const external = () => (Array.isArray(props.value) ? (props.value as string[]) : []);
  const initial = untrack(external, false);
  const [raw, setRaw] = createSignal(initial.join("\n"));
  let emittedSignature = JSON.stringify(initial);
  createEffect(external, (incoming) => {
    // Equivalent lists preserve the text being edited.
    const signature = JSON.stringify(incoming);
    if (signature === emittedSignature) return;
    emittedSignature = signature;
    setRaw(incoming.join("\n"));
  });
  return (
    <textarea
      aria-labelledby={props.labelledBy}
      value={raw()}
      onInput={(event) => {
        const text = event.currentTarget.value;
        const parsed = parseList(text);
        setRaw(text);
        emittedSignature = JSON.stringify(parsed);
        props.onValue(parsed);
      }}
    />
  );
}

function InteractionStepView(props: { step: ContributionInteractionStep; value: unknown; choices: ContributionChoice[]; busy: boolean; loading: boolean; onValue: (value: unknown) => void; onLoad: () => void }) {
  const titleId = createUniqueId();
  return <div class="den-command-flow__step">
    <h3 id={titleId}>{props.step.title}</h3>
    <Show when={props.step.description}><p>{props.step.description}</p></Show>
    <Show when={props.step.kind === "choice"} fallback={
      <InputField field={{ id: props.step.id, title: "", type: stepInputType(props.step), required: props.step.required, min: props.step.min, max: props.step.max }} value={props.value} onValue={props.onValue} labelledBy={titleId} />
    }>
      <Show when={!props.step.source || props.choices.length > 0} fallback={<button type="button" disabled={props.busy} data-testid="contribution-command-load-choices" onClick={props.onLoad}>{props.loading ? "Loading…" : "Load choices"}</button>}>
        <div class="den-command-flow__choices" role={props.step.multiple ? "group" : "radiogroup"} aria-labelledby={titleId}>
          <For each={props.choices}>{(choice) => {
            const content = () => <span><strong>{choice.label}</strong><Show when={choice.description}><small>{choice.description}</small></Show><Show when={choice.detail}><small>{choice.detail}</small></Show></span>;
            const checked = () => choiceSelected(props.value, choice.id);
            return <Show when={props.step.multiple} fallback={
              <DenRadio
                name={props.step.id}
                checked={checked()}
                onChange={(event) => props.onValue(nextChoiceValue(props.value, choice.id, false, event.currentTarget.checked))}
              >
                {content()}
              </DenRadio>
            }>
              <DenCheckbox
                checked={checked()}
                onChange={(event) => props.onValue(nextChoiceValue(props.value, choice.id, true, event.currentTarget.checked))}
              >
                {content()}
              </DenCheckbox>
            </Show>;
          }}</For>
        </div>
      </Show>
    </Show>
  </div>;
}

const STEP_INPUT_TYPE = {
  string: "string",
  number: "number",
  boolean: "boolean",
  confirmation: "boolean",
  project_path: "project_path",
  choice: "enum",
} as const satisfies Record<ContributionInteractionStep["kind"], ContributionInputField["type"]>;

/** An unknown step kind has no input type, so its field shows as unsupported. */
function stepInputType(step: ContributionInteractionStep): ContributionInputField["type"] | undefined {
  return Object.hasOwn(STEP_INPUT_TYPE, step.kind) ? STEP_INPUT_TYPE[step.kind] : undefined;
}

function predicateHolds(step: ContributionInteractionStep, answers: Record<string, unknown>): boolean {
  if (!step.if) return true;
  const answer = answers[step.if.step];
  const expected = step.if.is;
  if (Array.isArray(answer) && Array.isArray(expected)) {
    return answer.length === expected.length && answer.every((value, index) => value === expected[index]);
  }
  return Object.is(answer, expected);
}

function choiceInputKey(step: ContributionInteractionStep, answers: Record<string, unknown>): string {
  return JSON.stringify(Object.entries(step.source?.inputs ?? {})
    .sort(([left], [right]) => left < right ? -1 : left > right ? 1 : 0)
    .map(([argument, answerId]) => [argument, answers[answerId]]));
}

function validateFields(fields: readonly ContributionInputField[], answers: Record<string, unknown>): string {
  for (const field of fields) {
    if (field.required && emptyValue(answers[field.id])) return `${field.title} is required.`;
  }
  return "";
}

function validateStep(step: ContributionInteractionStep, value: unknown): string {
  if (step.kind === "confirmation" && step.required && value !== true) return `${step.title} must be confirmed.`;
  return step.required && emptyValue(value) ? `${step.title} is required.` : "";
}

function emptyValue(value: unknown): boolean {
  return (
    value == null ||
    value === "" ||
    (typeof value === "number" && Number.isNaN(value)) ||
    (Array.isArray(value) && value.length === 0)
  );
}
function choiceSelected(value: unknown, id: string): boolean { return Array.isArray(value) ? value.includes(id) : value === id; }
function nextChoiceValue(value: unknown, id: string, multiple: boolean, checked: boolean): unknown {
  if (!multiple) return id;
  const current = Array.isArray(value) ? value.filter((member): member is string => typeof member === "string") : [];
  return checked ? [...new Set([...current, id])] : current.filter((member) => member !== id);
}
