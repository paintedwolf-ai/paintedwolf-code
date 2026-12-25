import { createSignal, flush } from "solid-js";
import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { afterEach, expect, it, onTestFinished, vi } from "vitest";
import { LycaonApiError } from "../../api/http.ts";
import type { DatabaseArchiveRequest, DatabaseGap, DatabaseGapReason, DatabasePlan, DatabaseReviewResult, SessionDatabase } from "../../api/types.ts";
import { installLiveRegionBridge } from "../../platform/desktop/live-region-bridge.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { noteHostInfo } from "../../platform/connection/host-identity.ts";
import { testHostInfo } from "../../platform/connection/host-identity-test.ts";
import { SessionDatabasesPanel } from "./SessionDatabasesPanel.tsx";

afterEach(cleanup);

const projectId = "1dd5c389-3595-4cdb-ab67-3d08834aa6a9";
const sessionId = "ac3ef519-145d-4d44-9be5-27fe293614ce";
const rootId = "bcb12cca-7aa0-4a6b-bc6f-f75b4b3cb190";
const plan: DatabasePlan = { proposal_id: "a".repeat(64), digest: "b".repeat(64), operation: "rename", state: "ready", reason: "", files: 1, impacts: [], generation: 0, parameter_count: 0 };
const row: SessionDatabase = {
  name: "app.db", root_id: rootId, label: "App", generation: 3, bytes: 512,
  partial: false, read_only: false, last_commit: "", plans: [plan],
};
const preview: DatabaseReviewResult = { plan, changes: [{
  root_id: rootId, path: "app.go", operation: "write", before: "X", after: "Y", before_bytes: 1, after_bytes: 1,
}] };

function mount(read: () => Promise<DatabaseReviewResult>) {
  const [revision, setRevision] = createSignal("initial");
  const review = vi.fn(read);
  const list = vi.fn(async () => ({ entries: [row], coverage: { gaps: [] as DatabaseGap[] } }));
  const client = stubClient({ listSessionDatabases: list, reviewSessionDatabase: review });
  render(() => <SessionDatabasesPanel client={client} projectId={projectId} sessionId={sessionId} revision={revision()} review />);
  fireEvent.click(screen.getByRole("button", { name: "Database reviews" }));
  return { setRevision, review, list };
}
const click = async (name: string) => fireEvent.click(await screen.findByRole("button", { name }));

it.each(["failed", "partial"])("keeps a %s disposition visible after refresh", async (state) => {
  const announce = vi.fn();
  onTestFinished(installLiveRegionBridge(document.body, announce));
  const { review, list } = mount(async () => preview);
  await click("Review source changes");
  await screen.findByRole("button", { name: /View diff/ });
  expect(review).toHaveBeenCalledTimes(1);
  review.mockResolvedValueOnce({ plan: { ...plan, state }, changes: [] });
  await click("Apply source changes");
  await waitFor(() => expect(list).toHaveBeenCalledTimes(2));
  expect(review).toHaveBeenLastCalledWith(sessionId, { root_id: row.root_id, proposal_id: plan.proposal_id, digest: plan.digest, action: "apply" });
  const status = screen.getByRole("status");
  await waitFor(() => expect(announce).toHaveBeenCalledWith(status.textContent, "polite"));
  expect(status.textContent).toMatch(state === "partial" ? /may have applied/ : /failed/);
});

it("drops an obsolete inspect response across a root or policy transition", async () => {
  let resolve!: (value: DatabaseReviewResult) => void;
  const request = new Promise<DatabaseReviewResult>((accept) => { resolve = accept; });
  const { setRevision, review, list } = mount(() => request);
  await click("Review source changes");
  list.mockResolvedValueOnce({ entries: [], coverage: { gaps: [] } });
  setRevision("hidden");
  flush();
  resolve(preview);
  await screen.findByText("No available databases");
  expect(screen.queryByRole("button", { name: "Apply source changes" })).toBeNull();
  expect(screen.queryByText("app.db")).toBeNull();
  expect(review).toHaveBeenCalledTimes(1);
});

it.each([["Authorize one retry", "authorize"], ["Decline", "decline"]])("binds %s to the displayed SQL challenge", async (button, action) => {
  const sql = { ...plan, operation: "SQL", state: "approval", reason: "DROP TABLE secret_sql :secret_binding", files: 0, generation: row.generation, parameter_count: 1, impacts: [{ table: "work", effect: "drop table", existing_rows: 6 }] };
  const review = vi.fn(async () => ({ plan: { ...sql, state: "settled" }, changes: [] }));
  const list = vi.fn(async () => ({ entries: [{ ...row, plans: [sql] }], coverage: { gaps: [] } }));
  const client = stubClient({ listSessionDatabases: list, reviewSessionDatabase: review });
  render(() => <SessionDatabasesPanel client={client} projectId={projectId} sessionId={sessionId} revision="1" review />);
  await click("Database reviews");
  await screen.findByText("work");
  expect(document.body.textContent).not.toMatch(/secret_sql|secret_binding/);
  expect(document.body.textContent).toContain("drop table");
  expect(document.body.textContent).toContain("Existing rows 6");
  expect(screen.queryByRole("button", { name: "Apply source changes" })).toBeNull();
  expect(review).not.toHaveBeenCalled();
  await click(button);
  await waitFor(() => expect(list).toHaveBeenCalledTimes(2));
  expect(review).toHaveBeenCalledWith(sessionId, { root_id: row.root_id, proposal_id: sql.proposal_id, digest: sql.digest, action });
});

it("announces changes from the active database owner and prioritizes lost access", async () => {
  const announce = vi.fn();
  onTestFinished(installLiveRegionBridge(document.body, announce));
  const list = vi.fn(async () => ({ entries: [row], coverage: { gaps: [] as DatabaseGap[] } }));
  const client = stubClient({
    listSessionDatabases: list,
    listSessionInvestigations: async () => ({ offers: [], coverage: { gaps: [] } }),
    reviewSessionDatabaseArchive: async () => { throw new Error("changed"); },
  });
  noteHostInfo(testHostInfo(), client);
  render(() => <SessionDatabasesPanel client={client} projectId={projectId} sessionId={sessionId} revision="active" review={false} />);
  await click("Databases");
  await click("Files and recovery");
  await screen.findByRole("button", { name: "Review recovery" });
  for (const name of ["Review recovery", "Review worker tables"]) {
    announce.mockClear();
    await click(name);
    await waitFor(() => expect(announce).toHaveBeenCalledTimes(1));
    const [text, politeness] = announce.mock.calls[0]!;
    expect(politeness).toBe("polite");
    expect(text).toBeTruthy();
    expect(screen.getAllByRole("status").filter((node) => node.textContent === text)).toHaveLength(1);
  }
  announce.mockClear();
  list.mockRejectedValueOnce(new Error("revoked"));
  await click("Refresh");
  const alert = await screen.findByRole("alert");
  await waitFor(() => expect(announce).toHaveBeenCalledWith(alert.textContent, "assertive"));
  expect(screen.queryByText(row.name)).toBeNull();
});

it.each<DatabaseGapReason>(["recovery", "limit", "busy", "unavailable"])("shows databases it could not read beside the ones it could (%s)", async (reason) => {
  const gap = { root_id: crypto.randomUUID(), name: "other.db", label: "Other", scope: "database", reason } as const;
  const workerGap = { worker: "Mapper", reason };
  const list = vi.fn(async () => ({ entries: [row], coverage: { gaps: [gap] as DatabaseGap[] } }));
  const client = stubClient({
    listSessionDatabases: list,
    listSessionInvestigations: async () => ({ offers: [], coverage: { gaps: [workerGap] } }),
  });
  noteHostInfo(testHostInfo(), client);
  render(() => <SessionDatabasesPanel client={client} projectId={projectId} sessionId={sessionId} revision="1" review={false} />);
  await click("Databases");
  await screen.findByText(gap.name);
  expect(screen.getByText(row.name)).toBeTruthy();
  await click("Review worker tables");
  await screen.findByText(workerGap.worker);
  list.mockResolvedValueOnce({ entries: [], coverage: { gaps: [gap] } });
  await click("Refresh");
  await waitFor(() => expect(screen.queryByText(row.name)).toBeNull());
  expect(screen.getByText(gap.name)).toBeTruthy();
  expect(screen.queryByText("No available databases")).toBeNull();
});

function mountArchive() {
  const [session, setSession] = createSignal(sessionId);
  let listed: SessionDatabase = { ...row, plans: [] };
  const archive = vi.fn(async (_session: string, request: DatabaseArchiveRequest) => ({
    generation: request.mode === "inspect" ? request.generation : request.generation + 1,
    source_generation: 1, digest: "d".repeat(64), tables: ["notes"], sources: ["app.db · files"],
    partial: false, replaced_rows: 1, image: "",
  }));
  const client = stubClient({
    listSessionDatabases: async () => ({ entries: [{ ...listed }], coverage: { gaps: [] } }),
    reviewSessionDatabaseArchive: archive,
  });
  noteHostInfo(testHostInfo(), client);
  const project = crypto.randomUUID();
  render(() => <SessionDatabasesPanel client={client} projectId={project} sessionId={session()} revision="1" review={false} />);
  const refresh = async (change: Partial<SessionDatabase> = {}, next = sessionId) => {
    listed = { ...listed, ...change };
    setSession(next);
    flush();
    await click("Refresh");
    await screen.findByText(listed.name);
  };
  return { archive, refresh };
}

it("keeps an archive review and its operation across refreshes of the reviewed database", async () => {
  const { archive, refresh } = mountArchive();
  await click("Databases");
  await click("Files and recovery");
  await click("Review recovery");
  await screen.findByRole("button", { name: "Approve restore" });
  await refresh();
  const reviewed = archive.mock.calls[0]![1];
  archive.mockRejectedValueOnce(new Error("reply lost"));
  await click("Approve restore");
  await screen.findByRole("button", { name: "Check transfer receipt" });
  expect(archive.mock.calls[1]).toEqual([sessionId, { ...reviewed, mode: "apply", digest: "d".repeat(64) }]);
  // The commit may have landed, so the database can come back changed.
  await refresh({ generation: row.generation + 1, name: "renamed.db" });
  expect(screen.queryByRole("button", { name: /Approve/ })).toBeNull();
  screen.getByText(`restore · ${row.name}`, { exact: false });
  archive.mockRejectedValueOnce(new Error("reply lost"));
  await click("Check transfer receipt");
  await waitFor(() => expect(archive).toHaveBeenCalledTimes(3));
  await refresh();
  screen.getByText(`restore · ${row.name}`, { exact: false });
  await click("Check transfer receipt");
  await waitFor(() => expect(archive).toHaveBeenCalledTimes(4));
  expect(archive.mock.calls[3]).toEqual([sessionId, { ...reviewed, mode: "check", digest: "d".repeat(64), image: "" }]);
  await screen.findByRole("button", { name: "Review recovery" });
  await refresh();
  expect(screen.queryByRole("button", { name: "Check transfer receipt" })).toBeNull();
});

it("says how a recovery ended until the person has read the list again", async () => {
  const { refresh } = mountArchive();
  await click("Databases");
  await click("Files and recovery");
  await click("Review recovery");
  await click("Approve restore");
  const saved = `Committed at generation ${row.generation + 1}.`;
  await screen.findByText(new RegExp(`^${saved} Refresh`));
  await refresh({ generation: row.generation + 1 });
  expect(screen.queryByText(new RegExp(`^${saved}`))).toBeNull();
});

it("keeps what became of a recovery in sight while the chat can only read", async () => {
  const { archive, refresh } = mountArchive();
  await click("Databases");
  await click("Files and recovery");
  await click("Review recovery");
  let lose!: (error: Error) => void;
  archive.mockImplementationOnce(() => new Promise((_resolve, reject) => { lose = reject; }));
  await click("Approve restore");
  const standing = () => screen.getAllByRole("status").map((node) => node.textContent).join("");
  const running = (await screen.findByRole("button", { name: /…$/ })).textContent!;
  await refresh({ read_only: true });
  await waitFor(() => expect(standing()).toBe(running));
  lose(new Error("reply lost"));
  await waitFor(() => expect(standing()).toMatch(/can be checked/));
  expect(screen.queryByRole("button", { name: /Check transfer|Review recovery/ })).toBeNull();
  await refresh({ read_only: false });
  await click("Check transfer receipt");
  await waitFor(() => expect(standing()).toMatch(/^Committed at/));
});

it.each<[string, Partial<SessionDatabase>, string]>([
  ["changed", { generation: row.generation + 1 }, sessionId],
  ["replaced", { root_id: crypto.randomUUID() }, sessionId],
  ["opened from another chat", {}, crypto.randomUUID()],
])("requires a fresh archive review once the database is %s", async (_change, change, session) => {
  const { archive, refresh } = mountArchive();
  await click("Databases");
  await click("Files and recovery");
  await click("Review recovery");
  await screen.findByRole("button", { name: "Approve restore" });
  await refresh(change, session);
  expect(screen.queryByRole("button", { name: /Approve|Check transfer/ })).toBeNull();
  expect(archive).toHaveBeenCalledTimes(1);
  if (!screen.queryByRole("button", { name: "Review recovery" })) await click("Files and recovery");
  await click("Review recovery");
  await screen.findByRole("button", { name: "Approve restore" });
  expect(archive.mock.calls[1]![0]).toBe(session);
  expect(archive.mock.calls[1]![1]).toMatchObject({ generation: change.generation ?? row.generation, root_id: change.root_id ?? rootId });
  expect(archive.mock.calls[1]![1].operation_id).not.toBe(archive.mock.calls[0]![1].operation_id);
});

it.each([
  [new LycaonApiError("The proposal cannot change this file yet.", 409, "database_source_refused"), /cannot change this file yet/],
  [new Error("offline"), /Refresh before continuing/],
])("gives the reason a review could not be opened", async (failure, reason) => {
  const { review } = mount(async () => preview);
  review.mockRejectedValueOnce(failure);
  await click("Review source changes");
  expect((await screen.findByRole("alert")).textContent).toMatch(reason);
});
