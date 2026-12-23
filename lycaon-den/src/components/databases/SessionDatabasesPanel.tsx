import { type ArchiveReviews, DatabaseArchiveActions } from "./DatabaseArchiveActions.tsx";
import { createEffect, createSignal, For, onCleanup, Show } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type { DatabaseGap, DatabasePlan, DatabaseReviewResult, SessionDatabase } from "../../api/types.ts";
import { DATABASE_GAP_SCOPE } from "../../api/vocab.generated.ts";
import { ApprovalFileChanges } from "../checkpoint/ApprovalFileChanges.tsx";
import { DenButton } from "../primitives/DenButton.tsx";
import { databaseGapCopy } from "./database-gap-copy.ts";
import { InvestigationActions, type InvestigationReceipts } from "./InvestigationActions.tsx";
import { PendingRequests } from "./pending-requests.ts";

type Props = {
  client: LycaonClient;
  projectId: string;
  sessionId: string;
  revision: string;
  review: boolean;
};

export function SessionDatabasesPanel(props: Props) {
  const pendingInvestigations: InvestigationReceipts = new PendingRequests();
  const pendingArchives: ArchiveReviews = new PendingRequests();
  const [open, setOpen] = createSignal(false);
  const [entries, setEntries] = createSignal<SessionDatabase[]>([]);
  const [gaps, setGaps] = createSignal<DatabaseGap[]>([]);
  const [selection, setSelection] = createSignal<DatabaseReviewResult>();
  const [error, setError] = createSignal(false);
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
    setError(false);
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
    } catch {
      if (ticket === sequence) setError(true);
    } finally {
      if (ticket === sequence) setBusy(false);
    }
  }

  createEffect(current, (target) => {
    setStatus("");
    void refresh(target);
  });

  async function decide(row: SessionDatabase, plan: DatabasePlan, action: "inspect" | "apply" | "cancel" | "reconcile" | "authorize" | "decline") {
    const sql = action === "authorize" || action === "decline";
    if (sql !== (plan.operation === "SQL")) return;
    if (sql && (row.generation !== plan.generation || !plan.impacts.length)) return;
    if (loaded !== scope() || client !== props.client || !entries().includes(row) || !row.plans.includes(plan) || busy() || row.read_only || (sql ? plan.state !== "approval" : action === "reconcile" ? plan.state !== "applying" && plan.state !== "partial" : plan.state !== "ready")) return;
    if (action === "apply" && selection()?.plan.digest !== plan.digest) return;
    setStatus("");
    const ticket = ++sequence;
    setBusy(true);
    setSelection(undefined);
    setError(false);
    try {
      const result = await props.client.reviewSessionDatabase(props.sessionId, {
        root_id: row.root_id, proposal_id: plan.proposal_id, digest: plan.digest, action,
      });
      if (ticket !== sequence || loaded !== scope() || client !== props.client) return;
      if (action === "inspect") {
        if (result.plan.proposal_id !== plan.proposal_id || result.plan.digest !== plan.digest ||
            result.plan.state !== "ready" || result.changes.length !== plan.files || !plan.files) {
          setError(true);
          return;
        }
        setSelection(result);
      } else {
        setStatus(result.plan.state === "partial"
          ? "Some source changes may have applied. Check file history before retrying."
          : result.plan.state === "failed"
            ? "Source changes failed. Review current files before preparing another proposal."
            : result.plan.state);
        await refresh();
      }
    } catch {
      if (ticket === sequence) setError(true);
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
        <DenButton compact variant="ghost" disabled={busy()} onClick={() => void refresh()}>Refresh</DenButton>
        <p role="status">{status()}</p>
        <Show when={error()}><p role="alert">Database unavailable or changed. Refresh before continuing.</p></Show>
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
            <p>Generation {row.generation} · {row.bytes.toLocaleString()} bytes{row.read_only ? " · Read only" : ""}</p>
            <Show when={row.last_commit}><p>Last saved {new Date(row.last_commit).toLocaleString()}</p></Show>
            <Show when={row.partial}><p>Incomplete coverage</p></Show>
            <Show when={!props.review && !row.read_only}>
              <DatabaseArchiveActions pending={pendingArchives} projectId={props.projectId} client={props.client} sessionId={props.sessionId} row={row} />
              <InvestigationActions pending={pendingInvestigations} projectId={props.projectId} client={props.client} sessionId={props.sessionId} rootId={row.root_id}
                name={row.name} generation={row.generation} />
            </Show>
            <For each={row.plans}>{(plan) => (
              <div>
                <Show when={plan.operation === "SQL"} fallback={<p>{plan.operation} · {plan.files} files · {plan.state} {plan.reason}</p>}>
                  <p>Generation {plan.generation} · Bound parameters {plan.parameter_count}</p>
                  <For each={plan.impacts}>{(impact) => (
                    <p><bdi>{impact.table}</bdi> · {impact.effect} · Existing rows {impact.existing_rows}</p>
                  )}</For>
                  <p>A filter can match every row. Saving requires a recovery checkpoint. A successful change replaces the previous checkpoint.</p>
                  <Show when={plan.state === "approval" && !row.read_only && row.generation === plan.generation && plan.impacts.length > 0}>
                    <DenButton variant="primary" compact disabled={busy()} onClick={() => void decide(row, plan, "authorize")}>
                      Authorize one retry
                    </DenButton>
                    <DenButton variant="ghost" compact disabled={busy()} onClick={() => void decide(row, plan, "decline")}>
                      Decline
                    </DenButton>
                  </Show>
                </Show>
                <Show when={(plan.state === "applying" || plan.state === "partial") && !row.read_only}>
                  <DenButton variant="ghost" compact disabled={busy()} onClick={() => void decide(row, plan, "reconcile")}>
                    Check file history
                  </DenButton>
                </Show>
                <Show when={plan.state === "ready" && !row.read_only}>
                  <Show when={selection()?.plan.digest === plan.digest} fallback={
                    <DenButton variant="ghost" compact disabled={busy()} onClick={() => void decide(row, plan, "inspect")}>
                      Review source changes
                    </DenButton>
                  }>
                    <Show when={plan.operation === "retarget"}><p>Changing call targets can change behavior.</p></Show>
                    <ApprovalFileChanges projectId={props.projectId} checkpointId={plan.digest} changes={selection()?.changes} />
                    <DenButton variant="primary" compact disabled={busy()} onClick={() => void decide(row, plan, "apply")}>
                      Apply source changes
                    </DenButton>
                  </Show>
                  <DenButton variant="ghost" compact disabled={busy()} onClick={() => void decide(row, plan, "cancel")}>
                    Cancel
                  </DenButton>
                </Show>
              </div>
            )}</For>
          </section>
        )}</For>
      </Show>
    </section>
  );
}
