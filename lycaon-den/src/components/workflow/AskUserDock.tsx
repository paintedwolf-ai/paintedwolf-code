import { ASK_COMPARE_LABELS } from "../../chat/host-markers.generated.ts";
import { For, Show, createEffect, createMemo, createSignal, onCleanup, untrack } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type { FeedbackResponseType, PromptSecretReferencePart, WorkflowFeedbackMeta } from "../../api/types.ts";
import { FEEDBACK_RESPONSE_TYPE, MANAGED_SECRET_SCOPE } from "../../api/vocab.generated.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import {
  composeFeedbackSubmitAnswer,
  isFeedbackNoLongerPendingError,
} from "../../workflow/workflow-feedback-card-model.ts";
import { refreshWorkflowState } from "../../chat/workflow/workflow-actions.ts";
import { MarkdownBody } from "../transcript/MarkdownBody.tsx";
import { FeedbackArtifactThumb } from "./WorkflowFeedbackArtifacts.tsx";
import { DenCheckboxControl } from "../primitives/DenCheckbox.tsx";
import { DenRadioControl } from "../primitives/DenRadio.tsx";
import { Scrollport } from "../primitives/Scrollport.tsx";
import { bindingForHandler } from "../../shortcuts/display-binding-for.ts";
import { focusRegion } from "../../shortcuts/focus-region.ts";
import { hasComposerDraft } from "../../chat/composer/composer-drafts.ts";
import {
  createDockCollapse,
  DockCollapseBody,
  DockCollapseHead,
} from "../primitives/DockCollapse.tsx";
import { isImeComposition } from "../../platform/interaction/ime-composition.ts";

export type AskUserDockSubmitFn = (
  composerText: string,
  secrets?: PromptSecretReferencePart[],
  hasUnsupportedAttachments?: boolean,
) => Promise<boolean | "keep-draft">;

function matchDeclaredOption(
  options: readonly string[],
  raw: string,
): string | undefined {
  const normalized = raw.trim().toLowerCase();
  if (!normalized) return undefined;
  return options.find((opt) => opt.trim().toLowerCase() === normalized);
}

type Props = {
  meta: WorkflowFeedbackMeta;
  client: LycaonClient;
  sessionId: string;
  runId: string;
  runRevision: number;
  appStore?: AppStore | null;
  entryKey?: string;
  registerSubmit?: (fn: AskUserDockSubmitFn | undefined) => void;
  onAnswerReadyChange?: (ready: boolean) => void;
  onChoiceEnterTargetChange?: (
    acceptsTarget: ((target: EventTarget | null) => boolean) | null,
  ) => void;
  minimized?: boolean;
  onMinimizedChange?: (next: boolean) => void;
  /** An answer is on its way to the host. */
  onSubmitStart?: () => void;
  onResolved?: () => void;
  onAnsweredElsewhere?: (message: string) => void;
};


const PROMPT_MAX_HEIGHT = "12rem";
const OPTIMISTIC_FEEDBACK_STAMP = Symbol("optimisticFeedbackStamp");

type StampedWorkflowFeedback = WorkflowFeedbackMeta & {
  [OPTIMISTIC_FEEDBACK_STAMP]?: symbol;
};

type OptimisticFeedbackStamp = {
  id: string;
  token: symbol;
  seq: number;
  answer: string;
  resolvedBy: NonNullable<WorkflowFeedbackMeta["resolved_by"]>;
};

function agentUseLifetime(ttlMs: number | undefined): string {
  if (!ttlMs || ttlMs <= 0) return "No agent-use deadline";
  const seconds = Math.round(ttlMs / 1000);
  if (seconds % 86_400 === 0) {
    const days = seconds / 86_400;
    return `Agent use ends in ${days} day${days === 1 ? "" : "s"}`;
  }
  if (seconds % 3_600 === 0) {
    const hours = seconds / 3_600;
    return `Agent use ends in ${hours} hour${hours === 1 ? "" : "s"}`;
  }
  if (seconds % 60 === 0) {
    const minutes = seconds / 60;
    return `Agent use ends in ${minutes} minute${minutes === 1 ? "" : "s"}`;
  }
  return `Agent use ends in ${seconds} seconds`;
}

export function AskUserDock(props: Props) {
  const collapse = createDockCollapse({
    minimized: () => props.minimized,
    onMinimizedChange: (next) => props.onMinimizedChange?.(next),
  });
  const responseType = () => props.meta.response_type;
  const options = () => props.meta.options ?? [];
  const artifactId = () => (props.meta.artifact_id ?? "").trim();
  const compareIds = createMemo(() => {
    const ids = (props.meta.artifact_ids ?? [])
      .map((id) => id.trim())
      .filter(Boolean)
      .slice(0, ASK_COMPARE_LABELS.length);
    if (ids.length >= 2) return ids;
    const one = artifactId();
    return one ? [one] : [];
  });
  const isCompare = () =>
    props.meta.purpose === "compare" && (props.meta.artifact_ids?.length ?? 0) >= 2;
  const isMulti = () => responseType() === FEEDBACK_RESPONSE_TYPE.MULTI_CHOICE;
  const isText = () => responseType() === FEEDBACK_RESPONSE_TYPE.TEXT;
  const isSecret = () => responseType() === FEEDBACK_RESPONSE_TYPE.SECRET;
  const allowOther = () => props.meta.allow_other === true;
  const compareOption = (index: number) =>
    options()[index] ?? ASK_COMPARE_LABELS[index] ?? String(index + 1);

  let pickedSingle: string | null = null;
  let pickedCompare: string | null = null;
  let pickedMulti = new Set<string>();
  let submittingNow = false;
  let secretDraft = "";
  let disposed = false;
  let dockEl: HTMLDivElement | undefined;
  const [singleChoice, publishSingleChoice] = createSignal<string | null>(pickedSingle);
  const [compareChoice, publishCompareChoice] = createSignal<string | null>(pickedCompare);
  const [multi, publishMulti] = createSignal<ReadonlySet<string>>(pickedMulti);
  const [submitting, setSubmitting] = createSignal(false);
  const [error, setError] = createSignal<string | null>(null);
  const [secretValue, publishSecretValue] = createSignal(secretDraft);
  const [secretVisible, setSecretVisible] = createSignal(false);

  const setSingleChoice = (choice: string) => {
    pickedSingle = choice;
    publishSingleChoice(choice);
  };
  const setCompareChoice = (choice: string) => {
    pickedCompare = choice;
    publishCompareChoice(choice);
  };
  const setSecretValue = (value: string) => {
    secretDraft = value;
    publishSecretValue(value);
  };
  onCleanup(() => {
    disposed = true;
    secretDraft = "";
  });

  const promptPeek = createMemo(() =>
    props.meta.prompt.replace(/\s+/g, " ").trim(),
  );

  const toggleMulti = (key: string, checked: boolean) => {
    pickedMulti = new Set(pickedMulti);
    if (checked) pickedMulti.add(key);
    else pickedMulti.delete(key);
    publishMulti(pickedMulti);
  };

  const composedChoices = (composerText: string): { choices: string[] } | { error: string } => {
    const other = composerText.trim();
    const picked = options().filter((o) => pickedMulti.has(o));
    if (other) {
      if (options().length === 0) {
        picked.push(other);
        return { choices: picked };
      }
      const matched = matchDeclaredOption(options(), other);
      if (matched) {
        if (!picked.some((p) => p.trim().toLowerCase() === matched.trim().toLowerCase())) {
          picked.push(matched);
        }
      } else if (!allowOther()) {
        return { error: "Choose from the listed options, or clear the composer text before sending." };
      } else {
        picked.push(other);
      }
    }
    return { choices: picked };
  };

  // Returns an ownership token for the stored optimistic stamp so rollback
  // never erases an authoritative host update (even one with identical values).
  const stampOptimisticAnswer = (
    answer: string,
    resolvedBy: NonNullable<WorkflowFeedbackMeta["resolved_by"]>,
  ): OptimisticFeedbackStamp | undefined => {
    const store = props.appStore;
    const id = (props.entryKey ?? "").trim();
    if (!store || !id) return undefined;
    const existing = store.state.messages.find((m) => m.id === id);
    if (!existing?.workflow_feedback) return undefined;
    const token = Symbol("optimistic-answer");
    const stampedFeedback: StampedWorkflowFeedback = {
      ...existing.workflow_feedback,
      answer,
      resolved_by: resolvedBy,
    };
    Object.defineProperty(stampedFeedback, OPTIMISTIC_FEEDBACK_STAMP, {
      value: token,
      enumerable: false,
    });
    const applied = store.actions.upsertMessage({
      ...existing,
      workflow_feedback: stampedFeedback,
    });
    if (!applied) return undefined;
    return {
      id,
      token,
      seq: existing.seq ?? 0,
      answer,
      resolvedBy,
    };
  };

  const clearOptimisticAnswer = (stamp: OptimisticFeedbackStamp | undefined) => {
    const store = props.appStore;
    if (!store || !stamp) return;
    const existing = store.state.messages.find((m) => m.id === stamp.id);
    if (!existing?.workflow_feedback) return;
    const feedback = existing.workflow_feedback as StampedWorkflowFeedback;
    if ((existing.seq ?? 0) !== stamp.seq) return;
    if (feedback[OPTIMISTIC_FEEDBACK_STAMP] !== stamp.token) return;
    if (feedback.answer !== stamp.answer || feedback.resolved_by !== stamp.resolvedBy) return;
    store.actions.upsertMessage({
      ...existing,
      workflow_feedback: {
        ...existing.workflow_feedback,
        answer: undefined,
        resolved_by: undefined,
      },
    });
  };

  const answeredElsewhereMessage = (hasDraft: boolean) =>
    hasDraft
      ? "This question is no longer open. Your draft was kept."
      : "This question is no longer open.";

  const refreshRunAfterRejection = () => {
    if (!props.appStore || typeof props.client.getActiveWorkflowRun !== "function") return;
    void refreshWorkflowState(
      props.appStore,
      props.client,
      props.sessionId,
      "",
      [],
      { catalog: false, history: false, blueprints: false },
    ).catch(() => {});
  };

  /** False once this dock shows another question; a late answer must not touch that one. */
  const asksStill = (runId: string, phaseId: string) =>
    props.runId === runId && props.meta.phase_id === phaseId;

  const resolveWith = async (
    rt: FeedbackResponseType,
    submittedText: string,
    submittedChoices: string[],
    secrets?: PromptSecretReferencePart[],
    hasDraft = false,
  ) => {
    if (disposed || submittingNow) return false;
    const phaseId = props.meta.phase_id;
    if (!phaseId) return false;
    if (!props.runId || props.runRevision < 1) {
      setError("This workflow changed. Refresh it before answering.");
      return false;
    }
    if (rt === FEEDBACK_RESPONSE_TYPE.TEXT) {
      if (!submittedText.trim() && !secrets?.length) return false;
    } else if (submittedChoices.length === 0) {
      return false;
    }
    const startRunId = props.runId;
    const startPhaseId = phaseId;
    const optimistic = composeFeedbackSubmitAnswer(rt, submittedText, submittedChoices);
    const stampedId = stampOptimisticAnswer(optimistic, "user");
    submittingNow = true;
    props.onSubmitStart?.();
    setSubmitting(true);
    setError(null);
    const submitAtRevision = (revision: number) => {
      if (rt === FEEDBACK_RESPONSE_TYPE.TEXT) {
        return props.client.resolveWorkflowFeedback(startRunId, startPhaseId, {
          expected_revision: revision,
          response: submittedText.trim(),
          secrets,
        });
      }
      return props.client.resolveWorkflowDecision(startRunId, startPhaseId, {
        expected_revision: revision,
        choices: submittedChoices,
        secrets,
      });
    };
    try {
      await submitAtRevision(props.runRevision);
      if (!disposed && asksStill(startRunId, startPhaseId)) props.onResolved?.();
      return true;
    } catch (err) {
      clearOptimisticAnswer(stampedId);
      if (!asksStill(startRunId, startPhaseId)) return false;
      if (isFeedbackNoLongerPendingError(err)) {
        const message = answeredElsewhereMessage(hasDraft);
        setError(message);
        props.onAnsweredElsewhere?.(message);
      } else {
        setError(err instanceof Error ? err.message : String(err));
      }
      refreshRunAfterRejection();
      return false;
    } finally {
      submittingNow = false;
      setSubmitting(false);
    }
  };

  const resolveSecret = async (hasDraft = false) => {
    if (disposed || submittingNow || secretDraft.length === 0) return false;
    const phaseId = props.meta.phase_id;
    if (!phaseId || !props.runId || props.runRevision < 1) {
      setError("This workflow changed. Refresh it before answering.");
      return false;
    }
    const startRunId = props.runId;
    submittingNow = true;
    props.onSubmitStart?.();
    setSubmitting(true);
    setError(null);
    try {
      await props.client.resolveWorkflowSecret(startRunId, phaseId, {
        expected_revision: props.runRevision,
        secret_value: secretDraft,
      });
      setSecretValue("");
      setSecretVisible(false);
      if (!disposed && asksStill(startRunId, phaseId)) props.onResolved?.();
      return true;
    } catch (err) {
      if (!asksStill(startRunId, phaseId)) {
        // The value was typed for the earlier question; it must not be offered to this one.
        setSecretValue("");
        setSecretVisible(false);
        return false;
      }
      if (isFeedbackNoLongerPendingError(err)) {
        setSecretValue("");
        setSecretVisible(false);
        const message = answeredElsewhereMessage(hasDraft);
        setError(message);
        props.onAnsweredElsewhere?.(message);
      } else {
        setError(err instanceof Error ? err.message : String(err));
      }
      refreshRunAfterRejection();
      return false;
    } finally {
      submittingNow = false;
      setSubmitting(false);
    }
  };

  const submitFromComposer: AskUserDockSubmitFn = async (
    composerText,
    secrets,
    hasUnsupportedAttachments,
  ) => {
    const submittedProtectedField = isSecret() && secretDraft.length > 0;
    if (!submittedProtectedField && hasUnsupportedAttachments) {
      setError(
        "Workflow answers cannot include staged files or pasted attachments. Remove them from the composer before sending.",
      );
      if (collapse.minimized()) collapse.setMinimized(false);
      return false;
    }
    const ok = await submitAnswer(composerText, secrets);
    // Reveal incomplete answers.
    if (!ok && collapse.minimized()) collapse.setMinimized(false);
    return ok && submittedProtectedField ? "keep-draft" : ok;
  };

  const submitAnswer: AskUserDockSubmitFn = async (composerText, secrets) => {
    const rt = responseType();
    const hasDraft = composerText.trim().length > 0 || Boolean(secrets?.length);
    if (isSecret()) {
      return secretDraft.length > 0
        ? resolveSecret(hasDraft)
        : resolveWith(FEEDBACK_RESPONSE_TYPE.TEXT, composerText, [], undefined, hasDraft);
    }
    // Multi-choice validates typed text against declared options and allow_other.
    if (isMulti()) {
      const result = composedChoices(composerText);
      if ("error" in result) {
        setError(result.error);
        return false;
      }
      return resolveWith(rt, "", result.choices, secrets, hasDraft);
    }
    if (rt === FEEDBACK_RESPONSE_TYPE.TEXT) {
      return resolveWith(FEEDBACK_RESPONSE_TYPE.TEXT, composerText, [], secrets, hasDraft);
    }
    const other = composerText.trim();
    const picked = isCompare() ? pickedCompare : pickedSingle;
    const effectiveOptions = isCompare()
      ? compareIds().map((_, index) => compareOption(index))
      : options();
    if (other) {
      if (effectiveOptions.length === 0) {
        return resolveWith(FEEDBACK_RESPONSE_TYPE.SINGLE_CHOICE, "", [other], secrets, hasDraft);
      }
      const matched = matchDeclaredOption(effectiveOptions, other);
      if (allowOther()) {
        return resolveWith(FEEDBACK_RESPONSE_TYPE.SINGLE_CHOICE, "", [matched ?? other], secrets, hasDraft);
      }
      if (!matched) {
        setError("Choose one of the listed options, or clear the composer text before sending.");
        return false;
      }
      if (picked && picked.trim().toLowerCase() !== matched.trim().toLowerCase()) {
        setError("Selected option and typed text disagree. Clear the composer text or select the matching option.");
        return false;
      }
      return resolveWith(FEEDBACK_RESPONSE_TYPE.SINGLE_CHOICE, "", [matched], secrets, hasDraft);
    }
    return resolveWith(FEEDBACK_RESPONSE_TYPE.SINGLE_CHOICE, "", picked ? [picked] : [], secrets, hasDraft);
  };

  createEffect(() => ({ register: props.registerSubmit }), ({ register }) => {
    if (!register) return;
    register(submitFromComposer);
    return () => register(undefined);
  });

  /** Selection-only submission state. */
  const answerReady = createMemo(() => {
    if (isSecret()) return secretValue().length > 0;
    if (isCompare()) return Boolean(compareChoice());
    if (isText() || options().length === 0) return false;
    if (isMulti()) return options().some((opt) => multi().has(opt));
    return Boolean(singleChoice());
  });

  createEffect(
    () => ({ ready: answerReady(), notify: props.onAnswerReadyChange }),
    ({ ready, notify }) => { notify?.(ready); },
  );

  // Only choice phases arm Enter-from-choice; secret phases keep explicit submission.
  const choiceEnterReady = createMemo(
    () => !isSecret() && !isText() && answerReady(),
  );
  createEffect(
    () => ({
      ready: choiceEnterReady(),
      notify: props.onChoiceEnterTargetChange,
      runId: props.runId,
      runRevision: props.runRevision,
      phaseId: props.meta.phase_id,
    }),
    ({ ready, notify, runId, runRevision, phaseId }) => {
      if (!notify) return;
      if (!ready || !runId || !phaseId) {
        notify(null);
        return;
      }
      const el = dockEl;
      notify((target) => {
        if (disposed || submittingNow || !el || !el.isConnected) return false;
        if (
          props.runId !== runId ||
          props.runRevision !== runRevision ||
          props.meta.phase_id !== phaseId
        ) {
          return false;
        }
        return target instanceof Node && el.contains(target);
      });
    },
  );
  onCleanup(() => {
    untrack(() => props.onAnswerReadyChange?.(false), false);
    untrack(() => props.onChoiceEnterTargetChange?.(null), false);
  });

  const hint = createMemo(() => {
    if (isSecret()) return "The agent receives only a managed reference from the protected field, never its value. A reply in the composer is an ordinary message.";
    if (isText()) return undefined;
    const send = bindingForHandler("composer.send");
    if (answerReady()) return `Press ${send} to submit your answer`;
    if (isCompare()) return `Click an image to select it, then ${send}`;
    if (isMulti()) return `Select one or more, then ${send}`;
    return `Select one, then ${send}`;
  });

  const composerArmed = createMemo(() => hasComposerDraft(props.sessionId));

  const showsRail = () => !isText() && !isSecret() && (isCompare() || options().length > 0);

  const railText = createMemo(() => {
    if (!composerArmed()) return undefined;
    if (!allowOther()) {
      return "Only listed options are accepted for this question.";
    }
    return isMulti()
      ? "Send adds what you typed to the options you picked."
      : "Send submits what you typed instead of an option.";
  });

  return (
    <div
      ref={dockEl}
      class="den-ask-user-dock den-dock-collapse"
      data-testid="ask-user-dock"
      data-response-type={responseType()}
      data-purpose={props.meta.purpose || undefined}
      data-phase-id={props.meta.phase_id}
      data-minimized={collapse.minimized() ? "" : undefined}
      data-composer-armed={composerArmed() ? "" : undefined}
      role="region"
      aria-label="Your input"
    >
      <DockCollapseHead
        collapse={collapse}
        class="den-ask-user-dock-head"
        lead={() => (
          <span class="den-ask-user-dock-eyebrow">
            <span class="den-ask-user-dock-eyebrow-dot" aria-hidden="true" />
            Your input
          </span>
        )}
        peek={promptPeek()}
        expandLabel="Expand your input"
        minimizeLabel="Minimize your input"
        expandTestid="ask-user-dock-expand"
        minimizeTestid="ask-user-dock-minimize"
      />

      <DockCollapseBody>
        <Scrollport
          class="den-ask-user-dock-prompt"
          data-testid="workflow-feedback-prompt"
          style={{ "max-height": PROMPT_MAX_HEIGHT }}
        >
          <MarkdownBody source={props.meta.prompt} />
        </Scrollport>

        {(() => {
          const ids = compareIds();
          if (ids.length === 0) return null;
          return (
              <div
                class={["den-workflow-feedback-card-compare-grid", {
                  "den-workflow-feedback-card-compare-grid--pair": ids.length === 2,
                  "den-workflow-feedback-card-compare-grid--trio": ids.length === 3,
                  "den-workflow-feedback-card-compare-grid--quad": ids.length >= 4,
                  "den-ask-user-dock-superseded": composerArmed(),
                }]}
                data-testid="workflow-feedback-compare-grid"
              >
                <For each={ids}>
                  {(id, index) => (
                    <FeedbackArtifactThumb
                      client={props.client}
                      sessionId={props.sessionId}
                      artifactId={id}
                      selectable={isCompare()}
                      selected={compareChoice() === compareOption(index())}
                      disabled={submitting()}
                      label={isCompare() ? compareOption(index()) : undefined}
                      radioName={`ask-user-dock-artifact-${props.meta.phase_id}`}
                      onSelect={() => setCompareChoice(compareOption(index()))}
                    />
                  )}
                </For>
              </div>
          );
        })()}

        <Show when={!isText() && !isMulti() && !isCompare()}>
          <Scrollport
            class="den-ask-user-dock-options"
            classList={{ "den-ask-user-dock-superseded": composerArmed() }}
            contentClass="den-ask-user-dock-options__content"
            role="radiogroup"
            aria-label="Choices"
          >
            <For each={options()}>
              {(opt) => (
                <label class="den-ask-user-dock-opt" data-testid="workflow-feedback-option">
                  <DenRadioControl
                    name={`ask-user-dock-choice-${props.meta.phase_id}`}
                    value={opt}
                    checked={singleChoice() === opt}
                    disabled={submitting()}
                    onChange={() => setSingleChoice(opt)}
                  />
                  <span class="den-ask-user-dock-opt-label">{opt}</span>
                </label>
              )}
            </For>
          </Scrollport>
        </Show>

        <Show when={isMulti()}>
          <Scrollport
            class="den-ask-user-dock-options"
            contentClass="den-ask-user-dock-options__content"
            role="group"
            aria-label="Choices"
          >
            <For each={options()}>
              {(opt) => (
                <label class="den-ask-user-dock-opt" data-testid="workflow-feedback-option">
                  <DenCheckboxControl
                    value={opt}
                    checked={multi().has(opt)}
                    disabled={submitting()}
                    onChange={(event) => toggleMulti(opt, event.currentTarget.checked)}
                  />
                  <span class="den-ask-user-dock-opt-label">{opt}</span>
                </label>
              )}
            </For>
          </Scrollport>
        </Show>

        <Show when={isSecret()}>
          <div class="den-ask-user-dock-secret" data-testid="workflow-secret-input">
            <label class="den-ask-user-dock-secret-label" for={`workflow-secret-${props.meta.phase_id}`}>
              {props.meta.secret?.name ?? "Secret value"}
            </label>
            <div class="den-ask-user-dock-secret-row">
              <input
                id={`workflow-secret-${props.meta.phase_id}`}
                class="den-ask-user-dock-secret-input"
                type={secretVisible() ? "text" : "password"}
                autocomplete="new-password"
                autocapitalize="none"
                spellcheck={false}
                value={secretValue()}
                disabled={submitting()}
                onInput={(event) => setSecretValue(event.currentTarget.value)}
                onKeyDown={(event) => {
                  if (isImeComposition(event)) return;
                  if (event.key === "Enter" && secretDraft.length > 0) {
                    event.preventDefault();
                    void resolveSecret();
                  }
                }}
              />
              <button
                type="button"
                class="den-ask-user-dock-secret-visibility"
                data-testid="workflow-secret-visibility"
                aria-label={secretVisible() ? "Hide secret" : "Show secret"}
                aria-pressed={secretVisible() ? "true" : "false"}
                disabled={submitting()}
                onClick={() => setSecretVisible((visible) => !visible)}
              >
                {secretVisible() ? "Hide" : "Show"}
              </button>
              <button
                type="button"
                class="den-ask-user-dock-secret-submit"
                data-testid="workflow-secret-submit"
                disabled={!answerReady() || submitting()}
                onClick={() => void resolveSecret()}
              >
                {submitting() ? "Storing…" : "Store secret"}
              </button>
            </div>
            <Show when={props.meta.secret?.purpose}>
              {(purpose) => <p class="den-ask-user-dock-secret-purpose">{purpose()}</p>}
            </Show>
            <p class="den-ask-user-dock-secret-purpose" data-testid="workflow-secret-policy">
              {props.meta.secret?.scope === MANAGED_SECRET_SCOPE.PROJECT
                ? "Available to later chats in this project"
                : "Available only to this chat"}
              {" · "}
              {agentUseLifetime(props.meta.secret?.agent_use_ttl_ms)}
            </p>
          </div>
        </Show>

        <Show when={composerArmed() ? undefined : hint()}>
          {(text) => (
            <p class="den-ask-user-dock-hint" data-testid="ask-user-dock-hint">
              {text()}
            </p>
          )}
        </Show>
      </DockCollapseBody>

      <Show when={showsRail()}>
        <button
          type="button"
          class={{
            "den-ask-user-dock-rail": true,
            "den-ask-user-dock-rail--armed": composerArmed(),
          }}
          data-testid="ask-user-redirect-rail"
          onClick={() => focusRegion("composer")}
        >
          <span class="den-ask-user-dock-rail-icon" aria-hidden="true">
            ⤷
          </span>
          <Show
            when={railText()}
            fallback={
              <span>
                Not listed?{" "}
                <span class="den-ask-user-dock-rail-link">type below</span> and
                Send.
              </span>
            }
          >
            {(text) => <span>{text()}</span>}
          </Show>
        </button>
      </Show>

      <Show when={error()}>
        {(msg) => (
          <p class="den-ask-user-dock-error" data-testid="workflow-feedback-error">
            {msg()}
          </p>
        )}
      </Show>
    </div>
  );
}
