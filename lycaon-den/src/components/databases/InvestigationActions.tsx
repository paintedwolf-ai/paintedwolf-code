import { createEffect, createSignal, For, onCleanup, Show } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type { InvestigationGap, InvestigationOffer, InvestigationTransfer } from "../../api/types.ts";
import { DenButton } from "../primitives/DenButton.tsx";
import { DenInput } from "../primitives/DenInput.tsx";
import { DenSelect } from "../primitives/DenSelect.tsx";
import { LycaonApiError } from "../../api/http.ts";
import { databaseFailureCopy, nothingSaved } from "./database-failure-copy.ts";
import { databaseGapCopy } from "./database-gap-copy.ts";

// Pending requests stay with this panel across metadata refreshes. Never
// reinstate selection details or a write action from a detached component.
export class InvestigationReceipts {
  private readonly clients = new WeakMap<object, Map<string, InvestigationTransfer>>();

  for(client: object) {
    let requests = this.clients.get(client);
    if (!requests) {
      requests = new Map();
      this.clients.set(client, requests);
    }
    return requests;
  }
}

function refusedCopy(error: unknown): string {
  if (error instanceof LycaonApiError && error.details?.field === "destination") {
    return "This table cannot be copied there. Choose another name.";
  }
  return databaseFailureCopy(error, "The tables changed after this review. Review worker tables again.");
}

type Props = {
  pending: InvestigationReceipts;
  projectId: string;
  client: Pick<LycaonClient, "listSessionInvestigations" | "transferSessionInvestigation">;
  sessionId: string;
  rootId: string;
  name: string;
  generation: number;
};

export function InvestigationActions(props: Props) {
  const [offers, setOffers] = createSignal<InvestigationOffer[]>([]);
  const [gaps, setGaps] = createSignal<InvestigationGap[]>([]);
  const [nextCursor, setNextCursor] = createSignal<string>();
  const [selected, setSelected] = createSignal<InvestigationOffer>();
  const [name, setName] = createSignal("");
  const [status, setStatus] = createSignal("");
  const [retry, setRetry] = createSignal<InvestigationTransfer>();
  const [busy, setBusy] = createSignal(false);
  const identity = () => JSON.stringify([props.projectId, props.sessionId, props.rootId]);
  let sequence = 0;

  function reset() {
    sequence++;
    setBusy(false);
    setOffers([]);
    setGaps([]);
    setNextCursor(undefined);
    setRetry(undefined);
    setSelected(undefined);
    setName("");
    setStatus("");
  }

  createEffect(
    () => ({ pending: props.pending, client: props.client, key: identity(), generation: props.generation }),
    ({ pending, client, key }) => {
      reset();
      setRetry(pending.for(client).get(key));
    },
  );
  onCleanup(() => { sequence++; });

  async function review(cursor?: string) {
    reset();
    const token = sequence;
    const owner = identity();
    setBusy(true);
    try {
      const data = await props.client.listSessionInvestigations(props.sessionId, props.rootId, cursor);
      if (token !== sequence || owner !== identity()) return;
      setOffers(data.offers);
      setGaps(data.coverage.gaps);
      setNextCursor(data.next_cursor);
      if (!data.offers.length && !data.coverage.gaps.length) setStatus("No eligible worker tables.");
    } catch (error) {
      if (token === sequence) setStatus(databaseFailureCopy(error, "Worker tables are unavailable."));
    } finally {
      if (token === sequence) setBusy(false);
    }
  }

  async function reconcile() {
    const request = retry();
    if (!request || busy()) return;
    await send(request, true);
  }

  function forget() {
    props.pending.for(props.client).delete(identity());
    reset();
  }

  async function copy(item: InvestigationOffer) {
    if (busy() || !name().trim() || item !== selected()) return;
    const request: InvestigationTransfer = {
        action: "copy",
        owner: item.owner,
        adopt: item.adopt,
        root_id: props.rootId,
        operation_id: crypto.randomUUID(),
        digest: item.digest,
        destination: name(),
    };
    await send(request, false);
  }

  async function send(request: InvestigationTransfer, checkOnly: boolean) {
    const token = ++sequence;
    const owner = identity();
    const client = props.client;
    const pending = props.pending.for(client);
    setBusy(true);
    pending.set(owner, request);
    setRetry(request);
    try {
      const receipt = await client.transferSessionInvestigation(props.sessionId, { ...request, action: checkOnly ? "check" : "copy" });
      if (token !== sequence || owner !== identity() || props.client !== client) return;
      forget();
      setStatus(`Copied at generation ${receipt.generation}.${receipt.partial ? " Coverage is incomplete." : ""}`);
    } catch (error) {
      const settled = nothingSaved(error, checkOnly);
      if (settled && pending.get(owner) === request) pending.delete(owner);
      if (token !== sequence) return;
      setBusy(false);
      if (!settled) {
        setStatus(databaseFailureCopy(error, "Copy unconfirmed. Check its receipt before starting another transfer."));
        return;
      }
      setRetry(undefined);
      setStatus(checkOnly ? "The table was not copied." : refusedCopy(error));
    }
  }

  return (
    <div>
      <Show when={retry() && !selected()}>
        <DenButton variant="secondary" disabled={busy()} onClick={() => void reconcile()}>Check previous receipt</DenButton>
        <DenButton variant="ghost" disabled={busy()} onClick={forget}>Dismiss</DenButton>
      </Show>
      <DenButton compact variant="secondary" disabled={busy() || !!retry()} onClick={() => void review()}>
        Review worker tables
      </DenButton>
      <Show when={nextCursor()}>
        <DenButton compact variant="secondary" disabled={busy() || !!retry()} onClick={() => void review(nextCursor())}>
          Next worker tables
        </DenButton>
      </Show>
      <For each={gaps()}>{(gap) => (
        <p><bdi>{gap.worker}</bdi> · Tables not shown. {databaseGapCopy[gap.reason]}</p>
      )}</For>
      <Show when={offers().length > 0}>
        <DenSelect
          aria-label="Worker table"
          placeholder="Choose a table"
          value={selected()?.digest}
          disabled={busy() || !!retry()}
          options={offers().map((item) => ({
            value: item.digest,
            label: `${item.table} · ${item.adopt ? "from" : "to"} ${item.worker}`,
            description: `Generation ${item.source_generation} · ${item.digest.slice(0, 8)}`,
          }))}
          onValueChange={(digest) => {
            const item = offers().find((entry) => entry.digest === digest);
            setSelected(item);
            setName(item?.table ?? "");
          }}
        />
      </Show>
      <Show when={selected()} keyed>
        {(item) => (
          <>
            <p>
              Copy {item.table} from {item.adopt ? item.worker : props.name} at generation {item.source_generation}
              {" "}into {item.adopt ? props.name : item.worker} at generation {item.destination_generation}.
              {" "}Existing tables are preserved. {item.partial ? "Coverage is incomplete." : ""}
            </p>
            <DenInput
              aria-label="New table name"
              disabled={busy() || !!retry()}
              value={name()}
              maxlength={256}
              onInput={(event) => setName(event.currentTarget.value)}
            />
            <DenButton variant="primary" disabled={busy() || !name().trim()} onClick={() => void (retry() ? reconcile() : copy(item))}>
              {retry() ? "Check copy receipt" : "Create table"}
            </DenButton>
            <DenButton variant="ghost" disabled={busy()} onClick={forget}>Cancel</DenButton>
          </>
        )}
      </Show>
      <div role="status">{status()}</div>
    </div>
  );
}
