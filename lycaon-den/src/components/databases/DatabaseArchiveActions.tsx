import { createSignal, onCleanup, Show, untrack } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type { DatabaseArchiveRequest, DatabaseArchiveResult, SessionDatabase } from "../../api/types.ts";
import { base64FromBytes, bytesFromBase64 } from "../../files/documents/document-outbox.ts";
import { pickNativeAttachmentFiles } from "../../platform/files/native-file-attachments.ts";
import { downloadExport } from "../../platform/files/save-file.ts";
import { isTauriRuntime } from "../../platform/runtime.ts";
import { DenButton } from "../primitives/DenButton.tsx";
import { DenInput } from "../primitives/DenInput.tsx";
import { databaseFailureCopy, nothingSaved } from "./database-failure-copy.ts";
import type { PendingRequests } from "./pending-requests.ts";

// A review stays bound to the database it showed. Once submitted, only its
// receipt can be checked, whatever the database has become.
type ArchiveReview = { request: DatabaseArchiveRequest; result: DatabaseArchiveResult; name: string; submitted: boolean };
export type ArchiveReviews = PendingRequests<ArchiveReview>;

type Props = { pending: ArchiveReviews; projectId: string; client: LycaonClient; sessionId: string; row: SessionDatabase };
const imageLimit = 8 * 1024 * 1024;

export function DatabaseArchiveActions(props: Props) {
  // Pin this mount's recipient. current() checks the live props at both
  // sides of every asynchronous approval, including native file selection.
  const { client, row, sessionId: session, reviews, key } = untrack(() => ({
    client: props.client, row: props.row, sessionId: props.sessionId,
    reviews: props.pending.for(props.client),
    key: JSON.stringify([props.projectId, props.sessionId, props.row.root_id]),
  }));
  const kept = reviews.get(key);
  const resumed = kept && (kept.submitted || kept.name === row.name && kept.request.generation === row.generation) ? kept : undefined;
  if (!resumed) reviews.delete(key);
  const [open, setOpen] = createSignal(!!kept);
  const [table, setTable] = createSignal("");
  const [pending, setPending] = createSignal<ArchiveReview | undefined>(resumed);
  const [busy, setBusy] = createSignal(false);
  const [status, setStatus] = createSignal(
    !kept ? "" : !resumed ? "The database changed after this review. Review it again before continuing."
      : resumed.submitted ? "Commit unconfirmed. Check the receipt before starting another operation." : "",
  );
  const [uncertain, setUncertain] = createSignal(!!resumed?.submitted);
  let closed = false;
  let importInput: HTMLInputElement | undefined;
  onCleanup(() => { closed = true; });
  function current() {
    if (closed || props.client !== client || props.row !== row || props.sessionId !== session || row.read_only)
      throw new Error("Review closed");
  }
  function reset() {
    reviews.delete(key);
    setPending(undefined);
    setStatus("");
    setUncertain(false);
  }

  async function inspect(action: DatabaseArchiveRequest["action"], file?: File) {
    if (busy()) return;
    reset();
    setBusy(true);
    try {
      current();
      if (action === "import" && isTauriRuntime()) {
        const selected = await pickNativeAttachmentFiles({ title: "Import SQLite table", multiple: false, maxBytes: imageLimit });
        if (!selected?.[0]) return;
        file = selected[0];
      }
      if (action === "import" && (!file || file.size > imageLimit || file.size === 0)) throw new Error("Invalid size");
      const request: DatabaseArchiveRequest = {
        action,
        mode: "inspect",
        operation_id: crypto.randomUUID(),
        root_id: row.root_id,
        generation: row.generation,
        digest: "",
        table: action === "export" ? table() : "",
        image: file ? base64FromBytes(new Uint8Array(await file.arrayBuffer())) : "",
      };
      current();
      const result = await client.reviewSessionDatabaseArchive(session, request);
      current();
      if (result.generation !== row.generation || !result.digest || !result.tables.length || result.image) throw new Error("Invalid review");
      const reviewed = { request, result, name: row.name, submitted: false };
      reviews.set(key, reviewed);
      setPending(reviewed);
    } catch (error) {
      setStatus(databaseFailureCopy(error, "Review unavailable. Check the table name, file and database generation."));
    } finally {
      setBusy(false);
    }
  }

  async function confirm(item: ArchiveReview) {
    if (busy() || item !== pending()) return;
    setBusy(true);
    const request = item.request;
    const checking = uncertain();
    async function submit() {
      current();
      const result = await client.reviewSessionDatabaseArchive(session, {
        ...request,
        mode: checking ? "check" : "apply",
        image: checking ? "" : request.image,
        digest: item.result.digest,
      });
      current();
      if (result.digest !== item.result.digest) throw new Error("Mismatched receipt");
      return result;
    }
    try {
      if (request.action === "export") {
        const download = await downloadExport(async () => {
          const result = await submit();
          if (!result.image) throw new Error("Missing SQLite file");
          const bytes = Uint8Array.from(bytesFromBase64(result.image));
          return new Blob([bytes], { type: "application/vnd.sqlite3" });
        }, "investigation.sqlite");
        if (download.kind === "cancelled") return;
        reset();
        setStatus("SQLite file sent to the chosen destination.");
      } else {
        current();
        reviews.set(key, { ...item, request: { ...request, image: "" }, submitted: true });
        const receipt = await submit();
        reset();
        setStatus(`Committed at generation ${receipt.generation}. Refresh to see current tables.`);
      }
    } catch (error) {
      if (request.action === "export") {
        setStatus(databaseFailureCopy(error, "Export not confirmed."));
      } else if (nothingSaved(error, checking)) {
        reset();
        setStatus(checking ? "Nothing was saved." : databaseFailureCopy(error, "The database changed after this review. Review it again before continuing."));
      } else {
        setUncertain(true);
        setStatus(databaseFailureCopy(error, "Commit unconfirmed. Check the receipt before starting another operation."));
      }
    } finally {
      setBusy(false);
    }
  }

  return <>
    <DenButton compact variant="secondary" disabled={busy()} onClick={() => { if (!uncertain()) reset(); setOpen(!open()); }}>
      Files and recovery
    </DenButton>
    <Show when={open()}>
      <p>SQLite files up to 8 MiB. Import accepts unchanged exports from this chat while their source roots remain accessible.</p>
      <Show when={!pending()}>
        <DenInput aria-label="Table to export" value={table()} disabled={busy()} onInput={(event) => setTable(event.currentTarget.value)} />
        <DenButton compact variant="secondary" disabled={busy() || !table()} onClick={() => void inspect("export")}>Review export</DenButton>
        <Show when={!isTauriRuntime()}>
          <input ref={importInput} type="file" hidden aria-label="Review SQLite import" disabled={busy()} onChange={(event) => {
            const file = event.currentTarget.files?.[0];
            event.currentTarget.value = "";
            if (file) void inspect("import", file);
          }} />
        </Show>
        <DenButton compact variant="secondary" disabled={busy()} onClick={() => {
          if (isTauriRuntime()) void inspect("import");
          else importInput?.click();
        }}>Review import</DenButton>
        <DenButton compact variant="secondary" disabled={busy()} onClick={() => void inspect("restore")}>Review recovery</DenButton>
      </Show>
      <Show when={pending()} keyed>{(item) => <>
        <p>{item.request.action} · {item.name} · generation {item.result.generation} · tables {item.result.tables.join(", ")}</p>
        <p>Inputs {item.result.sources.join(", ")} {item.result.source_generation ? `at generation ${item.result.source_generation}` : ""}</p>
        <Show when={item.result.partial}><p>Coverage is incomplete.</p></Show>
        <Show when={item.request.action === "restore"}><p>Replace {item.result.replaced_rows} current rows with the saved checkpoint.</p></Show>
        <Show when={item.request.action === "export"}><p>This static file may contain private project data and survives clearing the chat.</p></Show>
        <Show when={item.request.action === "import"}><p>Create new tables only. Existing names block the copy.</p></Show>
        <DenButton variant="primary" disabled={busy()} onClick={() => void confirm(item)}>
          {uncertain() ? "Check transfer receipt" : `Approve ${item.request.action}`}
        </DenButton>
        <DenButton variant="ghost" disabled={busy()} onClick={reset}>Dismiss review</DenButton>
      </>}</Show>
      <p role="status">{status()}</p>
    </Show>
  </>;
}
