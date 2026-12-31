import type { BriefingFailureKind, BriefingSectionFailure, BriefingSummarySection } from "../api/types.ts";
import { Show, createEffect, createSignal, untrack } from "solid-js";
import { BriefingInline, BriefingMark } from "./BriefingSummary.tsx";
import { briefingCopy } from "./briefing-copy.ts";
import { SUMMARY_FADE_CLASS, createSummaryFade } from "./summary-fade.ts";

const summaryFailureCopy: Record<BriefingFailureKind, string> = {
  unavailable_generator: "The summary model is unavailable.",
  slot_busy: "The summary model is busy.",
  queue_expired: "The summary request expired while waiting.",
  screening_failed: "The host could not send the summary request after screening.",
  deadline_exceeded: "The summary request expired.",
  canceled: "The summary request was canceled.",
  provider_failed: "The model provider could not generate the summary.",
  empty_output: "The summary model returned no text.",
  malformed_output: "The model returned a summary in an unsupported format.",
};

export type ActivitySummaryText = Pick<BriefingSummarySection, "text" | "source">;

/** What an opened activity's summary region shows. */
export type ActivitySummaryState =
  | { kind: "pending"; purpose?: ActivitySummaryText }
  | { kind: "ready"; purpose?: ActivitySummaryText; change?: ActivitySummaryText; purposeError?: BriefingSectionFailure; changeError?: BriefingSectionFailure; recordId: string }
  | { kind: "missing"; purpose?: ActivitySummaryText; purposeError?: BriefingSectionFailure; changeError?: BriefingSectionFailure };

type Props = {
  state: ActivitySummaryState;
  /** The activity has not settled, so no change is expected yet. */
  running: boolean;
  onRetry: () => void;
};

/**
 * One summary line, held to a few lines until the person expands it. A line
 * still being written reserves that space.
 */
export function SummaryLine(props: {
  id: string;
  label?: string;
  summary?: ActivitySummaryText;
  error?: BriefingSectionFailure;
  waiting?: string;
  missing?: boolean;
  onRetry?: () => void;
}) {
  const held = untrack(() => !props.summary?.text);
  const [section, setSection] = createSignal<HTMLDivElement>();
  const [measure, setMeasure] = createSignal<HTMLParagraphElement>();
  const [clamped, setClamped] = createSignal(false);
  const [expanded, setExpanded] = createSignal(false);
  // Measure an unclamped copy because the visible text reports only its clipped height.
  createEffect(
    () => [props.summary?.text, section(), measure(), expanded()] as const,
    ([text, sectionEl, measureEl, isExpanded]) => {
      if (!text) {
        setClamped(false);
        return;
      }
      if (!sectionEl || !measureEl || isExpanded) return;
      const check = () => {
        const style = getComputedStyle(sectionEl);
        const lines = Number.parseFloat(style.getPropertyValue("--den-activity-summary-lines")) || 3;
        const lineHeight = Number.parseFloat(getComputedStyle(measureEl).lineHeight) || 0;
        setClamped(lineHeight > 0 && measureEl.getBoundingClientRect().height > lines * lineHeight + 1);
      };
      const observer = typeof ResizeObserver === "undefined" ? undefined : new ResizeObserver(check);
      observer?.observe(measureEl);
      check();
      return () => observer?.disconnect();
    },
  );
  return (
    <div
      ref={setSection}
      class="den-activity-summary__section"
      data-section={props.id}
      data-failure-kind={props.missing && !props.summary?.text ? props.error?.kind : undefined}
      data-failure-stage={props.missing && !props.summary?.text ? props.error?.stage : undefined}
      data-held={held && !expanded() ? "" : undefined}
      data-clamped={clamped() && !expanded() ? "" : undefined}
    >
      <Show when={!props.summary || props.summary.source === "summarizer"}><BriefingMark /></Show>
      <div class="den-activity-summary__body">
        <p class="den-activity-summary__text" data-expanded={expanded() ? "" : undefined}>
          <Show when={props.label}>{(label) => <><strong class="den-briefing-summary__label">{label()}:</strong>{" "}</>}</Show>
          <Show when={props.summary?.text} keyed fallback={
            <span class="den-briefing-summary__waiting">
              {props.missing ? (props.error ? summaryFailureCopy[props.error.kind] : briefingCopy.notArrived) : props.waiting}
            </span>
          }>
            {(text) => <BriefingInline text={text} />}
          </Show>
        </p>
        <p class="den-activity-summary__measure" aria-hidden="true" ref={setMeasure}>
          <Show when={props.label}>{(label) => <><strong class="den-briefing-summary__label">{label()}:</strong>{" "}</>}</Show><BriefingInline text={props.summary?.text ?? ""} />
        </p>
        <Show when={props.missing && !props.summary?.text}>
          <button type="button" class="den-chat-content-link" data-testid="activity-summary-retry" aria-label={`Retry ${props.id} summary`} onClick={() => props.onRetry?.()}>{briefingCopy.retry}</button>
        </Show>
        <Show when={clamped() && !expanded()}>
          <button type="button" class="den-chat-content-link den-activity-summary__more" data-testid="activity-summary-show-all" aria-label={`Show all ${props.id}`} onClick={() => setExpanded(true)}>{briefingCopy.showAll}</button>
        </Show>
      </div>
    </div>
  );
}

export function ActivitySummary(props: Props) {
  const ready = () => props.state.kind === "ready" ? props.state : undefined;
  const fade = createSummaryFade(() => {
    const summary = ready();
    return summary ? `${summary.recordId}\0activity` : undefined;
  });
  return (
    <div class="den-activity-summary-frame">
      <div class="den-activity-summary" data-testid="activity-summary" data-state={props.state.kind}>
        <div class={["den-activity-summary__sections", { [SUMMARY_FADE_CLASS]: fade() }]}>
          <SummaryLine
            id="intent" label="Intent" summary={props.state.purpose}
            error={props.state.kind !== "pending" ? props.state.purposeError : undefined}
            waiting={briefingCopy.waiting}
            missing={props.state.kind === "missing" || (props.state.kind === "ready" && !props.state.purpose)}
            onRetry={props.onRetry}
          />
          <SummaryLine
            id="outcome" label="Outcome" summary={ready()?.change}
            error={props.state.kind !== "pending" ? props.state.changeError : undefined}
            waiting={props.running ? briefingCopy.resultPending : briefingCopy.waiting}
            missing={!props.running && (props.state.kind === "missing" || (props.state.kind === "ready" && !props.state.change))}
            onRetry={props.onRetry}
          />
        </div>
      </div>
    </div>
  );
}
