import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { flush } from "solid-js";
import { afterEach, expect, it, vi } from "vitest";
import type { DatabaseArchiveRequest, SessionDatabase } from "../../api/types.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { LycaonApiError } from "../../api/http.ts";
import { DatabaseArchiveActions } from "./DatabaseArchiveActions.tsx";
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
  await screen.findByRole("button", { name: "Check transfer receipt" });
  expect(screen.queryByRole("button", { name: "Dismiss review" })).toBeNull();
  // Closing the form only closes the form; the open request stays.
  await click("Files and recovery");
  flush();
  expect(sectionOpen()).toBe(false);
  await click("Files and recovery");
  flush();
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
    }));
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
