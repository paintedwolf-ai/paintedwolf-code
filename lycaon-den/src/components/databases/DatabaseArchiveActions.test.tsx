import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { flush } from "solid-js";
import { afterEach, expect, it, vi } from "vitest";
import type { DatabaseArchiveRequest, DatabaseTransferReason, SessionDatabase } from "../../api/types.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { LycaonApiError } from "../../api/http.ts";
import { DatabaseArchiveActions } from "./DatabaseArchiveActions.tsx";
import { databaseTransferReasonCopy } from "./database-failure-copy.ts";
import { requestKey } from "./pending-requests.ts";
import { noteHostInfo } from "../../platform/connection/host-identity.ts";
import { testHostInfo } from "../../platform/connection/host-identity-test.ts";

afterEach(cleanup);

const invoke = vi.fn();
vi.mock("@tauri-apps/api/core", () => ({ invoke: (...args: unknown[]) => invoke(...args) }));
const nativeRuntime = vi.fn(() => true);
vi.mock("../../platform/runtime.ts", () => ({ isTauriRuntime: () => nativeRuntime() }));
const session = crypto.randomUUID();
const row: SessionDatabase = {
  root_id: crypto.randomUUID(), name: "app.db", label: "app", read_only: false,
  bytes: 1024, generation: 3, last_commit: "", partial: false, plans: [],
};
const click = async (name: string) => {
  const button = await screen.findByRole("button", { name });
  await waitFor(() => expect(button.hasAttribute("disabled")).toBe(false));
  fireEvent.click(button);
};

function mount() {
  const review = vi.fn(async (_session: string, req: DatabaseArchiveRequest) => ({
    generation: req.mode === "inspect" || req.action === "export" ? 3 : 4,
    source_generation: req.action === "export" ? row.generation : 2, digest: "d".repeat(64), tables: ["notes"],
    sources: ["app.db · files"], partial: true, replaced_rows: 1,
    image: req.mode === "apply" && req.action === "export" ? "AAH/" : "",
  }));
  const client = stubClient({ reviewSessionDatabaseArchive: review });
  noteHostInfo(testHostInfo(), client);
  const key = requestKey(client, crypto.randomUUID(), session, row.root_id)!;
  const show = () => render(() => <DatabaseArchiveActions requestKey={key} client={client} sessionId={session} row={row} />);
  let view = show();
  rebuild = () => { view.unmount(); view = show(); flush(); };
  fireEvent.click(screen.getByRole("button", { name: "Files and recovery" }));
  flush();
  return review;
}
/** Replaces the mounted row, as a refresh of the list does. */
let rebuild = () => {};
const sectionOpen = () => screen.queryByRole("button", { name: "Review recovery" }) !== null
  || screen.queryByRole("button", { name: /Approve|Check transfer/ }) !== null;

it("waits for an accepted native save grant before fetching and publishing exact SQLite bytes", async () => {
  const original = Blob.prototype.arrayBuffer;
  if (!original) {
    Blob.prototype.arrayBuffer = function() {
      return new Promise<ArrayBuffer>((resolve, reject) => {
        const reader = new FileReader();
        reader.onload = () => resolve(reader.result as ArrayBuffer);
        reader.onerror = reject;
        reader.readAsArrayBuffer(this);
      });
    };
  }
  try {
    const review = mount();
    fireEvent.input(screen.getByRole("textbox"), { target: { value: "notes" } });
    flush();
    await click("Review export");
    invoke.mockResolvedValueOnce(null);
    await click("Approve export");
    await waitFor(() => expect(invoke).toHaveBeenCalledTimes(1));
    expect(review).toHaveBeenCalledTimes(1);
    invoke.mockResolvedValueOnce({ path: "/chosen", grant: "only-once" });
    await click("Approve export");
    await waitFor(() => expect(invoke).toHaveBeenLastCalledWith("save_bytes", new Uint8Array([0, 1, 255]), { headers: { "x-save-grant": "only-once" } }));
    expect(review).toHaveBeenLastCalledWith(session, {
      ...review.mock.calls[0]?.[1], mode: "apply", digest: "d".repeat(64),
    });
  } finally {
    Blob.prototype.arrayBuffer = original;
  }
});

it.each<[string, (review: ReturnType<typeof mount>) => Promise<unknown>]>([
  ["a review", async () => { await click("Review recovery"); await screen.findByRole("button", { name: "Approve restore" }); }],
  ["a refused review", async (review) => {
    review.mockRejectedValueOnce(new LycaonApiError("", 400, "invalid_request"));
    await click("Review recovery");
    await waitFor(() => expect(screen.getByRole("status").textContent).not.toBe(""));
  }],
  ["a finished restore", async () => {
    await click("Review recovery");
    await click("Approve restore");
    await waitFor(() => expect(screen.getByRole("status").textContent).toMatch(/^Committed at generation 4/));
  }],
])("opens and closes the section only when the person does, after %s", async (_name, act) => {
  const review = mount();
  await act(review);
  for (const built of [() => {}, rebuild]) {
    built();
    expect(sectionOpen()).toBe(true);
  }
  await click("Files and recovery");
  flush();
  expect(sectionOpen()).toBe(false);
  await click("Files and recovery");
  flush();
  expect(sectionOpen()).toBe(true);
  // Letting the review go leaves the section as it is.
  await click("Review recovery");
  await click("Dismiss review");
  flush();
  expect(sectionOpen()).toBe(true);
});

it("checks an uncertain restore without a second destructive approval", async () => {
  const review = mount();
  await click("Review recovery");
  await screen.findByRole("button", { name: "Approve restore" });
  review.mockRejectedValueOnce(new Error("lost response"));
  await click("Approve restore");
  await click("Check transfer receipt");
  await waitFor(() => expect(review).toHaveBeenCalledTimes(3));
  expect(review.mock.calls[2]?.[1]).toEqual({ ...review.mock.calls[1]?.[1], mode: "check" });
});

it.each([
  { answer: "refused", error: new LycaonApiError("", 400, "invalid_request"), saved: false },
  { answer: "unconfirmed", error: new LycaonApiError("", 409, "database_commit_unconfirmed"), saved: undefined },
])("asks for a receipt check only when a restore has no known result ($answer)", async ({ error, saved }) => {
  const review = mount();
  await click("Review recovery");
  await screen.findByRole("button", { name: "Approve restore" });
  review.mockRejectedValueOnce(error);
  await click("Approve restore");
  await screen.findByRole("button", { name: saved === undefined ? "Check transfer receipt" : "Review recovery" });
  expect(screen.queryByRole("button", { name: "Approve restore" })).toBeNull();
});

it("opens the hidden browser picker and reviews selected bytes before import", async () => {
  nativeRuntime.mockReturnValue(false);
  try {
    const review = mount();
    const input = screen.getByLabelText<HTMLInputElement>("Review SQLite import");
    expect(input.hidden).toBe(true);
    const opened = vi.spyOn(input, "click").mockImplementation(() => {});
    await click("Review import");
    expect(opened).toHaveBeenCalledOnce();
    expect(review).not.toHaveBeenCalled();
    const file = new File(["x"], "export.sqlite");
    Object.defineProperty(file, "arrayBuffer", { value: async () => new Uint8Array([120]).buffer });
    fireEvent.change(input, { target: { files: [file] } });
    await screen.findByRole("button", { name: "Approve import" });
    expect(review).toHaveBeenCalledOnce();
    expect(review).toHaveBeenCalledWith(session, expect.objectContaining({
      action: "import", mode: "inspect", image: "eA==", root_id: row.root_id, generation: row.generation,
    }), expect.any(AbortSignal));
  } finally {
    nativeRuntime.mockReturnValue(true);
  }
});

it.each(["revoked", "mismatched"])("releases an accepted grant without writing after a %s export", async (failure) => {
  invoke.mockReset();
  nativeRuntime.mockReturnValue(true);
  const review = mount();
  fireEvent.input(screen.getByRole("textbox"), { target: { value: "notes" } });
  flush();
  await click("Review export");
  const accepted = await screen.findByRole("button", { name: "Approve export" });
  if (failure === "revoked") review.mockRejectedValueOnce(new Error("revoked"));
  else {
    const inspected = await review.mock.results[0]!.value;
    review.mockResolvedValueOnce({ ...inspected, digest: "e".repeat(64), image: "AAH/" });
  }
  invoke.mockResolvedValueOnce({ path: "/chosen", grant: "unused" }).mockResolvedValueOnce(undefined);
  fireEvent.click(accepted);
  await waitFor(() => expect(invoke).toHaveBeenLastCalledWith("discard_save_grant", { grant: "unused" }));
  expect(invoke.mock.calls.some(([method]) => method === "save_bytes")).toBe(false);
  expect(review).toHaveBeenCalledTimes(2);
});

it("shows the host's typed refusal reason and size limit when a review fails", async () => {
  const cases: Array<[DatabaseTransferReason, number | undefined, string]> = [
    ["too_large", 8 * 1024 * 1024, "8 MiB"],
    ["table_not_found", undefined, databaseTransferReasonCopy.table_not_found()],
    ["table_exists", undefined, databaseTransferReasonCopy.table_exists()],
    ["protected_table", undefined, databaseTransferReasonCopy.protected_table()],
    ["changed", undefined, databaseTransferReasonCopy.changed()],
    ["invalid_file", undefined, databaseTransferReasonCopy.invalid_file()],
    ["nothing_to_transfer", undefined, databaseTransferReasonCopy.nothing_to_transfer()],
    ["read_only", undefined, databaseTransferReasonCopy.read_only()],
    ["unavailable", undefined, databaseTransferReasonCopy.unavailable()],
  ];
  for (const [reason, limitBytes, want] of cases) {
    cleanup();
    const review = mount();
    const details: Record<string, unknown> = { reason };
    if (limitBytes !== undefined) details.limit_bytes = limitBytes;
    review.mockRejectedValueOnce(new LycaonApiError("the database transfer was refused", 409, "database_transfer_refused", { details }));
    fireEvent.input(screen.getByRole("textbox"), { target: { value: "big" } });
    flush();
    await click("Review export");
    await waitFor(() => expect(screen.getByRole("status").textContent).toContain(want));
  }
});

it.each(["toggle", "unmount"])("cancels an in-flight review when closing the panel via %s", async (mode) => {
  let seenSignal: AbortSignal | undefined;
  const review = vi.fn((_session: string, _req: DatabaseArchiveRequest, signal?: AbortSignal) => {
    seenSignal = signal;
    return new Promise<never>(() => {});
  });
  const client = stubClient({ reviewSessionDatabaseArchive: review });
  noteHostInfo(testHostInfo(), client);
  const key = requestKey(client, crypto.randomUUID(), session, row.root_id)!;
  const { unmount } = render(() => (
    <DatabaseArchiveActions requestKey={key} client={client} sessionId={session} row={row} />
  ));
  await click("Files and recovery");
  fireEvent.input(screen.getByRole("textbox"), { target: { value: "notes" } });
  flush();
  await click("Review export");
  await waitFor(() => expect(seenSignal).toBeDefined());
  expect(seenSignal?.aborted).toBe(false);
  if (mode === "toggle") {
    fireEvent.click(screen.getByRole("button", { name: "Files and recovery" }));
    flush();
  } else {
    unmount();
  }
  expect(seenSignal?.aborted).toBe(true);
});

it("re-approves an export after reconnect with apply mode and ignores a late first dialog", async () => {
  invoke.mockReset();
  nativeRuntime.mockReturnValue(true);
  const inspected = { generation: row.generation, source_generation: row.generation, digest: "d".repeat(64), tables: ["notes"], sources: [], partial: false, replaced_rows: 0, image: "" };
  const applied = { ...inspected, image: "AAH/" };
  let rejectFirstApply!: (err: Error) => void;
  const review1 = vi.fn()
    .mockResolvedValueOnce(inspected)
    .mockImplementationOnce(() => new Promise((_resolve, reject) => { rejectFirstApply = reject; }));
  const client1 = stubClient({ reviewSessionDatabaseArchive: review1 });
  noteHostInfo(testHostInfo(), client1);
  const key = requestKey(client1, crypto.randomUUID(), session, row.root_id)!;

  invoke.mockResolvedValueOnce({ path: "/chosen-1", grant: "first-grant" });

  const firstView = render(() => (
    <DatabaseArchiveActions requestKey={key} client={client1} sessionId={session} row={row} />
  ));
  await click("Files and recovery");
  fireEvent.input(screen.getByRole("textbox"), { target: { value: "notes" } });
  flush();
  await click("Review export");
  await screen.findByRole("button", { name: "Approve export" });
  await click("Approve export");
  await waitFor(() => expect(review1).toHaveBeenCalledTimes(2));

  // Reconnect with a new client while the first export request is still in flight.
  firstView.unmount();
  const review2 = vi.fn().mockResolvedValueOnce(applied);
  const client2 = stubClient({ reviewSessionDatabaseArchive: review2 });
  noteHostInfo(testHostInfo(), client2);
  render(() => (
    <DatabaseArchiveActions requestKey={key} client={client2} sessionId={session} row={row} />
  ));

  const approveAgain = await screen.findByRole("button", { name: "Approve export" });
  expect(approveAgain.hasAttribute("disabled")).toBe(false);

  const original = Blob.prototype.arrayBuffer;
  Blob.prototype.arrayBuffer = async () => new Uint8Array([0, 1, 255]).buffer;
  try {
    invoke
      .mockResolvedValueOnce({ path: "/chosen-2", grant: "second-only" })
      .mockResolvedValueOnce(undefined)
      .mockResolvedValueOnce(undefined);
    fireEvent.click(approveAgain);
    await waitFor(() => expect(review2).toHaveBeenCalledTimes(1));
    expect(review2).toHaveBeenCalledWith(session, expect.objectContaining({
      action: "export", mode: "apply", digest: "d".repeat(64),
    }));
    await waitFor(() => expect(screen.getByRole("status").textContent).toBe("SQLite file sent to the chosen destination."));

    // A late-ending first export must not overwrite the second export's state.
    rejectFirstApply(new Error("old connection closed"));
    await Promise.resolve();
    await Promise.resolve();
    expect(screen.getByRole("status").textContent).toBe("SQLite file sent to the chosen destination.");
  } finally {
    Blob.prototype.arrayBuffer = original;
  }
});

it("reports local native picker refusals without claiming the host could not be reached", async () => {
  invoke.mockReset();
  nativeRuntime.mockReturnValue(true);
  const review = mount();
  // First: native reader returns structured too_large error.
  invoke
    .mockResolvedValueOnce({ path: "/tmp/huge.sqlite", grant: "g-large" })
    .mockRejectedValueOnce({ code: "too_large", message: "Selected file exceeds the 8388608 byte limit", limit_bytes: 8388608 });
  await click("Review import");
  await waitFor(() => expect(screen.getByRole("status").textContent).toContain("8 MiB"));
  expect(screen.getByRole("status").textContent).not.toContain("Could not reach the host");
  expect(review).not.toHaveBeenCalled();

  // Second: native reader fails locally for another reason.
  invoke
    .mockResolvedValueOnce({ path: "/tmp/unreadable.sqlite", grant: "g-bad" })
    .mockRejectedValueOnce({ code: "read_failed", message: "Could not open selected file: EACCES" });
  await click("Review import");
  await waitFor(() => expect(screen.getByRole("status").textContent).toContain("Could not read the chosen file"));
  expect(screen.getByRole("status").textContent).not.toContain("Could not reach the host");
  expect(review).not.toHaveBeenCalled();
});
