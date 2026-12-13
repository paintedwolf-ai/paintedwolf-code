import { For, Show, createMemo } from "solid-js";
import type {
  CompletionReportRequestedCheck,
  CompletionReportVerificationAttempt,
  CompletionReportVerificationSummary,
} from "../../api/types.ts";
import { exploreDslField } from "../../search/search-query-model.ts";

type Props = {
  summary: CompletionReportVerificationSummary;
  sessionId?: string | null;
  onExplore?: (query: string) => void;
};

type PartitionedAttempts = {
  primaryExecuted?: CompletionReportVerificationAttempt;
  blockedOrRunning: CompletionReportVerificationAttempt[];
  related: CompletionReportVerificationAttempt[];
};

function decisionLabel(decision: CompletionReportRequestedCheck["decision"]): string {
  switch (decision) {
    case "verified":
      return "Verified";
    case "failed":
      return "Failed";
    case "skipped":
      return "Skipped";
    default:
      return "Unverified";
  }
}

function attemptStatusLabel(attempt: CompletionReportVerificationAttempt): string {
  if (attempt.execution_state === "unstarted") return "Blocked";
  if (attempt.execution_state === "running") return "Running";
  switch (attempt.observed_verdict) {
    case "passed":
      return "Passed";
    case "failed":
      return "Failed";
    case "skipped":
      return "Skipped";
    case "unverifiable":
      return "Unverifiable";
    default:
      return "Unknown";
  }
}

function attemptStatusTone(attempt: CompletionReportVerificationAttempt): string {
  if (attempt.execution_state === "unstarted") return "blocked";
  if (attempt.execution_state === "running") return "running";
  return attempt.observed_verdict ?? "unknown";
}

function dispositionLabel(attempt: CompletionReportVerificationAttempt): string | undefined {
  switch (attempt.run_disposition) {
    case "related":
      return "Scoped";
    case "configured_project_check":
      return "Project check";
    case "observation":
      return "Observation";
    default:
      return undefined;
  }
}

function formatStaleReason(reason: string): string {
  return reason.trim().replaceAll("_", " ");
}

/** Quote a literal detail_ref for exact FTS phrase matching in Search. */
function quoteSearchPhrase(value: string): string {
  return `"${value.replace(/(["\\])/g, "\\$1")}"`;
}

/**
 * Resolve only host-supplied detail_ref values into Search DSL queries that
 * match the real indexed columns:
 * - artifact:<id> -> kind:artifact ref:<id> (ProjectArtifact stores id in source_ref)
 * - output:... / tool-output/... / receipt:... -> kind:tool "<detail_ref>"
 *   (ProjectToolMessage indexes tool result payloads containing detail_ref in FTS snippet)
 */
export function resolveVerificationDetailQuery(
  detailRef?: string,
  sessionId?: string | null,
): string | undefined {
  const ref = detailRef?.trim();
  if (!ref || /[\s]/.test(ref)) return undefined;
  const sessionToken = sessionId?.trim()
    ? exploreDslField("session", sessionId.trim())
    : "";
  const prefix = sessionToken ? `${sessionToken} ` : "";
  if (ref.startsWith("artifact:")) {
    const id = ref.slice("artifact:".length);
    return id ? `${prefix}${exploreDslField("kind", "artifact")} ${exploreDslField("ref", id)}` : undefined;
  }
  if (ref.startsWith("tool-output/")) {
    const rest = ref.slice("tool-output/".length);
    return rest ? `${prefix}${exploreDslField("kind", "tool")} ${quoteSearchPhrase(ref)}` : undefined;
  }
  if (ref.startsWith("output:") || ref.startsWith("receipt:")) {
    const rest = ref.slice(ref.indexOf(":") + 1);
    return rest ? `${prefix}${exploreDslField("kind", "tool")} ${quoteSearchPhrase(ref)}` : undefined;
  }
  return undefined;
}

function isAuthorizedPrimaryAttempt(
  attempt: CompletionReportVerificationAttempt,
  requested: CompletionReportRequestedCheck,
): boolean {
  if (
    attempt.objective_id !== requested.objective_id ||
    attempt.run_disposition !== "exact" ||
    attempt.execution_state !== "executed" ||
    attempt.source_match !== "current" ||
    attempt.prior_user_intent === true
  ) {
    return false;
  }
  const requestedReceiptId =
    "receipt_id" in requested && typeof requested.receipt_id === "string"
      ? requested.receipt_id.trim()
      : "";
  if (requestedReceiptId && attempt.check_ref.trim() !== requestedReceiptId) {
    return false;
  }
  const requestedVersion = requested.version?.trim();
  if (requestedVersion && attempt.observed_version?.trim() !== requestedVersion) {
    return false;
  }
  return true;
}

function partitionAttempts(
  summary: CompletionReportVerificationSummary,
): PartitionedAttempts {
  const requested = summary.requested_check;
  const primaryIndex = requested
    ? summary.attempts.findIndex((a) => isAuthorizedPrimaryAttempt(a, requested))
    : -1;

  const primaryExecuted =
    primaryIndex >= 0 ? summary.attempts[primaryIndex] : undefined;
  const blockedOrRunning: CompletionReportVerificationAttempt[] = [];
  const related: CompletionReportVerificationAttempt[] = [];

  summary.attempts.forEach((attempt, idx) => {
    if (idx === primaryIndex) return;
    if (
      attempt.execution_state === "unstarted" ||
      attempt.execution_state === "running"
    ) {
      blockedOrRunning.push(attempt);
    } else {
      related.push(attempt);
    }
  });

  return { primaryExecuted, blockedOrRunning, related };
}

function attemptDetailChips(
  attempt: CompletionReportVerificationAttempt,
  requested?: CompletionReportRequestedCheck,
): string[] {
  const chips: string[] = [];
  const isUnstarted = attempt.execution_state === "unstarted";
  const isRunning = attempt.execution_state === "running";

  if (isUnstarted && attempt.refusal_code?.trim()) {
    chips.push(`Refusal: ${attempt.refusal_code.trim()}`);
  }

  if (!isUnstarted && !isRunning && attempt.exit_code !== undefined) {
    chips.push(`Exit ${attempt.exit_code}`);
  }

  if (!isUnstarted && !isRunning && attempt.assertion_satisfied !== undefined) {
    chips.push(
      attempt.assertion_satisfied
        ? "Assertion satisfied"
        : "Assertion not satisfied",
    );
  }

  if (attempt.source_match === "different_source") {
    const reason = attempt.stale_reason?.trim();
    chips.push(
      reason
        ? `Different source (${formatStaleReason(reason)})`
        : "Different source",
    );
  } else if (attempt.source_match === "unknown") {
    const reason = attempt.stale_reason?.trim();
    chips.push(
      reason
        ? `Source unknown (${formatStaleReason(reason)})`
        : "Source unknown",
    );
  }

  if (attempt.prior_user_intent) {
    chips.push("Prior request");
  }

  const distinctObjective =
    Boolean(attempt.objective_id) &&
    attempt.objective_id !== requested?.objective_id;

  if (distinctObjective) {
    if (attempt.subject?.trim() && attempt.subject.trim() !== attempt.display_name.trim()) {
      chips.push(attempt.subject.trim());
    }
    if (attempt.objective_decision) {
      chips.push(`Objective: ${attempt.objective_decision}`);
    }
  }

  if (attempt.observed_version?.trim()) {
    const version = attempt.observed_version.trim();
    if (distinctObjective || version !== requested?.version?.trim()) {
      chips.push(`Version ${version}`);
    }
  }

  return chips;
}

function AttemptRow(props: {
  attempt: CompletionReportVerificationAttempt;
  requested?: CompletionReportRequestedCheck;
  primary?: boolean;
  sessionId?: string | null;
  onExplore?: (query: string) => void;
}) {
  const attempt = () => props.attempt;
  const tone = () => attemptStatusTone(attempt());
  const statusLabel = () => attemptStatusLabel(attempt());
  const disposition = () => dispositionLabel(attempt());
  const chips = createMemo(() => attemptDetailChips(attempt(), props.requested));
  const detailQuery = () =>
    resolveVerificationDetailQuery(attempt().detail_ref, props.sessionId);

  return (
    <li
      class="den-verification-attempt"
      data-testid={props.primary ? "verification-primary-attempt" : "verification-attempt"}
      data-execution-state={attempt().execution_state}
      data-verdict={
        attempt().execution_state === "unstarted" ||
        attempt().execution_state === "running"
          ? undefined
          : attempt().observed_verdict ?? undefined
      }
      data-disposition={attempt().run_disposition}
      data-source-match={attempt().source_match}
      data-objective-id={attempt().objective_id || undefined}
    >
      <div class="den-verification-attempt-head">
        <span
          class="den-verification-badge"
          data-testid="verification-attempt-status"
          data-tone={tone()}
        >
          {statusLabel()}
        </span>
        <span class="den-verification-attempt-name">{attempt().display_name}</span>
        <Show when={disposition()}>
          {(label) => (
            <span class="den-verification-tag">{label()}</span>
          )}
        </Show>
        <Show when={props.onExplore && detailQuery()}>
          {(query) => (
            <div class="den-verification-attempt-actions">
              <button
                type="button"
                class="den-verification-action"
                data-testid="verification-attempt-detail"
                aria-label={`Open detail for ${attempt().display_name}`}
                onClick={() => props.onExplore?.(query())}
              >
                Open detail
              </button>
            </div>
          )}
        </Show>
      </div>
      <Show when={chips().length > 0}>
        <div class="den-verification-meta" data-testid="verification-attempt-meta">
          <For each={chips()}>
            {(chip) => <span class="den-verification-meta-item">{chip}</span>}
          </For>
        </div>
      </Show>
    </li>
  );
}

export function VerificationSummaryBlock(props: Props) {
  const summary = () => props.summary;
  const requested = () => summary().requested_check;
  const hasContent = () =>
    Boolean(requested()) ||
    summary().attempts.length > 0 ||
    summary().omitted_count > 0;

  const partitioned = createMemo(() => partitionAttempts(summary()));
  const heading = () => (requested() ? "Verification" : "Checks run");

  const requestedDetails = createMemo(() => {
    const req = requested();
    if (!req) return [];
    const parts: string[] = [];
    if (req.version?.trim()) parts.push(`Version ${req.version.trim()}`);
    if (req.assertion?.trim()) parts.push(req.assertion.trim());
    if (req.selector?.trim()) parts.push(req.selector.trim());
    if (req.expected?.trim()) parts.push(`Expected: ${req.expected.trim()}`);
    if (req.reason?.trim()) parts.push(req.reason.trim());
    return parts;
  });

  return (
    <Show when={hasContent()}>
      <section
        class="den-verification-summary"
        data-testid="verification-summary"
        data-decision={requested()?.decision ?? undefined}
        aria-label={heading()}
      >
        <div class="den-verification-header">
          <h4 class="den-verification-heading" data-testid="verification-summary-heading">
            {heading()}
          </h4>
          <Show when={requested()}>
            {(req) => (
              <span
                class="den-verification-badge"
                data-testid="verification-summary-decision"
                data-tone={req().decision}
              >
                {decisionLabel(req().decision)}
              </span>
            )}
          </Show>
        </div>

        <Show when={requested()} keyed>
          {(req) => (
            <div class="den-verification-requested" data-testid="verification-requested-check">
              <div class="den-verification-requested-subject">{req.subject}</div>
              <Show when={requestedDetails().length > 0}>
                <div class="den-verification-meta">
                  <For each={requestedDetails()}>
                    {(item) => <span class="den-verification-meta-item">{item}</span>}
                  </For>
                </div>
              </Show>
              <Show when={partitioned().primaryExecuted} keyed>
                {(primary) => (
                  <ul class="den-verification-list">
                    <AttemptRow
                      attempt={primary}
                      requested={req}
                      primary
                      sessionId={props.sessionId}
                      onExplore={props.onExplore}
                    />
                  </ul>
                )}
              </Show>
            </div>
          )}
        </Show>

        <Show when={partitioned().blockedOrRunning.length > 0}>
          <div class="den-verification-group" data-testid="verification-blocked-or-running">
            <div class="den-verification-subheading">Blocked or running</div>
            <ul class="den-verification-list">
              <For each={partitioned().blockedOrRunning}>
                {(attempt) => (
                  <AttemptRow
                    attempt={attempt}
                    requested={requested()}
                    sessionId={props.sessionId}
                    onExplore={props.onExplore}
                  />
                )}
              </For>
            </ul>
          </div>
        </Show>

        <Show when={partitioned().related.length > 0}>
          <div class="den-verification-group" data-testid="verification-related-checks">
            <Show when={requested()}>
              <div class="den-verification-subheading">Related checks</div>
            </Show>
            <ul class="den-verification-list">
              <For each={partitioned().related}>
                {(attempt) => (
                  <AttemptRow
                    attempt={attempt}
                    requested={requested()}
                    sessionId={props.sessionId}
                    onExplore={props.onExplore}
                  />
                )}
              </For>
            </ul>
          </div>
        </Show>

        <Show when={summary().omitted_count > 0}>
          <p class="den-verification-omitted" data-testid="verification-omitted-count">
            {summary().omitted_count} additional{" "}
            {summary().omitted_count === 1 ? "check" : "checks"} not shown.
          </p>
        </Show>
      </section>
    </Show>
  );
}
