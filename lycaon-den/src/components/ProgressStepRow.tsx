import { Show } from "solid-js";
import type { ProgressState, ProgressStep } from "../api/types.ts";
import { MarkdownBody } from "./transcript/MarkdownBody.tsx";
import { PROGRESS_STATE, VERIFICATION_DECISION } from "../api/vocab.generated.ts";

const INLINE_MARKDOWN_SYNTAX_RE = /[*_`~[\]\\<>#&]|^\s*(?:[-+>]|\d+\.)\s/;

export function progressStateGlyph(state: ProgressState): string {
  switch (state) {
    case PROGRESS_STATE.DONE:
      return "✓";
    case PROGRESS_STATE.NA:
      return "–";
    case PROGRESS_STATE.PENDING:
      return "○";
    default:
      state satisfies never;
      return "?";
  }
}

/** A step label; inline formatting renders only when the label carries any. */
export function ProgressStepLabel(props: { label: string }) {
  return (
    <Show
      when={INLINE_MARKDOWN_SYNTAX_RE.test(props.label)}
      fallback={<div class="markdown-body">{props.label}</div>}
    >
      <MarkdownBody inline literalHtml source={props.label} />
    </Show>
  );
}

function verificationStatusLabel(status: NonNullable<ProgressStep["verification"]>["status"]): string {
  switch (status) {
    case VERIFICATION_DECISION.VERIFIED:
      return "Verified";
    case VERIFICATION_DECISION.FAILED:
      return "Failed";
    case VERIFICATION_DECISION.UNVERIFIED:
      return "Unverified";
    case VERIFICATION_DECISION.SKIPPED:
      return "Skipped";
  }
}

/** One checklist row: the step's state glyph and its label. */
export function ProgressStepRow(props: { step: ProgressStep; leaving?: boolean }) {
  return (
    <li
      class={["progress-strip__item", {
        "progress-strip__item--done": props.step.state === PROGRESS_STATE.DONE,
        "progress-strip__item--na": props.step.state === PROGRESS_STATE.NA,
        "progress-strip__item--leaving": props.leaving === true,
      }]}
      data-testid="progress-strip-item"
      data-kind="plan"
      data-state={props.step.state}
      data-verification={props.step.verification?.status}
    >
      <span class="progress-strip__glyph" aria-hidden="true">
        {progressStateGlyph(props.step.state)}
      </span>
      <div class="progress-strip__label">
        <ProgressStepLabel label={props.step.label} />
        <Show when={props.step.verification}>{(verification) => {
          const tip = () =>
            [
              verification().subject,
              verification().version,
              verification().reason,
              verification().receipt_id,
            ]
              .filter(Boolean)
              .join(" · ") || undefined;
          return (
            <span
              class="progress-strip__verification"
              data-testid="progress-step-verification"
              data-verification-status={verification().status}
              aria-label={`Verification: ${verification().status}`}
              data-tip={tip()}
            >
              {verificationStatusLabel(verification().status)}
            </span>
          );
        }}</Show>
      </div>
    </li>
  );
}
