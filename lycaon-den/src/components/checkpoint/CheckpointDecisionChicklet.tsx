import { Show, createEffect, createMemo, createSignal } from "solid-js";
import type { CheckpointDecisionMeta, CheckpointStatus } from "../../api/types.ts";
import type { LycaonClient } from "../../api/client.ts";
import { restoresVersion } from "../../chat/checkpoint/approval-display.ts";
import { reviewPendingApproval } from "../../chat/checkpoint/approval-review.ts";
import {
  TranscriptDisclosurePanel,
  TranscriptDisclosureShell,
  TranscriptDisclosureSummary,
  TranscriptDisclosureToggle,
  useTranscriptDisclosure,
} from "../../chat/transcript/presentation/transcript-disclosure.tsx";
import { transcriptDisclosureKey } from "../../chat/transcript/presentation/transcript-disclosure-key.ts";
import { useTranscriptEntry } from "../../chat/transcript/presentation/transcript-entry.ts";
import { bindFindRevealHost } from "../../find/use-findable-view.ts";
import { APPROVALS_COPY } from "../../settings/security/approvals-copy.ts";
import {
  approvalGrantsError,
  hasGrant,
  hasQuiet,
  isApprovalGrantsCacheLoaded,
  loadApprovalGrantsCache,
  revokeGrantsOptimistic,
} from "../../settings/security/approval-grants-cache.ts";
import { DecisionRow, decisionRowLabel, type DecisionTone } from "../transcript/DecisionRow.tsx";
import { ApprovalContentLink } from "./ApprovalContentLink.tsx";
import { CHECKPOINT_KIND, CHECKPOINT_STATUS } from "../../api/vocab.generated.ts";

type Props = {
  meta: CheckpointDecisionMeta;
  sessionId?: string | null;
  projectId?: string;
  entryKey?: string;
  chrome?: "card" | "section" | "row";
  toolCallId?: string;
  onShowActivity?: (toolCallId: string) => void;
  client?: LycaonClient | null;
  onError?: (err: unknown) => void;
};

export function checkpointDecisionLabel(meta: CheckpointDecisionMeta): string {
  const table = APPROVALS_COPY.card.decision;
  const byKind = meta.kind === CHECKPOINT_KIND.CONTENT_APPLY && restoresVersion(meta.tool)
    ? table.version_restore
    : table[meta.kind as keyof typeof table];
  if (byKind && typeof byKind === "object" && meta.status in byKind) {
    return (byKind as Record<string, string>)[meta.status] ?? meta.status;
  }
  return table.fallback[meta.status] ?? meta.status;
}

function grantLine(meta: CheckpointDecisionMeta): string | undefined {
  const title = meta.grant_title?.trim();
  const scope = meta.grant_scope?.trim();
  if (!title) return undefined;
  return scope ? `${title} · ${scope}` : title;
}

function decisionAriaLabel(meta: CheckpointDecisionMeta): string {
  const tool = meta.tool?.trim();
  const subject = meta.subject?.trim();
  const causing = meta.causing_command?.trim();
  const location = meta.location?.trim();
  const guidance = meta.guidance?.trim();
  return decisionRowLabel(checkpointDecisionLabel(meta), [
    tool,
    subject && subject !== tool ? subject : undefined,
    location,
    causing ? `${APPROVALS_COPY.card.causedByLabel} ${causing}` : undefined,
    guidance ? `${APPROVALS_COPY.card.rejectGuidance.directionLabel}: ${guidance}` : undefined,
    grantLine(meta),
  ]);
}

const DECISION_TONE_BY_STATUS: Record<CheckpointStatus, DecisionTone> = {
  [CHECKPOINT_STATUS.APPROVED]: "approved",
  [CHECKPOINT_STATUS.REJECTED]: "rejected",
  [CHECKPOINT_STATUS.PENDING]: "pending",
  [CHECKPOINT_STATUS.EXPIRED]: "neutral",
  [CHECKPOINT_STATUS.CANCELED]: "neutral",
};

function decisionTone(status: CheckpointStatus): DecisionTone {
  return DECISION_TONE_BY_STATUS[status];
}

function DecisionChrome(props: {
  meta: CheckpointDecisionMeta;
  tool?: string;
  subject?: string;
  location?: string;
  causing?: string;
  grant?: string;
  truncateSubject?: boolean;
}) {
  return (
    <DecisionRow
      tone={decisionTone(props.meta.status)}
      label={checkpointDecisionLabel(props.meta)}
      details={[
        { text: props.tool ?? "", testId: "checkpoint-decision-tool" },
        { text: props.subject ?? "", emphasis: "subject", truncate: props.truncateSubject, testId: "checkpoint-decision-subject" },
        { text: props.location ?? "", truncate: props.truncateSubject, testId: "checkpoint-decision-location" },
        {
          text: props.causing ? `${APPROVALS_COPY.card.causedByLabel} ${props.causing}` : "",
          truncate: props.truncateSubject,
          testId: "checkpoint-decision-causing",
        },
        { text: props.grant ?? "", emphasis: "grant", truncate: props.truncateSubject, testId: "checkpoint-decision-grant" },
      ]}
    />
  );
}

function RevokeButton(props: {
  grantIds: string[];
  client: LycaonClient;
  onError?: (err: unknown) => void;
}) {
  const [revoking, setRevoking] = createSignal(false);
  const revoke = async (event: MouseEvent) => {
    event.preventDefault();
    event.stopPropagation();
    if (revoking()) return;
    setRevoking(true);
    try {
      const res = await props.client.revokeApprovalGrants({ ids: props.grantIds });
      const revoked = res.results.filter((result) => result.revoked).map((result) => result.id);
      revokeGrantsOptimistic(revoked);
      const failed = res.results.find((result) => !result.revoked);
      if (failed) throw new Error(failed.message || failed.code || "revoke failed");
    } catch (err) {
      props.onError?.(err);
    } finally {
      setRevoking(false);
    }
  };
  return (
    <button
      type="button"
      class="den-checkpoint-decision-chicklet__revoke"
      data-testid="checkpoint-decision-revoke"
      data-disclosure-action=""
      disabled={revoking()}
      onClick={(e) => void revoke(e)}
    >
      {APPROVALS_COPY.revokeButton}
    </button>
  );
}

export function CheckpointDecisionChicklet(props: Props) {
  const chrome = () => props.chrome ?? "card";
  const embedded = () => chrome() !== "card";
  // A pending row inside a group shares its line with the review button.
  const restingRequestOnly = () => embedded() && props.meta.status === CHECKPOINT_STATUS.PENDING;
  const entryOpts = () =>
    props.entryKey
      ? { sessionId: props.sessionId ?? undefined, entryKey: props.entryKey, skipFade: embedded() }
      : undefined;
  const { bindTranscriptEntry } = useTranscriptEntry(entryOpts);
  const disclosure = useTranscriptDisclosure(() =>
    props.entryKey ? transcriptDisclosureKey.checkpoint(props.entryKey) : undefined,
  );
  const [hostEl, setHostEl] = createSignal<HTMLElement | null>(null);

  const status = (): CheckpointStatus => props.meta.status;
  const tool = () => props.meta.tool?.trim() || undefined;
  const subject = () => {
    const s = props.meta.subject?.trim();
    if (!s) return undefined;
    const t = tool();
    return t && s === t ? undefined : s;
  };
  const causing = () => props.meta.causing_command?.trim() || undefined;
  const location = () => props.meta.location?.trim() || undefined;
  const guidance = () => props.meta.guidance?.trim() || undefined;
  const grant = () => grantLine(props.meta);
  const toolCallId = () => props.toolCallId?.trim() || undefined;
  const grantIds = () => (props.meta.grant_ids ?? []).map((id) => id.trim()).filter(Boolean);

  bindFindRevealHost({
    id: () => `checkpoint-reveal:${props.entryKey ?? props.meta.checkpoint_id}`,
    hostEl,
    isCollapsed: () => !disclosure.open(),
    revealForFind: disclosure.revealTemporarily,
    collapsedCorpus: () => (hostEl()?.closest("[hidden]") ? "" : [
      checkpointDecisionLabel(props.meta), tool(), subject(), location(), causing(), grant(), guidance(),
    ].filter(Boolean).join("\n")),
    collapsedCorpusAnchor: hostEl,
  });

  createEffect(
    () => {
      const client = props.client;
      if (!client || grantIds().length === 0 || isApprovalGrantsCacheLoaded() || approvalGrantsError()) return;
      return { client };
    },
    (request) => {
      if (request) void loadApprovalGrantsCache(request.client).catch(() => undefined);
    },
  );

  const revokeCtx = createMemo(() => {
    const ids = grantIds();
    const client = props.client;
    if (ids.length === 0 || !client || !isApprovalGrantsCacheLoaded()) return undefined;
    if (!ids.some((id) => hasGrant(id) || hasQuiet(id))) return undefined;
    return { grantIds: ids, client };
  });
  const expandable = () =>
    status() === CHECKPOINT_STATUS.PENDING ||
    Boolean(subject() || location() || causing() || guidance() || grant() || (toolCallId() && props.onShowActivity));
  const statusClass = () => ({
    "den-checkpoint-decision-chicklet--approved": status() === CHECKPOINT_STATUS.APPROVED,
    "den-checkpoint-decision-chicklet--rejected": status() === CHECKPOINT_STATUS.REJECTED,
    "den-checkpoint-decision-chicklet--expired": status() === CHECKPOINT_STATUS.EXPIRED,
    "den-checkpoint-decision-chicklet--pending": status() === CHECKPOINT_STATUS.PENDING,
    "den-checkpoint-decision-chicklet--section": chrome() === "section",
    "den-checkpoint-decision-chicklet--row": chrome() === "row",
  });

  const triggerReview = () => {
    if (props.sessionId) {
      reviewPendingApproval({
        sessionId: props.sessionId,
        checkpointId: props.meta.checkpoint_id,
      });
    }
  };

  return (
    <Show
      when={expandable()}
      fallback={
        <div
          ref={bindTranscriptEntry}
          class={[embedded() ? "den-checkpoint-decision-chicklet" : "den-transcript-card den-checkpoint-decision-chicklet", statusClass()]}
          data-testid="checkpoint-decision-chicklet"
          data-chrome={chrome()}
          data-status={status()}
          data-kind={props.meta.kind}
          data-checkpoint-id={props.meta.checkpoint_id}
          data-approval-tool-call-id={toolCallId()}
          role="status"
          aria-label={decisionAriaLabel(props.meta)}
        >
          <DecisionChrome meta={props.meta} tool={tool()} />
          <Show when={status() === CHECKPOINT_STATUS.PENDING}>
            <span data-testid="checkpoint-open-marker" data-checkpoint-id={props.meta.checkpoint_id} class="sr-only" />
          </Show>
        </div>
      }
    >
      <TranscriptDisclosureShell
        disclosure={disclosure}
        ref={(el) => {
          bindTranscriptEntry(el);
          setHostEl(el);
        }}
        class={[
          embedded()
            ? "den-checkpoint-decision-chicklet den-checkpoint-decision-chicklet--expandable den-transcript-disclosure-card"
            : "den-checkpoint-decision-chicklet den-checkpoint-decision-chicklet--expandable den-transcript-card den-transcript-disclosure-card",
          statusClass(),
        ]}
        data-testid="checkpoint-decision-chicklet"
        data-chrome={chrome()}
        data-status={status()}
        data-kind={props.meta.kind}
        data-checkpoint-id={props.meta.checkpoint_id}
        data-approval-tool-call-id={toolCallId()}
      >
        <Show when={status() === CHECKPOINT_STATUS.PENDING}>
          <span data-testid="checkpoint-open-marker" data-checkpoint-id={props.meta.checkpoint_id} class="sr-only" />
        </Show>
        <TranscriptDisclosureSummary
          disclosure={disclosure}
          class="den-transcript-disclosure-header den-checkpoint-decision-chicklet__summary"
        >
          <TranscriptDisclosureToggle
            disclosure={disclosure}
            class="den-checkpoint-decision-chicklet__summary-main"
            aria-label={decisionAriaLabel(props.meta)}
          >
            <DecisionChrome
              meta={props.meta}
              tool={embedded() && subject() ? undefined : tool()}
              subject={subject()}
              location={restingRequestOnly() ? undefined : location()}
              causing={restingRequestOnly() ? undefined : causing()}
              grant={restingRequestOnly() ? undefined : embedded() ? props.meta.grant_title?.trim() || undefined : grant()}
              truncateSubject
            />
          </TranscriptDisclosureToggle>
          <Show when={embedded() && status() === CHECKPOINT_STATUS.PENDING && props.sessionId}>
            <button
              type="button"
              class="den-checkpoint-decision-chicklet__review-btn"
              data-testid="checkpoint-decision-review-dock-header"
              data-disclosure-action=""
              onClick={triggerReview}
            >
              Review in composer
            </button>
          </Show>
          <Show when={revokeCtx()} keyed>
            {(ctx) => <RevokeButton grantIds={ctx.grantIds} client={ctx.client} onError={props.onError} />}
          </Show>
          <span
            class={chrome() === "row" ? "den-row-mark" : embedded() ? "den-disclosure-chevron" : "den-tool-chicklet-caret"}
            aria-hidden="true"
          />
        </TranscriptDisclosureSummary>
        <TranscriptDisclosurePanel
          disclosure={disclosure}
          class="den-checkpoint-decision-chicklet__body"
          data-testid="checkpoint-decision-body"
        >
          <div class="den-tool-part-card-section">
            <dl class="den-tool-part-card-facts">
              <div>
                <dt>{status() === CHECKPOINT_STATUS.PENDING ? "Status" : "Decision"}</dt>
                <dd data-testid="checkpoint-decision-body-status">{checkpointDecisionLabel(props.meta)}</dd>
              </div>
              <Show when={tool()}>
                {(t) => (
                  <div>
                    <dt>Tool</dt>
                    <dd data-testid="checkpoint-decision-body-tool"><code>{t()}</code></dd>
                  </div>
                )}
              </Show>
              <Show when={subject()}>
                {(s) => (
                  <div class="den-tool-part-card-facts--wide">
                    <dt>Action</dt>
                    <dd data-testid="checkpoint-decision-body-action"><code>{s()}</code></dd>
                  </div>
                )}
              </Show>
              <Show when={location()}>
                {(loc) => (
                  <div class="den-tool-part-card-facts--wide">
                    <dt>Location</dt>
                    <dd data-testid="checkpoint-decision-body-location"><code>{loc()}</code></dd>
                  </div>
                )}
              </Show>
              <Show when={causing()}>
                {(c) => (
                  <div class="den-tool-part-card-facts--wide">
                    <dt>{APPROVALS_COPY.card.causedByLabel}</dt>
                    <dd data-testid="checkpoint-decision-body-causing"><code>{c()}</code></dd>
                  </div>
                )}
              </Show>
              <Show when={grant()}>
                {(g) => (
                  <div class="den-tool-part-card-facts--wide">
                    <dt>Permission</dt>
                    <dd data-testid="checkpoint-decision-body-grant">{g()}</dd>
                  </div>
                )}
              </Show>
              <Show when={guidance()}>
                {(dir) => (
                  <div class="den-tool-part-card-facts--wide">
                    <dt>{APPROVALS_COPY.card.rejectGuidance.directionLabel}</dt>
                    <dd data-testid="checkpoint-decision-body-guidance">{dir()}</dd>
                  </div>
                )}
              </Show>
            </dl>
          </div>
          <div class="den-checkpoint-decision-chicklet__actions">
            <Show when={status() === CHECKPOINT_STATUS.PENDING && props.sessionId}>
              <button
                type="button"
                class="den-checkpoint-decision-chicklet__review-btn"
                data-testid="checkpoint-decision-review-dock"
                onClick={triggerReview}
              >
                Review in composer
              </button>
            </Show>
            <ApprovalContentLink
              label="Approval details"
              pane="decision"
              identity={{
                checkpointId: props.meta.checkpoint_id,
                sessionId: props.sessionId,
                projectId: props.projectId,
              }}
              text={() =>
                [
                  `Decision: ${checkpointDecisionLabel(props.meta)}`,
                  tool() && `Tool: ${tool()}`,
                  subject() && `Action: ${subject()}`,
                  location() && `Location: ${location()}`,
                  causing() && `${APPROVALS_COPY.card.causedByLabel}: ${causing()}`,
                  grant() && `Permission: ${grant()}`,
                  guidance() && `${APPROVALS_COPY.card.rejectGuidance.directionLabel}: ${guidance()}`,
                ]
                  .filter(Boolean)
                  .join("\n\n")
              }
            />
            <Show when={toolCallId() && props.onShowActivity}>
              <button
                type="button"
                class="den-show-activity-button"
                data-testid="checkpoint-decision-show-activity"
                onClick={() => {
                  const id = toolCallId();
                  if (id) props.onShowActivity?.(id);
                }}
              >
                Show activity
              </button>
            </Show>
          </div>
        </TranscriptDisclosurePanel>
      </TranscriptDisclosureShell>
    </Show>
  );
}
