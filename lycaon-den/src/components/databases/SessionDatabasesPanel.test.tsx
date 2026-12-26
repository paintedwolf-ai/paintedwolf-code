import { createSignal, flush } from "solid-js";
import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { afterEach, expect, it, onTestFinished, vi } from "vitest";
import { LycaonApiError } from "../../api/http.ts";
import type {
  DatabaseArchiveRequest, DatabaseGap, DatabaseGapReason, DatabasePlan, DatabaseReviewAction, DatabaseReviewResult, DatabaseReviewState,
  SessionDatabase,
} from "../../api/types.ts";
import {
  DATABASE_FILE_RESULT, DATABASE_REVIEW_OPERATION, DATABASE_REVIEW_REASON, DATABASE_REVIEW_STATE, DATABASE_WRITE_EFFECT,
} from "../../api/vocab.generated.ts";
import { installLiveRegionBridge } from "../../platform/desktop/live-region-bridge.ts";
import { registerApprovalRevealSink } from "../../chat/checkpoint/approval-reveal.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { noteHostInfo } from "../../platform/connection/host-identity.ts";
import { testHostInfo } from "../../platform/connection/host-identity-test.ts";
import { databaseReviewCopy, databaseReviewNextStep, databaseReviewReasonCopy } from "./database-review-copy.ts";
import { SessionDatabasesPanel } from "./SessionDatabasesPanel.tsx";

afterEach(cleanup);

const projectId = "1dd5c389-3595-4cdb-ab67-3d08834aa6a9";
const sessionId = "ac3ef519-145d-4d44-9be5-27fe293614ce";
const rootId = "bcb12cca-7aa0-4a6b-bc6f-f75b4b3cb190";
const plan: DatabasePlan = { proposal_id: "a".repeat(64), digest: "b".repeat(64), operation: "rename", state: "ready", files: 1, impacts: [], generation: 0, parameter_count: 0, allowed_actions: ["inspect", "apply", "cancel"] };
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

it.each(["failed", "unconfirmed"] as const)("keeps a %s disposition visible after refresh", async (state) => {
  const announce = vi.fn();
  onTestFinished(installLiveRegionBridge(document.body, announce));
  const { review, list } = mount(async () => preview);
  await click("Review source changes");
  await screen.findByRole("button", { name: /View diff/ });
  expect(review).toHaveBeenCalledTimes(1);
  review.mockResolvedValueOnce({ plan: { ...plan, state, allowed_actions: [] }, changes: [] });
  await click("Apply source changes");
  await waitFor(() => expect(list).toHaveBeenCalledTimes(2));
  expect(review).toHaveBeenLastCalledWith(sessionId, { root_id: row.root_id, proposal_id: plan.proposal_id, digest: plan.digest, action: "apply" });
  const status = screen.getByRole("status");
  await waitFor(() => expect(announce).toHaveBeenCalledWith(status.textContent, "polite"));
  expect(status.textContent).toMatch(state === "unconfirmed" ? /may have applied/ : /failed/);
});

it("shows that a proposal ended when its review finds changed files", async () => {
  const ended: DatabasePlan = { ...plan, state: "failed", reason: "source_changed", allowed_actions: [] };
  const { review, list } = mount(async () => ({ plan: ended, changes: [] }));
  await screen.findByRole("button", { name: "Review source changes" });
  list.mockResolvedValueOnce({ entries: [{ ...row, plans: [ended] }], coverage: { gaps: [] } });
  await click("Review source changes");
  await waitFor(() => expect(screen.getByRole("status").textContent).toBe(databaseReviewCopy(ended)));
  await waitFor(() => expect(screen.queryByRole("button", { name: "Review source changes" })).toBeNull());
  expect(screen.queryByRole("button", { name: "Apply source changes" })).toBeNull();
  expect(screen.queryByRole("alert")).toBeNull();
  expect(review).toHaveBeenCalledTimes(1);
});

it("names what became of each file", async () => {
  const outcomes = Object.values(DATABASE_FILE_RESULT).flatMap((result) =>
    [1, 2].map((n) => ({ path: `src/${result}${n}.go`, result })));
  const ended: DatabasePlan = { ...plan, state: "partial", outcomes, allowed_actions: [] };
  const { review, list } = mount(async () => preview);
  await click("Review source changes");
  await screen.findByRole("button", { name: /View diff/ });
  list.mockResolvedValueOnce({ entries: [{ ...row, plans: [ended] }], coverage: { gaps: [] } });
  review.mockResolvedValueOnce({ plan: ended, changes: [] });
  await click("Apply source changes");
  await waitFor(() => expect(screen.getByRole("status").textContent).toBe(databaseReviewCopy(ended)));
  const groups = databaseReviewCopy(ended).split(". ").filter((part) => part.includes("src/"));
  expect(groups.map((group) => group.match(/src\/[a-z_]+\d\.go/g))).toEqual(
    Object.values(DATABASE_FILE_RESULT).map((result) => [1, 2].map((n) => `src/${result}${n}.go`)));
});

it("shows how far a proposal came when its result may be saved", async () => {
  const { review, list } = mount(async () => preview);
  await click("Review source changes");
  await screen.findByRole("button", { name: /View diff/ });
  list.mockResolvedValueOnce({ entries: [{ ...row, plans: [{ ...plan, state: "applying", allowed_actions: ["reconcile"] }] }], coverage: { gaps: [] } });
  review.mockRejectedValueOnce(new LycaonApiError("The result is not known.", 503, "database_commit_unconfirmed"));
  await click("Apply source changes");
  await screen.findByRole("button", { name: "Check file history" });
  expect(screen.getByRole("alert").textContent).toBe("The result is not known.");
  expect(screen.queryByRole("button", { name: "Apply source changes" })).toBeNull();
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
  const sql: DatabasePlan = {
    ...plan, operation: "sql", state: "awaiting_approval", files: 0, generation: row.generation, parameter_count: 1,
    impacts: [{ table: "work", effect: "drop_table", existing_rows: 6 }], allowed_actions: ["authorize", "decline"],
  };
  const review = vi.fn(async () => ({ plan: { ...sql, state: action === "decline" ? "declined" as const : "authorized" as const, allowed_actions: [] }, changes: [] }));
  const list = vi.fn(async () => ({ entries: [{ ...row, plans: [sql] }], coverage: { gaps: [] } }));
  const client = stubClient({ listSessionDatabases: list, reviewSessionDatabase: review });
  render(() => <SessionDatabasesPanel client={client} projectId={projectId} sessionId={sessionId} revision="1" review />);
  await click("Database reviews");
  await screen.findByText("work");
  expect(document.body.textContent).toContain("Existing rows 6");
  expect(screen.queryByRole("button", { name: "Apply source changes" })).toBeNull();
  expect(review).not.toHaveBeenCalled();
  await click(button);
  await waitFor(() => expect(list).toHaveBeenCalledTimes(2));
  expect(review).toHaveBeenCalledWith(sessionId, { root_id: row.root_id, proposal_id: sql.proposal_id, digest: sql.digest, action });
});

it.each<[DatabaseReviewAction, string]>([
  ["inspect", "Review source changes"], ["cancel", "Cancel"], ["reconcile", "Check file history"],
  ["authorize", "Authorize one retry"], ["decline", "Decline"],
])("shows the control for %s only when the host offers it", async (action, button) => {
  const plans: DatabasePlan[] = [
    { ...plan, allowed_actions: [] },
    { ...plan, operation: "sql", state: "awaiting_approval", generation: row.generation, allowed_actions: [] },
  ];
  const shown = async (allowed: DatabaseReviewAction[]) => {
    const list = vi.fn(async () => ({ entries: [{ ...row, plans: plans.map((item) => ({ ...item, allowed_actions: allowed })) }], coverage: { gaps: [] } }));
    const client = stubClient({ listSessionDatabases: list });
    render(() => <SessionDatabasesPanel client={client} projectId={projectId} sessionId={sessionId} revision="1" review />);
    await click("Database reviews");
    await screen.findByText(row.name);
    const names = screen.queryAllByRole("button").map((node) => node.textContent);
    cleanup();
    return names;
  };
  expect(await shown([])).not.toContain(button);
  const offered = await shown([action]);
  expect(offered.filter((name) => name === button)).toHaveLength(plans.length);
  expect(offered).toHaveLength((await shown([])).length + plans.length);
});

it("words every value of a proposal", async () => {
  const items: DatabasePlan[] = [
    ...Object.values(DATABASE_REVIEW_OPERATION).map((operation) => ({ ...plan, operation })),
    ...Object.values(DATABASE_REVIEW_STATE).map((state) => ({ ...plan, state })),
    ...Object.values(DATABASE_REVIEW_REASON).map((reason) => ({ ...plan, state: "refused" as const, reason })),
    { ...plan, operation: "sql", impacts: Object.values(DATABASE_WRITE_EFFECT).map((effect) => ({ table: "work", effect, existing_rows: 1 })) },
  ];
  const list = vi.fn(async () => ({ entries: [{ ...row, plans: items }], coverage: { gaps: [] } }));
  const client = stubClient({ listSessionDatabases: list });
  render(() => <SessionDatabasesPanel client={client} projectId={projectId} sessionId={sessionId} revision="1" review />);
  await click("Database reviews");
  await screen.findByText(row.name);
  expect(document.body.textContent).not.toMatch(/[a-z]_[a-z]|undefined/);
});

// The host offers these at most. A reader who may decide less is offered none.
const offered: Record<DatabaseReviewState, DatabaseReviewAction[]> = {
  pending: ["cancel"], refused: [], canceled: [], applied: [], failed: [], authorized: [], declined: [],
  ready: ["inspect", "apply", "cancel"], applying: ["reconcile"], partial: [], unconfirmed: ["reconcile"], awaiting_approval: ["authorize", "decline"],
};

it("advises only what a proposal in its state still accepts, whatever the reason", () => {
  const applies = databaseReviewNextStep({ state: "ready", allowed_actions: offered.ready });
  const checks = databaseReviewNextStep({ state: "unconfirmed", allowed_actions: offered.unconfirmed });
  const asks = databaseReviewNextStep({ state: "refused", allowed_actions: [] });
  const waits = databaseReviewNextStep({ state: "pending", allowed_actions: offered.pending });
  expect(new Set([applies, checks, asks, waits, ""]).size).toBe(5);
  for (const state of Object.values(DATABASE_REVIEW_STATE)) {
    for (const actions of [offered[state], []]) {
      const plain = databaseReviewCopy({ state, allowed_actions: actions });
      const step = databaseReviewNextStep({ state, allowed_actions: actions });
      expect(step === applies, state).toBe(actions.includes("apply"));
      expect(step === checks, state).toBe(actions.includes("reconcile"));
      expect(step === waits, state).toBe(state === "pending");
      expect(step === asks, state).toBe(["refused", "partial", "failed"].includes(state));
      expect(plain.endsWith(step)).toBe(true);
      for (const reason of Object.values(DATABASE_REVIEW_REASON)) {
        // The reason adds its fact and leaves the advice as it is.
        const why = databaseReviewReasonCopy[reason];
        expect(why.split(". "), reason).toHaveLength(1);
        expect(databaseReviewCopy({ state, reason, allowed_actions: actions })).toBe(
          [plain.slice(0, plain.length - step.length).trim(), why, step].filter(Boolean).join(" "));
      }
    }
  }
  // Its command left the chat, so the changes can no longer be applied.
  expect(databaseReviewNextStep({ state: "ready", allowed_actions: ["cancel"] })).toBe(asks);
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
  [new LycaonApiError("diagnostic", 409, "database_source_refused", { details: { reason: "destination_read_only" } }), `${databaseReviewReasonCopy.destination_read_only} The proposal stays open. ${databaseReviewNextStep(plan)}`],
  [new LycaonApiError("The database is busy.", 409, "database_busy"), "The database is busy."],
  [new Error("offline"), "Refresh before continuing"],
])("gives the reason a review could not be opened", async (failure, reason) => {
  const { review } = mount(async () => preview);
  review.mockRejectedValueOnce(failure);
  await click("Review source changes");
  expect((await screen.findByRole("alert")).textContent).toContain(reason);
});

it("marks incomplete generations in the list, archive review, worker offer, and receipts across reconnect", async () => {
  Element.prototype.scrollIntoView = vi.fn();
  const completeRoot = "11111111-1111-4111-8111-111111111111";
  const partialRoot = "22222222-2222-4222-8222-222222222222";
  const makeClient = () => {
    const c = stubClient({
      listSessionDatabases: async () => ({
        entries: [
          { ...row, root_id: completeRoot, name: "complete.db", label: "Complete", generation: 1, partial: false, plans: [] },
          { ...row, root_id: partialRoot, name: "partial.db", label: "Partial", generation: 3, partial: true, plans: [] },
        ],
        coverage: { gaps: [] },
      }),
      reviewSessionDatabaseArchive: async (_session: string, req: DatabaseArchiveRequest) => {
        if (req.mode === "inspect" && req.action === "export") {
          return {
            generation: 3, source_generation: 2, digest: "e".repeat(64),
            tables: ["work"], sources: ["src"], replaced_rows: 0, partial: true, image: "",
          };
        }
        if (req.mode === "inspect" && req.action === "restore") {
          return {
            generation: 3, source_generation: 0, digest: "r".repeat(64),
            tables: ["work"], sources: ["src"], replaced_rows: 4, partial: true, image: "",
          };
        }
        return {
          generation: 4, source_generation: 0, digest: req.digest,
          tables: ["work"], sources: ["src"], replaced_rows: 0, partial: true, image: "",
        };
      },
      listSessionInvestigations: async () => ({
        offers: [{
          owner: "a".repeat(64), digest: "d".repeat(64), worker: "Worker", round: 2,
          table: "findings", adopt: true, source_generation: 2, destination_generation: 3, partial: true,
        }],
        coverage: { gaps: [] },
      }),
      transferSessionInvestigation: async () => ({ generation: 5, partial: true }),
    });
    noteHostInfo(testHostInfo(), c);
    return c;
  };
  const [recipient, setRecipient] = createSignal(makeClient());
  render(() => <SessionDatabasesPanel client={recipient()} projectId={projectId} sessionId={sessionId} revision="1" review={false} />);
  fireEvent.click(screen.getByRole("button", { name: "Databases" }));

  const completeLine = await screen.findByText(/Generation 1/);
  expect(completeLine.textContent).not.toContain("Incomplete inputs");
  const partialLine = await screen.findByText(/Generation 3/);
  expect(partialLine.textContent).toContain("Generation 3 · Incomplete inputs");

  const archiveButtons = screen.getAllByRole("button", { name: "Files and recovery" });
  fireEvent.click(archiveButtons[1]!);
  flush();
  fireEvent.input(await screen.findByRole("textbox", { name: "Table to export" }), { target: { value: "work" } });
  flush();
  fireEvent.click(screen.getByRole("button", { name: "Review export" }));
  expect((await screen.findByText(/Inputs src/)).textContent).toContain("at generation 2 · Incomplete inputs");
  fireEvent.click(screen.getByRole("button", { name: "Dismiss review" }));
  flush();

  fireEvent.click(await screen.findByRole("button", { name: "Review recovery" }));
  expect((await screen.findByText(/restore · partial\.db/)).textContent).toContain("generation 3 · Incomplete inputs");
  fireEvent.click(screen.getByRole("button", { name: "Approve restore" }));
  await waitFor(() => {
    expect(screen.getByText(/Committed at generation 4 · Incomplete inputs\./)).toBeTruthy();
  });

  const workerButtons = screen.getAllByRole("button", { name: "Review worker tables" });
  fireEvent.click(workerButtons[1]!);
  const picker = await screen.findByRole("button", { name: "Worker table" });
  fireEvent.click(picker);
  flush();
  const option = screen.getByRole("option", { name: /findings/ });
  expect(option.textContent).toContain("Generation 2 · Incomplete inputs");
  fireEvent.click(option);
  flush();
  expect(screen.getByText(/Copy findings from Worker/).textContent).toContain("at generation 2 · Incomplete inputs");
  fireEvent.click(screen.getByRole("button", { name: "Create table" }));
  await waitFor(() => {
    expect(screen.getByText("Copied at generation 5 · Incomplete inputs.")).toBeTruthy();
  });

  // Reconnecting with a fresh client on the same host preserves the receipt wording.
  setRecipient(makeClient());
  flush();
  await waitFor(() => {
    expect(screen.getByText(/Committed at generation 4 · Incomplete inputs\./)).toBeTruthy();
    expect(screen.getByText("Copied at generation 5 · Incomplete inputs.")).toBeTruthy();
  });
});

it("shows each pending statement alongside its own command and authorizes only the selected change", async () => {
  const sink = vi.fn();
  onTestFinished(registerApprovalRevealSink(sink));
  const first: DatabasePlan = {
    proposal_id: "1".repeat(64), digest: "a".repeat(64), operation: "sql", state: "awaiting_approval",
    files: 0, generation: row.generation, parameter_count: 1,
    session_id: sessionId, message_id: "msg-1", tool_call_id: "call-1",
    statement: "DELETE FROM work WHERE id = 1",
    impacts: [{ table: "work", effect: "delete_filtered", existing_rows: 10 }],
    allowed_actions: ["authorize", "decline"],
  };
  const second: DatabasePlan = {
    proposal_id: "2".repeat(64), digest: "b".repeat(64), operation: "sql", state: "awaiting_approval",
    files: 0, generation: row.generation, parameter_count: 1,
    session_id: "worker-session-1", message_id: "msg-2", tool_call_id: "call-2",
    statement: "DELETE FROM work WHERE id = 2",
    impacts: [{ table: "work", effect: "delete_filtered", existing_rows: 10 }],
    allowed_actions: ["authorize", "decline"],
  };
  const review = vi.fn(async () => ({ plan: { ...first, state: "authorized" as const, allowed_actions: [] }, changes: [] }));
  const client = stubClient({
    listSessionDatabases: async () => ({ entries: [{ ...row, plans: [first, second] }], coverage: { gaps: [] } }),
    reviewSessionDatabase: review,
  });
  render(() => <SessionDatabasesPanel client={client} projectId={projectId} sessionId={sessionId} revision="1" review />);
  fireEvent.click(screen.getByRole("button", { name: "Database reviews" }));

  const showButtons = await screen.findAllByRole("button", { name: "Show command" });
  expect(showButtons).toHaveLength(2);
  fireEvent.click(showButtons[0]!);
  expect(sink).toHaveBeenNthCalledWith(1, { toolCallId: "call-1", sessionId });
  fireEvent.click(showButtons[1]!);
  expect(sink).toHaveBeenNthCalledWith(2, { toolCallId: "call-2", sessionId: "worker-session-1" });

  const statements = screen.getAllByRole("region", { name: "SQL statement" });
  expect(statements.map((region) => region.textContent)).toEqual([first.statement, second.statement]);

  const authorizeButtons = screen.getAllByRole("button", { name: "Authorize one retry" });
  fireEvent.click(authorizeButtons[0]!);
  await waitFor(() => expect(review).toHaveBeenCalledTimes(1));
  expect(review).toHaveBeenCalledWith(sessionId, {
    root_id: row.root_id,
    proposal_id: first.proposal_id,
    digest: first.digest,
    action: "authorize",
  });
});
