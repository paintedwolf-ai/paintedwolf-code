import { createEffect, createSignal, onCleanup, Show, untrack } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import { SCHEMA_BOUNDS } from "../../api/schema-bounds.generated.ts";
import type { DatabaseArchiveRequest, DatabaseArchiveResult, SessionDatabase } from "../../api/types.ts";
import { base64FromBytes, bytesFromBase64 } from "../../files/documents/document-outbox.ts";
import { NativeFileReadError, pickNativeAttachmentFiles } from "../../platform/files/native-file-attachments.ts";
import { downloadExport } from "../../platform/files/save-file.ts";
import { isTauriRuntime } from "../../platform/runtime.ts";
import { DenButton } from "../primitives/DenButton.tsx";
import { DenInput } from "../primitives/DenInput.tsx";
import { databaseFailureCopy, databaseTransferReasonCopy, nothingSaved } from "./database-failure-copy.ts";
import { type PendingRequest, PendingRequests } from "./pending-requests.ts";

// A review stays bound to the database it showed. Once submitted, only its
// receipt can be checked, whatever the database has become.
type ArchiveOperation = {
  request: DatabaseArchiveRequest;
  name: string;
  result?: DatabaseArchiveResult;
  abort?: AbortController;
  exportAttempt?: symbol;
};
type PendingArchive = PendingRequest<ArchiveOperation>;
export const archives = new PendingRequests<ArchiveOperation>();

type Props = { requestKey: string; client: LycaonClient; sessionId: string; row: SessionDatabase };
const running = { export: "Exporting…", import: "Importing…", restore: "Restoring…" } satisfies Record<DatabaseArchiveRequest["action"], string>;
const changedSinceReview = "The database changed after this review. Review it again before continuing.";
// The byte limit comes directly from the OpenAPI contract.
const imageLimit = SCHEMA_BOUNDS.DatabaseArchiveRequest.image.maxBytes;

/** Opens the chosen table, file or checkpoint for review. */
async function inspect(operation: PendingArchive, work: ArchiveOperation, client: LycaonClient, sessionId: string, file?: File) {
  const signal = work.abort?.signal;
  let { request } = work;
  if (request.action === "import") {
    try {
      if (isTauriRuntime()) {
        file = (await pickNativeAttachmentFiles({ title: "Import SQLite table", multiple: false, maxBytes: imageLimit }))?.[0];
        if (!file || signal?.aborted) {
          operation.update({ state: "ended" });
          return operation.remove();
        }
      }
      if (!file || file.size === 0) {
        operation.update({ state: "ended", message: databaseTransferReasonCopy.invalid_file() });
        return;
      }
      if (file.size > imageLimit) {
        operation.update({ state: "ended", message: databaseTransferReasonCopy.too_large(imageLimit) });
        return;
      }
      const image = base64FromBytes(new Uint8Array(await file.arrayBuffer()));
      if (signal?.aborted) { operation.update({ state: "ended" }); return operation.remove(); }
      request = { ...request, image };
    } catch (error) {
      if (signal?.aborted) { operation.update({ state: "ended" }); return operation.remove(); }
      operation.update({
        state: "ended",
        message: error instanceof NativeFileReadError && error.code === "too_large"
          ? databaseTransferReasonCopy.too_large(error.limitBytes ?? imageLimit)
          : "Could not read the chosen file. Choose another SQLite file and try again.",
      });
      return;
    }
  }
  try {
    const result = await client.reviewSessionDatabaseArchive(sessionId, request, signal);
    if (signal?.aborted) { operation.update({ state: "ended" }); return operation.remove(); }
    if (result.generation !== request.generation || !result.digest || !result.tables.length || result.image) throw new Error("Invalid review");
    operation.update({ state: "reviewed", work: { name: work.name, request, result } });
  } catch (error) {
    if (signal?.aborted) { operation.update({ state: "ended" }); return operation.remove(); }
    operation.update({
      state: "ended",
      message: databaseFailureCopy(error, "Could not reach the host to review this transfer. Try again."),
    });
  }
}

/** Carries out what the person approved, or asks for the receipt of a commit whose answer was lost. */
async function submit(operation: PendingArchive, client: LycaonClient, sessionId: string) {
  const { work } = operation.value;
  if (!work?.result) return;
  const { request, result: reviewed } = work;
  const checking = operation.open;
  const exportAttempt = request.action === "export" ? Symbol("export") : undefined;
  operation.update({
    state: checking ? "checking" : request.action === "export" ? "exporting" : "committing",
    running: checking ? "Checking…" : running[request.action],
    message: "", sender: client, work: { ...work, exportAttempt, request: { ...request, image: "" } },
  });
  const send = async () => {
    const result = await client.reviewSessionDatabaseArchive(sessionId, {
      ...request, mode: checking ? "check" : "apply", digest: reviewed.digest,
    });
    if (result.digest !== reviewed.digest) throw new Error("Mismatched receipt");
    return result;
  };
  if (request.action === "export") {
    const stillOwns = () => operation.value.work?.exportAttempt === exportAttempt;
    try {
      const download = await downloadExport(async () => {
        const { image } = await send();
        if (!image) throw new Error("Missing SQLite file");
        return new Blob([Uint8Array.from(bytesFromBase64(image))], { type: "application/vnd.sqlite3" });
      }, "investigation.sqlite");
      if (!stillOwns()) return;
      if (download.kind === "cancelled") operation.update({ state: "reviewed" });
      else operation.update({ state: "ended", message: "SQLite file sent to the chosen destination." });
    } catch (error) {
      if (!stillOwns()) return;
      operation.update({ state: "reviewed", message: databaseFailureCopy(error, "Export not confirmed.") });
    }
    return;
  }
  try {
    const receipt = await send();
    operation.update({ state: "ended", message: `Committed at generation ${receipt.generation}.`, generation: receipt.generation });
  } catch (error) {
    operation.update(nothingSaved(error, checking)
      ? { state: "ended", message: checking ? "Nothing was saved." : databaseFailureCopy(error, changedSinceReview) }
      : { state: "unconfirmed", message: databaseFailureCopy(error, "Commit unconfirmed. Check the receipt before starting another operation.") });
  }
}

function ReviewedArchive(props: { work: ArchiveOperation | undefined }) {
  const result = () => props.work?.result;
  return <>
    <p>{props.work?.request.action} · {props.work?.name} · generation {result()?.generation} · tables {result()?.tables.join(", ")}</p>
    <p>Inputs {result()?.sources.join(", ")} {result()?.source_generation ? `at generation ${result()?.source_generation}` : ""}</p>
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

  function cancelReview(current: PendingArchive | undefined) {
    if (current?.value.state !== "reviewing") return;
    current.value.work?.abort?.abort();
    current.update({ state: "ended" });
    current.remove();
  }

  onCleanup(() => cancelReview(operation()));

  function review(action: DatabaseArchiveRequest["action"], file?: File) {
    if (busy()) return;
    const { client, row } = props;
    const abort = new AbortController();
    const work: ArchiveOperation = {
      name: row.name,
      abort,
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
      const current = operation();
      if (open() && !current?.open) {
        cancelReview(current);
        current?.remove();
      }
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
        <DenButton variant="ghost" disabled={busy()} onClick={() => item.remove()}>Dismiss review</DenButton>
      </>}</Show>
      <p role="status">{status()}</p>
    </Show>
  </>;
}
