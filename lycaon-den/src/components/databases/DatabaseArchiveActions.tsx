import { createEffect, createSignal, Show, untrack } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import { SCHEMA_BOUNDS } from "../../api/schema-bounds.generated.ts";
import type { DatabaseArchiveRequest, DatabaseArchiveResult, SessionDatabase } from "../../api/types.ts";
import { base64FromBytes, bytesFromBase64 } from "../../files/documents/document-outbox.ts";
import { pickNativeAttachmentFiles } from "../../platform/files/native-file-attachments.ts";
import { downloadExport } from "../../platform/files/save-file.ts";
import { isTauriRuntime } from "../../platform/runtime.ts";
import { DenButton } from "../primitives/DenButton.tsx";
import { DenInput } from "../primitives/DenInput.tsx";
import { databaseFailureCopy, nothingSaved } from "./database-failure-copy.ts";
import { incompleteInputsFact } from "./database-review-copy.ts";
import { type PendingRequest, PendingRequests } from "./pending-requests.ts";

// A review stays bound to the database it showed. Once submitted, only its
// receipt can be checked, whatever the database has become.
type ArchiveOperation = { request: DatabaseArchiveRequest; name: string; result?: DatabaseArchiveResult };
type PendingArchive = PendingRequest<ArchiveOperation>;
export const archives = new PendingRequests<ArchiveOperation>();

type Props = { requestKey: string; client: LycaonClient; sessionId: string; row: SessionDatabase };
const running = { export: "Exporting…", import: "Importing…", restore: "Restoring…" } satisfies Record<DatabaseArchiveRequest["action"], string>;
const changedSinceReview = "The database changed after this review. Review it again before continuing.";
// The wire bound counts base64 characters, four for every three bytes.
const imageLimit = (SCHEMA_BOUNDS.DatabaseArchiveRequest.image.maxLength / 4) * 3;

/** Opens the chosen table, file or checkpoint for review. */
async function inspect(operation: PendingArchive, work: ArchiveOperation, client: LycaonClient, sessionId: string, file?: File) {
  try {
    let { request } = work;
    if (request.action === "import") {
      if (isTauriRuntime()) {
        file = (await pickNativeAttachmentFiles({ title: "Import SQLite table", multiple: false, maxBytes: imageLimit }))?.[0];
        if (!file) return operation.remove();
      }
      if (!file || file.size > imageLimit || file.size === 0) throw new Error("Invalid size");
      const image = base64FromBytes(new Uint8Array(await file.arrayBuffer()));
      request = { ...request, image };
    }
    const result = await client.reviewSessionDatabaseArchive(sessionId, request);
    if (result.generation !== request.generation || !result.digest || !result.tables.length || result.image) throw new Error("Invalid review");
    operation.update({ state: "reviewed", work: { ...work, request, result } });
  } catch (error) {
    operation.update({
      state: "ended",
      message: databaseFailureCopy(error, "Review unavailable. Check the table name, file and database generation."),
    });
  }
}

/** Carries out what the person approved, or asks for the receipt of a commit whose answer was lost. */
async function submit(operation: PendingArchive, client: LycaonClient, sessionId: string) {
  const { state, work } = operation.value;
  if (!work?.result) return;
  const { request, result: reviewed } = work;
  const checking = state !== "reviewed";
  operation.update({
    state: checking ? "checking" : request.action === "export" ? "exporting" : "committing",
    running: checking ? "Checking…" : running[request.action],
    message: "", sender: client, work: { ...work, request: { ...request, image: "" } },
  });
  const send = async () => {
    const result = await client.reviewSessionDatabaseArchive(sessionId, {
      ...request, mode: checking ? "check" : "apply", digest: reviewed.digest,
    });
    if (result.digest !== reviewed.digest) throw new Error("Mismatched receipt");
    return result;
  };
  if (request.action === "export") {
    try {
      const download = await downloadExport(async () => {
        const { image } = await send();
        if (!image) throw new Error("Missing SQLite file");
        return new Blob([Uint8Array.from(bytesFromBase64(image))], { type: "application/vnd.sqlite3" });
      }, "investigation.sqlite");
      if (download.kind === "cancelled") operation.update({ state: "reviewed" });
      else operation.update({ state: "ended", message: "SQLite file sent to the chosen destination." });
    } catch (error) {
      operation.update({ state: "reviewed", message: databaseFailureCopy(error, "Export not confirmed.") });
    }
    return;
  }
  try {
    const receipt = await send();
    operation.update({
      state: "ended",
      message: `Committed at generation ${receipt.generation}${incompleteInputsFact(receipt.partial)}.`,
      generation: receipt.generation,
    });
  } catch (error) {
    operation.update(nothingSaved(error, checking)
      ? { state: "ended", message: checking ? "Nothing was saved." : databaseFailureCopy(error, changedSinceReview) }
      : { state: "unconfirmed", message: databaseFailureCopy(error, "Commit unconfirmed. Check the receipt before starting another operation.") });
  }
}

function ReviewedArchive(props: { work: ArchiveOperation | undefined }) {
  const result = () => props.work?.result;
  const incomplete = () => incompleteInputsFact(result()?.partial);
  return <>
    <p>{props.work?.request.action} · {props.work?.name} · generation {result()?.generation}{!result()?.source_generation ? incomplete() : ""} · tables {result()?.tables.join(", ")}</p>
    <p>Inputs {result()?.sources.join(", ")}{result()?.source_generation ? ` at generation ${result()?.source_generation}${incomplete()}` : ""}</p>
    <Show when={props.work?.request.action === "restore"}><p>Replace {result()?.replaced_rows} current rows with the saved checkpoint.</p></Show>
  </>;
}

export function DatabaseArchiveActions(props: Props) {
  const operation = () => archives.at(props.requestKey);
  // A row built anew shows what an earlier one started. After that only the person opens or closes it.
  const [open, setOpen] = createSignal(untrack(() => operation() !== undefined));
  const [table, setTable] = createSignal("");
  const busy = () => operation()?.waitsFor(props.client) ?? false;
  const changed = () => {
    const value = operation()?.value;
    return value?.state === "reviewed" && (value.work?.name !== props.row.name || value.work.request.generation !== props.row.generation);
  };
  createEffect(() => changed() ? operation() : undefined, (stale) => {
    stale?.update({ state: "ended", message: changedSinceReview });
  });
  /** The reviewed or submitted operation, until it ends. */
  const pending = () => {
    const current = operation();
    return current?.value.work?.result && !changed() ? current : undefined;
  };
  const status = () => {
    const value = operation()?.value;
    const unseen = value?.generation !== undefined && value.generation > props.row.generation;
    return [value?.message, unseen && "Refresh to see current tables."].filter(Boolean).join(" ");
  };
  let importInput: HTMLInputElement | undefined;

  function review(action: DatabaseArchiveRequest["action"], file?: File) {
    if (busy()) return;
    const { client, row } = props;
    const work = {
      name: row.name,
      request: {
        action, mode: "inspect", operation_id: crypto.randomUUID(), root_id: row.root_id, generation: row.generation,
        digest: "", table: action === "export" ? table() : "", image: "",
      } satisfies DatabaseArchiveRequest,
    };
    const started = archives.start(props.requestKey, { state: "reviewing", message: "", sender: client, work });
    if (started) void inspect(started, work, client, props.sessionId, file);
  }

  return <>
    <DenButton compact variant="secondary" disabled={busy() && operation()?.value.state !== "reviewing"} onClick={() => {
      if (open()) operation()?.remove();
      setOpen(!open());
    }}>
      Files and recovery
    </DenButton>
    <Show when={open()}>
      <Show when={!pending()}>
        <DenInput aria-label="Table to export" value={table()} disabled={busy()} onInput={(event) => setTable(event.currentTarget.value)} />
        <DenButton compact variant="secondary" disabled={busy() || !table()} onClick={() => review("export")}>Review export</DenButton>
        <Show when={!isTauriRuntime()}>
          <input ref={importInput} type="file" hidden aria-label="Review SQLite import" disabled={busy()} onChange={(event) => {
            const file = event.currentTarget.files?.[0];
            event.currentTarget.value = "";
            if (file) review("import", file);
          }} />
        </Show>
        <DenButton compact variant="secondary" disabled={busy()} onClick={() => {
          if (isTauriRuntime()) review("import");
          else importInput?.click();
        }}>Review import</DenButton>
        <DenButton compact variant="secondary" disabled={busy()} onClick={() => review("restore")}>Review recovery</DenButton>
      </Show>
      <Show when={pending()} keyed>{(item) => <>
        <ReviewedArchive work={item.value.work} />
        <DenButton variant="primary" disabled={busy()} onClick={() => { if (!busy()) void submit(item, props.client, props.sessionId); }}>
          {busy() ? item.value.running : item.open ? "Check transfer receipt" : `Approve ${item.value.work?.request.action}`}
        </DenButton>
        <Show when={!item.open}>
          <DenButton variant="ghost" disabled={busy()} onClick={() => item.remove()}>Dismiss review</DenButton>
        </Show>
      </>}</Show>
      <p role="status">{status()}</p>
    </Show>
  </>;
}
