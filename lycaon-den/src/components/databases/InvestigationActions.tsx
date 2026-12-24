import { createEffect, createSignal, For, onCleanup, Show } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import { SCHEMA_BOUNDS } from "../../api/schema-bounds.generated.ts";
import type { InvestigationGap, InvestigationOffer, InvestigationTransfer } from "../../api/types.ts";
import { DenButton } from "../primitives/DenButton.tsx";
import { DenInput } from "../primitives/DenInput.tsx";
import { DenSelect } from "../primitives/DenSelect.tsx";
import { LycaonApiError } from "../../api/http.ts";
import { databaseFailureCopy, nothingSaved } from "./database-failure-copy.ts";
import { databaseGapCopy } from "./database-gap-copy.ts";
import { type PendingRequest, PendingRequests, type RequestProgress } from "./pending-requests.ts";

// Only the request whose outcome is unknown outlives a view, never the
// selection that led to it.
type PendingCopy = PendingRequest<RequestProgress & { request: InvestigationTransfer }>;
const copies = new PendingRequests<PendingCopy["value"]>();

type CopyClient = Pick<LycaonClient, "listSessionInvestigations" | "transferSessionInvestigation">;
type Props = {
  requestKey: string;
  client: CopyClient;
  sessionId: string;
  rootId: string;
  name: string;
  generation: number;
};

function refusedCopy(error: unknown): string {
  if (error instanceof LycaonApiError && error.details?.field === "destination") {
    return "This table cannot be copied there. Choose another name.";
  }
  return databaseFailureCopy(error, "The tables changed after this review. Review worker tables again.");
}

/** True once the copy is known to be saved. */
async function send(operation: PendingCopy, client: CopyClient, sessionId: string, action: InvestigationTransfer["action"]): Promise<boolean> {
  operation.update({ state: "committing", message: "", sender: client });
  try {
    const receipt = await client.transferSessionInvestigation(sessionId, { ...operation.value.request, action });
    operation.update({ state: "ended", message: `Copied at generation ${receipt.generation}.` });
    return true;
  } catch (error) {
    const checking = action === "check";
    operation.update(nothingSaved(error, checking)
      ? { state: "ended", message: checking ? "The table was not copied." : refusedCopy(error) }
      : { state: "unconfirmed", message: databaseFailureCopy(error, "Copy unconfirmed. Check its receipt before starting another transfer.") });
    return false;
  }
}

export function InvestigationActions(props: Props) {
  const [offers, setOffers] = createSignal<InvestigationOffer[]>([]);
  const [gaps, setGaps] = createSignal<InvestigationGap[]>([]);
  const [nextCursor, setNextCursor] = createSignal<string>();
  const [selected, setSelected] = createSignal<InvestigationOffer>();
  const [name, setName] = createSignal("");
  const [listed, setListed] = createSignal("");
  const [listing, setListing] = createSignal(false);
  const operation = () => copies.at(props.requestKey);
  const open = () => operation()?.open ?? false;
  const busy = () => listing() || (operation()?.waitsFor(props.client) ?? false);
  const status = () => operation()?.value.message || listed();
  let sequence = 0;

  function reset() {
    sequence++;
    setListing(false);
    setOffers([]);
    setGaps([]);
    setNextCursor(undefined);
    setSelected(undefined);
    setName("");
    setListed("");
  }

  createEffect(
    () => ({ client: props.client, key: props.requestKey, generation: props.generation }),
    () => reset(),
  );
  onCleanup(() => { sequence++; });

  async function review(cursor?: string) {
    if (busy() || open()) return;
    operation()?.remove();
    reset();
    const token = sequence;
    setListing(true);
    try {
      const data = await props.client.listSessionInvestigations(props.sessionId, props.rootId, cursor);
      if (token !== sequence) return;
      setOffers(data.offers);
      setGaps(data.coverage.gaps);
      setNextCursor(data.next_cursor);
      if (!data.offers.length && !data.coverage.gaps.length) setListed("No eligible worker tables.");
    } catch (error) {
      if (token === sequence) setListed(databaseFailureCopy(error, "Worker tables are unavailable."));
    } finally {
      if (token === sequence) setListing(false);
    }
  }

  async function transfer(copy: PendingCopy, action: InvestigationTransfer["action"]) {
    const token = sequence;
    if (await send(copy, props.client, props.sessionId, action) && token === sequence) reset();
  }

  function check() {
    const current = operation();
    if (current && !busy()) void transfer(current, "check");
  }

  function forget() {
    operation()?.remove();
    reset();
  }

  function copy(item: InvestigationOffer) {
    if (busy() || !name().trim() || item !== selected()) return;
    const started = copies.start(props.requestKey, {
      state: "committing", message: "", sender: props.client,
      request: {
        action: "copy",
        owner: item.owner,
        adopt: item.adopt,
        root_id: props.rootId,
        operation_id: crypto.randomUUID(),
        digest: item.digest,
        destination: name(),
      },
    });
    if (started) void transfer(started, "copy");
  }

  return (
    <div>
      <Show when={open() && !selected()}>
        <DenButton variant="secondary" disabled={busy()} onClick={check}>Check previous receipt</DenButton>
        <DenButton variant="ghost" disabled={busy()} onClick={forget}>Dismiss</DenButton>
      </Show>
      <DenButton compact variant="secondary" disabled={busy() || open()} onClick={() => void review()}>
        Review worker tables
      </DenButton>
      <Show when={nextCursor()}>
        <DenButton compact variant="secondary" disabled={busy() || open()} onClick={() => void review(nextCursor())}>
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
          disabled={busy() || open()}
          options={offers().map((item) => ({
            value: item.digest,
            label: `${item.table} · ${item.adopt ? "from" : "to"} ${item.worker}`,
            description: `${item.round ? `Round ${item.round} · ` : ""}Generation ${item.source_generation} · ${item.digest.slice(0, 8)}`,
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
            </p>
            <DenInput
              aria-label="New table name"
              disabled={busy() || open()}
              value={name()}
              maxlength={SCHEMA_BOUNDS.InvestigationTransfer.destination.maxLength}
              onInput={(event) => setName(event.currentTarget.value)}
            />
            <DenButton variant="primary" disabled={busy() || !name().trim()} onClick={() => open() ? check() : copy(item)}>
              {open() ? "Check copy receipt" : "Create table"}
            </DenButton>
            <DenButton variant="ghost" disabled={busy()} onClick={forget}>Cancel</DenButton>
          </>
        )}
      </Show>
      <div role="status">{status()}</div>
    </div>
  );
}
