import { archives, DatabaseArchiveActions } from "./DatabaseArchiveActions.tsx";
import { createEffect, createSignal, For, onCleanup, Show } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type { DatabaseGap, DatabasePlan, DatabaseReviewAction, DatabaseReviewResult, SessionDatabase } from "../../api/types.ts";
import { DATABASE_GAP_SCOPE, DATABASE_REVIEW_ACTION, DATABASE_REVIEW_OPERATION } from "../../api/vocab.generated.ts";
import { ApprovalFileChanges } from "../checkpoint/ApprovalFileChanges.tsx";
import { revealApprovalOrigin } from "../../chat/checkpoint/approval-reveal.ts";
import { formatBytes } from "../../format/format-bytes.ts";
import { Scrollport } from "../primitives/Scrollport.tsx";
import { DenButton } from "../primitives/DenButton.tsx";
import { databaseFailureCopy, databaseMayHaveSaved } from "./database-failure-copy.ts";
import { databaseGapCopy } from "./database-gap-copy.ts";
import {
  databaseReviewCopy, databaseReviewNextStep, databaseReviewOperationCopy, databaseWriteEffectCopy, incompleteInputsFact,
} from "./database-review-copy.ts";
import { copies, InvestigationActions } from "./InvestigationActions.tsx";
import { requestKey } from "./pending-requests.ts";
import { ReadOnlyRequestStatus } from "./ReadOnlyRequestStatus.tsx";

type Props = {
  client: LycaonClient;
  projectId: string;
  sessionId: string;
  revision: string;
  review: boolean;
};

const unavailable = "Database unavailable or changed. Refresh before continuing.";

export function SessionDatabasesPanel(props: Props) {
  const [open, setOpen] = createSignal(false);
  const [entries, setEntries] = createSignal<SessionDatabase[]>([]);
  const [gaps, setGaps] = createSignal<DatabaseGap[]>([]);
  const [selection, setSelection] = createSignal<DatabaseReviewResult>();
  const [error, setError] = createSignal("");
  const [busy, setBusy] = createSignal(false);
  const [status, setStatus] = createSignal("");
  const scope = () => JSON.stringify([props.projectId, props.sessionId, props.revision, props.review]);
  let loaded = "";
  let client: LycaonClient | undefined;
  let sequence = 0;
  onCleanup(() => { sequence++; });

  function reset() {
    loaded = "";
    client = undefined;
    setEntries([]);
    setGaps([]);
    setSelection(undefined);
    setError("");
    setBusy(false);
    return ++sequence;
  }

  const current = () => ({
    owner: scope(), recipient: props.client, session: props.sessionId, visible: open(),
  });

  async function refresh({ owner, recipient, session, visible } = current()) {
    const ticket = reset();
    if (!visible) return;
    setBusy(true);
    try {
      const result = await recipient.listSessionDatabases(session);
      if (ticket !== sequence || scope() !== owner || props.client !== recipient) return;
      client = recipient;
      loaded = owner;
      setEntries(result.entries);
      setGaps(result.coverage.gaps);
    } catch (cause) {
      if (ticket === sequence) setError(databaseFailureCopy(cause, unavailable));
    } finally {
      if (ticket === sequence) setBusy(false);
    }
  }

  createEffect(current, (target) => {
    setStatus("");
    void refresh(target);
  });

  const keyOf = (row: SessionDatabase) => requestKey(props.client, props.projectId, props.sessionId, row.root_id);

  /** Reads the list again. What has ended was seen above it, and goes. */
  function refreshSeen() {
    for (const row of entries()) {
      const key = keyOf(row);
      if (key) for (const requests of [archives, copies]) requests.forgetEnded(key);
    }
    void refresh();
  }

  async function decide(row: SessionDatabase, plan: DatabasePlan, action: DatabaseReviewAction) {
    if (loaded !== scope() || client !== props.client || !entries().includes(row) || !row.plans.includes(plan) || busy() || !plan.allowed_actions.includes(action)) return;
    if (action === DATABASE_REVIEW_ACTION.APPLY && selection()?.plan.digest !== plan.digest) return;
    setStatus("");
    const ticket = ++sequence;
    setBusy(true);
    setSelection(undefined);
    setError("");
    try {
      const result = await props.client.reviewSessionDatabase(props.sessionId, {
        root_id: row.root_id, proposal_id: plan.proposal_id, digest: plan.digest, action,
      });
      if (ticket !== sequence || loaded !== scope() || client !== props.client) return;
      const same = result.plan.proposal_id === plan.proposal_id && result.plan.digest === plan.digest;
      if (action === DATABASE_REVIEW_ACTION.INSPECT && (!same || result.plan.allowed_actions.includes(DATABASE_REVIEW_ACTION.APPLY))) {
        if (!same || result.changes.length !== plan.files || !plan.files) {
          setError(unavailable);
          return;
        }
        setSelection(result);
      } else {
        setStatus(databaseReviewCopy(result.plan));
        await refresh();
      }
    } catch (cause) {
      if (ticket !== sequence) return;
      const failure = databaseFailureCopy(cause, unavailable, databaseReviewNextStep(plan));
      if (databaseMayHaveSaved(cause)) {
        // The row shows how far the proposal came, beside what the host said.
        const read = refresh();
        const reading = sequence;
        await read;
        if (reading !== sequence) return;
      }
      setError(failure);
    } finally {
      if (ticket === sequence) setBusy(false);
    }
  }

  return (
    <section aria-label="Databases" class="min-w-0 overflow-auto px-2 text-sm">
      <DenButton compact variant="ghost" aria-expanded={open()} onClick={() => setOpen(!open())}>
        {props.review ? "Database reviews" : "Databases"}
      </DenButton>
      <Show when={open()}>
        <DenButton compact variant="ghost" disabled={busy()} onClick={refreshSeen}>Refresh</DenButton>
        <p role="status">{status()}</p>
        <Show when={error()}><p role="alert">{error()}</p></Show>
        <Show when={!busy() && !error() && !entries().length && !gaps().length}><p>No available databases</p></Show>
        <For each={gaps()}>{(gap) => (
          <p>
            <strong>{gap.name}</strong> · {gap.label} · {gap.scope === DATABASE_GAP_SCOPE.PLANS ? "Reviews not shown." : "Not shown."}
            {" "}{databaseGapCopy[gap.reason]}
          </p>
        )}</For>
        <For each={entries()}>{(row) => (
          <section class="mb-2 wrap-break-word">
            <strong>{row.name}</strong> · {row.label}
            <p>Generation {row.generation}{incompleteInputsFact(row.partial)}{row.bytes ? ` · ${formatBytes(row.bytes)}` : ""}{row.read_only ? " · Read only" : ""}</p>
            <Show when={row.last_commit}><p>Last saved {new Date(row.last_commit).toLocaleString()}</p></Show>
            <Show when={!props.review && keyOf(row)} keyed>{(key) => <Show when={!row.read_only} fallback={
              <ReadOnlyRequestStatus requestKey={key} client={props.client} />
            }>
              <DatabaseArchiveActions requestKey={key} client={props.client} sessionId={props.sessionId} row={row} />
              <InvestigationActions requestKey={key} client={props.client} sessionId={props.sessionId} rootId={row.root_id}
                name={row.name} generation={row.generation} />
            </Show>}</Show>
            <For each={row.plans}>{(plan) => {
              const offers = (action: DatabaseReviewAction) => plan.allowed_actions.includes(action);
              return (
                <div>
                  <Show when={plan.operation === DATABASE_REVIEW_OPERATION.SQL} fallback={
                    <p>
                      {databaseReviewOperationCopy[plan.operation]} · {plan.files} {plan.files === 1 ? "file" : "files"} · {databaseReviewCopy(plan)}
                    </p>
                  }>
                    <p>Generation {plan.generation} · Bound parameters {plan.parameter_count}</p>
                    <For each={plan.impacts}>{(impact) => (
                      <p><bdi>{impact.table}</bdi> · {databaseWriteEffectCopy[impact.effect]} · Existing rows {impact.existing_rows}</p>
                    )}</For>
                    <Show when={plan.statement}>{(sql) => (
                      <Scrollport
                        class="max-h-[min(12rem,30vh)] min-h-0"
                        contentAs="pre"
                        contentClass="whitespace-pre-wrap text-xs [overflow-wrap:anywhere]"
                        viewport={{ tabindex: 0, role: "region", "aria-label": "SQL statement" }}
                      >{sql()}</Scrollport>
                    )}</Show>
                    <Show when={plan.tool_call_id}>{(toolCallId) => (
                      <DenButton
                        variant="ghost"
                        compact
                        onClick={() => revealApprovalOrigin({
                          toolCallId: toolCallId(),
                          sessionId: plan.session_id || props.sessionId,
                        })}
                      >
                        Show command
                      </DenButton>
                    )}</Show>
                  </Show>
                  <Show when={offers("authorize")}>
                    <DenButton variant="primary" compact disabled={busy()} onClick={() => void decide(row, plan, "authorize")}>
                      Authorize one retry
                    </DenButton>
                  </Show>
                  <Show when={offers("decline")}>
                    <DenButton variant="ghost" compact disabled={busy()} onClick={() => void decide(row, plan, "decline")}>
                      Decline
                    </DenButton>
                  </Show>
                  <Show when={offers("reconcile")}>
                    <DenButton variant="ghost" compact disabled={busy()} onClick={() => void decide(row, plan, "reconcile")}>
                      Check file history
                    </DenButton>
                  </Show>
                  <Show when={offers("inspect")}>
                    <Show when={selection()?.plan.digest === plan.digest} fallback={
                      <DenButton variant="ghost" compact disabled={busy()} onClick={() => void decide(row, plan, "inspect")}>
                        Review source changes
                      </DenButton>
                    }>
                      <ApprovalFileChanges projectId={props.projectId} checkpointId={plan.digest} changes={selection()?.changes} />
                      <DenButton variant="primary" compact disabled={busy()} onClick={() => void decide(row, plan, "apply")}>
                        Apply source changes
                      </DenButton>
                    </Show>
                  </Show>
                  <Show when={offers("cancel")}>
                    <DenButton variant="ghost" compact disabled={busy()} onClick={() => void decide(row, plan, "cancel")}>
                      Cancel
                    </DenButton>
                  </Show>
                </div>
              );
            }}</For>
          </section>
        )}</For>
      </Show>
    </section>
  );
}
