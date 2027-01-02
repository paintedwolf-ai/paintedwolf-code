import { For, Show, createEffect } from "solid-js";
import type {
  CompletionReportVerificationAttempt,
  CompletionReportVerificationSummary,
} from "../../api/types.ts";
import {
  VERIFICATION_EXECUTION_STATE,
  VERIFICATION_OBSERVED_VERDICT,
} from "../../api/vocab.generated.ts";
import { revealChicklet } from "../../chat/transcript/presentation/transcript-reveal.ts";
import type { TranscriptRevealTarget } from "../../chat/transcript/presentation/transcript-reveal-target.ts";
import { useNoticesOptional } from "../../notices/notice-reporter.tsx";

type Props = {
  summary: CompletionReportVerificationSummary;
  sessionId?: string | null;
  revealSessionId?: string;
};

function checkResultLabel(attempt: CompletionReportVerificationAttempt): string {
  if (attempt.execution_state === VERIFICATION_EXECUTION_STATE.UNSTARTED) return "Blocked";
  if (attempt.execution_state === VERIFICATION_EXECUTION_STATE.RUNNING) return "Running";
  switch (attempt.observed_verdict) {
    case VERIFICATION_OBSERVED_VERDICT.PASSED:
      return "Passed";
    case VERIFICATION_OBSERVED_VERDICT.FAILED:
      return "Failed";
    case VERIFICATION_OBSERVED_VERDICT.SKIPPED:
      return "Skipped";
    case VERIFICATION_OBSERVED_VERDICT.UNVERIFIABLE:
      return "Unverifiable";
    default:
      return "Unknown";
  }
}

function checkResultTone(attempt: CompletionReportVerificationAttempt): string {
  if (attempt.execution_state === VERIFICATION_EXECUTION_STATE.UNSTARTED) return "blocked";
  if (attempt.execution_state === VERIFICATION_EXECUTION_STATE.RUNNING) return "running";
  return attempt.observed_verdict ?? "unknown";
}

function CheckLine(props: {
  attempt: CompletionReportVerificationAttempt;
  sessionId?: string | null;
  revealSessionId?: string;
}) {
  const notices = useNoticesOptional();
  const attempt = () => props.attempt;
  const activeRevealSessionId = () => (props.revealSessionId ?? props.sessionId)?.trim() || "";
  let revealEpoch = 0;
  createEffect(activeRevealSessionId, () => {
    revealEpoch++;
  });

  const revealTarget = (): TranscriptRevealTarget | undefined => {
    const sessionId = activeRevealSessionId();
    const toolCallId = attempt().tool_call_id?.trim();
    if (!sessionId || !toolCallId) return undefined;
    return {
      sessionId,
      anchor: {
        chicklet: "tool",
        anchorId: toolCallId,
        persistExpansion: true,
      },
    };
  };

  return (
    <li
      class="den-citation-check-row"
      data-testid="citation-check-row"
      data-tone={checkResultTone(attempt())}
    >
      <span
        class="den-citation-check-status"
        data-testid="citation-check-status"
        data-tone={checkResultTone(attempt())}
      >
        {checkResultLabel(attempt())}
      </span>
      <span class="den-citation-check-command">{attempt().display_name}</span>
      <Show when={revealTarget()}>
        {(target) => (
          <button
            type="button"
            class="den-citation-grounding-explore ms-auto"
            data-testid="citation-check-reveal"
            aria-label={`Show ${attempt().display_name} in chat`}
            onClick={(e) => {
              e.stopPropagation();
              const stream = e.currentTarget.closest<HTMLElement>(".den-chat-stream");
              if (!stream) return;
              const reveal = target();
              const displayName = attempt().display_name;
              const seq = ++revealEpoch;
              const isStale = () =>
                seq !== revealEpoch || activeRevealSessionId() !== reveal.sessionId;
              const warnMissing = () => {
                if (isStale()) return;
                notices?.publish({
                  severity: "warning",
                  title: "Could not locate check call",
                  message: `${displayName} is not available in this chat transcript.`,
                });
              };
              void revealChicklet(stream, reveal, {
                isCurrent: () => !isStale(),
              }).then(
                (result) => {
                  if (result === "missing") warnMissing();
                },
                () => {
                  warnMissing();
                },
              );
            }}
          >
            Show in chat
          </button>
        )}
      </Show>
    </li>
  );
}

export function CitationChecksSection(props: Props) {
  const hasContent = () =>
    props.summary.attempts.length > 0 || props.summary.omitted_count > 0;

  return (
    <Show when={hasContent()}>
      <section class="den-citation-checks" data-testid="citation-evidence-checks">
        <h3 class="transcript-pane__subhead">Checks</h3>
        <Show when={props.summary.attempts.length > 0}>
          <ul class="den-citation-checks-list">
            <For each={props.summary.attempts}>
              {(attempt) => (
                <CheckLine
                  attempt={attempt}
                  sessionId={props.sessionId}
                  revealSessionId={props.revealSessionId}
                />
              )}
            </For>
          </ul>
        </Show>
        <Show when={props.summary.omitted_count > 0}>
          <p class="den-citation-checks-omitted" data-testid="citation-checks-omitted">
            {props.summary.omitted_count} additional{" "}
            {props.summary.omitted_count === 1 ? "check" : "checks"} not shown.
          </p>
        </Show>
      </section>
    </Show>
  );
}
