import { render, waitFor } from "@solidjs/testing-library";
import { For } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { CitationGrounding, Message, WorkerHistoryResponse, WorkerTask } from "../../api/types.ts";
import { createTranscriptDisplayProjector } from "../../chat/transcript/projection/transcript-display-projection.ts";
import type { DisplayTranscriptItem } from "../../chat/transcript/projection/transcript-item-model.ts";
import { acceptedReport, asWorkerChildSession, transcriptCatalog } from "../../chat/transcript/test/transcript-catalog.ts";
import { sessionWorkers } from "../../chat/actions/chat-actions.ts";
import { normalizeWorkerEvent } from "../../chat/worker/workers-model.ts";
import { hydrateWorkerTranscripts } from "../../chat/worker/worker-transcript.ts";
import { loadWorkerTranscriptPage } from "../../chat/worker/worker-transcript-load-more.ts";
import { setLycaonClientForTest } from "../../platform/connection/app-connection.ts";
import { createAppStore } from "../../store/app-state.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { TranscriptItemRow } from "../transcript/TranscriptItemRow.tsx";
import { WorkerTranscript } from "./WorkerTranscript.tsx";

/** Which row component drew which item, and what it was handed. */
const drawn = vi.hoisted(() => [] as { component: string; key: string; props: Record<string, unknown> }[]);

/** A row stand-in that records what it was handed, outside tracking, and draws nothing. */
async function recorder<P extends Record<string, unknown>>(component: string, key: (props: P) => string | undefined) {
  const { untrack } = await import("solid-js");
  return (props: P) => {
    untrack(() => drawn.push({ component, key: key(props) ?? "", props }));
    return null;
  };
}

vi.mock("../transcript/AssistantChatTurn.tsx", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../transcript/AssistantChatTurn.tsx")>();
  const { untrack } = await import("solid-js");
  return {
    AssistantChatTurn: (props: Parameters<typeof actual.AssistantChatTurn>[0]) => {
      untrack(() => drawn.push({ component: "AssistantChatTurn", key: props.item.key, props }));
      return actual.AssistantChatTurn(props);
    },
  };
});
vi.mock("../transcript/UserBubble.tsx", async () => ({
  UserBubble: await recorder<{ entryKey?: string }>("UserBubble", (props) => props.entryKey),
}));
vi.mock("../transcript/activity-group/ActivityGroupCard.tsx", async () => ({
  ActivityGroupCard: await recorder<{ item: { key: string } }>("ActivityGroupCard", (props) => props.item.key),
}));
vi.mock("../workflow/WorkflowFeedbackCard.tsx", async () => ({
  WorkflowFeedbackCard: await recorder<{ entryKey?: string }>("WorkflowFeedbackCard", (props) => props.entryKey),
}));
vi.mock("../transcript/MarkdownBody.tsx", () => ({
  MarkdownBody: (props: { source: string }) => <div data-markdown-source={props.source} />,
}));
vi.mock("../citation/CitationEvidenceChicklet.tsx", async () => ({
  CitationEvidenceChicklet: await recorder<{ rowKey?: string }>("CitationEvidenceChicklet", (props) => props.rowKey),
}));

afterEach(() => {
  drawn.length = 0;
  setLycaonClientForTest(null);
});

const AT = "2026-12-07T10:00:00Z";

function worker(id: string, round: number): WorkerTask {
  return {
    id, round, label: "implement", worker_record_id: "rec-1", agent_type: "implement", status: "complete", brief: "Implement the change",
    project_id: "proj-1", parent_session_id: "parent-1", child_session_id: "child-1", created_at: AT,
  };
}

function project(messages: readonly Message[]): DisplayTranscriptItem[] {
  return createTranscriptDisplayProjector()(messages, undefined, { verboseMode: false })[0] ?? [];
}

const identity = () => [...new Set(drawn
  .filter((row) => row.component !== "CitationEvidenceChicklet")
  .map((row) => `${row.component}:${row.key}`))]
  .sort();

describe("the worker drawer's Activity section", () => {
  for (const { name, messages } of transcriptCatalog()) {
    it(`draws ${name} with the chat's row components`, async () => {
      const items = project(messages);
      const chat = render(() => (
        <For each={items}>
          {(item) => (
            <TranscriptItemRow item={() => item} messages={messages} messageById={() => new Map(messages.map((m) => [m.id, m]))}
              reviewTurns={() => new Map()} visibleTurnActive={false} sessionId="chat-1" />
          )}
        </For>
      ));
      const inChat = identity();
      chat.unmount();
      drawn.length = 0;

      setLycaonClientForTest({
        getWorkerHistory: vi.fn().mockResolvedValue({
          worker_id: "rec-1", name: "implementer", agent_type: "implement", state: "delivered", brief: "Implement the change",
          rounds: [{ ordinal: 1, worker_id: "job-1", brief: "Implement the change", created_at: AT }], messages: [],
        }),
      } as never);
      const appStore = createAppStore();
      appStore.actions.applyWorkerTranscriptRows("child-1", asWorkerChildSession(messages));
      render(() => <WorkerTranscript workerId="job-1" workers={[worker("job-1", 1)]} appStore={appStore} projectDir="/tmp/p" />);
      expect(inChat.length).toBeGreaterThan(0);
      await waitFor(() => expect(identity()).toEqual(inChat));
    });
  }

  describe("a two-round worker", () => {
    const grounding = (handle: string): CitationGrounding => ({
      traced: true, cited_evidence: [{ handle, tool_call_id: `${handle}-call`, verdict: "traced" }],
    });
    const empty: CitationGrounding = { traced: false };
    let ord = 0;
    const row = (jobId: string, message: Omit<Message, "ord" | "worker_id" | "created_at" | "authority" | "trust_tier">): Message => ({
      authority: "none", trust_tier: "trusted", ...message, ord: ++ord, worker_id: jobId, created_at: AT,
    });
    const round = (jobId: string) => [
      row(jobId, { id: `${jobId}-brief`, role: "user", origin: "user", kind: "worker_assignment", content: "Host preamble" }),
      row(jobId, { id: `${jobId}-calls`, role: "assistant", origin: "model", content: "",
        tool_calls: [{ id: `${jobId}-close`, name: "complete_leg", args: { brief: `Report for ${jobId}` } }] }),
      row(jobId, { id: `${jobId}-answer`, role: "tool", origin: "tool", content: "ok", tool_result: {
        content: "ok", tool: "complete_leg", tool_call_id: `${jobId}-close`, assistant_message_id: `${jobId}-calls`, outcome: "completed",
        worker_report: { ...acceptedReport(`Report for ${jobId}`), worker_id: jobId, grounding: empty },
      } }),
    ];
    const history = (reversed: boolean): WorkerHistoryResponse => {
      const rounds = [
        { ordinal: 1, worker_id: "job-1", brief: "Charter for the first round", created_at: AT,
          worker_summary: { worker_id: "job-1", agent_type: "implement", status: "complete" as const, envelope: "", grounding: grounding("one") } },
        { ordinal: 2, worker_id: "job-2", brief: "Charter for the first round", instruction_first_seq: 4, instruction_last_seq: 4, created_at: AT,
          worker_summary: { worker_id: "job-2", agent_type: "implement", status: "complete" as const, envelope: "", grounding: grounding("two") } },
      ];
      const messages = [
        { seq: 3, sender_role: "worker" as const, kind: "note" as const, body: "A note", read: true, read_state: "read" as const, read_at: AT, created_at: AT },
        { seq: 4, sender_role: "coordinator" as const, kind: "instruction" as const, round_ordinal: 2, body: "Now cover the edge cases", read: true, read_state: "read" as const, read_at: AT, created_at: AT },
      ];
      return {
        worker_id: "rec-1", name: "implementer", agent_type: "implement", state: "delivered", brief: "Charter for the first round",
        rounds: reversed ? rounds.reverse() : rounds, messages: reversed ? messages.reverse() : messages,
      };
    };

    it("shows each round the brief it was given and Task the standing brief, never the row the model reads", async () => {
      const original = "Goal:\nImplement the change\n\nDone when:\n- Tests pass";
      const replaced = "Goal:\nImplement the change and its migration\n\nDone when:\n- Upgrade tests pass";
      setLycaonClientForTest({
        getWorkerHistory: vi.fn().mockResolvedValue({
          worker_id: "rec-1", name: "implementer", agent_type: "implement", state: "delivered", brief: replaced,
          rounds: [
            { ordinal: 1, worker_id: "job-1", brief: original, created_at: AT },
            { ordinal: 2, worker_id: "job-2", brief: replaced, created_at: AT },
          ],
          messages: [],
        } satisfies WorkerHistoryResponse),
      } as never);
      const appStore = createAppStore();
      appStore.actions.applyWorkerTranscriptRows("child-1", [...round("job-1"), ...round("job-2")]);
      const view = render(() => (
        <WorkerTranscript workerId="job-2" workers={[worker("job-1", 1), worker("job-2", 2)]} appStore={appStore} projectDir="/tmp/p" />
      ));
      const task = () => view.container.querySelector<HTMLElement>('[data-testid="worker-dispatch"] [data-markdown-source]');
      await waitFor(() => expect(task()?.dataset.markdownSource).toBe(replaced));
      const assignments = () => new Map(drawn.filter((r) => r.component === "UserBubble").map((r) => [r.key, r.props]));
      await waitFor(() => expect(assignments().get("job-2-brief")).toMatchObject({ attribution: "Coordinator", content: replaced }));
      expect(assignments().get("job-1-brief")).toMatchObject({ attribution: "Coordinator", content: original });
    });

    it("loads both rounds from live events before any roster response", async () => {
      const appStore = createAppStore();
      const getWorkerHistory = vi.fn().mockResolvedValue(history(false));
      setLycaonClientForTest(stubClient({ getWorkerHistory }));
      for (const round of [1, 2]) {
        appStore.actions.updateWorker(normalizeWorkerEvent({
          worker_id: `job-${round}`, round, worker_record_id: "rec-1", child_session_id: "child-1",
          label: "implement", status: "complete",
        }, { kind: "session", project_id: "proj-1", session_id: "parent-1" }));
      }
      const view = render(() => <WorkerTranscript workerId="job-2" workers={sessionWorkers(appStore, "parent-1")}
        appStore={appStore} projectDir="/tmp/p" />);
      await waitFor(() => expect(view.getAllByTestId("worker-history-round")).toHaveLength(2));
      expect(getWorkerHistory.mock.calls[0]?.slice(0, 2)).toEqual([
        "proj-1", expect.objectContaining({ sessionId: "parent-1", worker: "rec-1" }),
      ]);
    });

    for (const reversed of [false, true]) {
      it(`joins each answer and assignment to its own round by job ID (${reversed ? "reordered" : "in order"})`, async () => {
        setLycaonClientForTest({ getWorkerHistory: vi.fn().mockResolvedValue(history(reversed)) } as never);
        const rows = [...round("job-1"), ...round("job-2")];
        const appStore = createAppStore();
        appStore.actions.applyWorkerTranscriptRows("child-1", reversed ? [...rows].reverse() : rows);
        render(() => (
          <WorkerTranscript workerId="job-2" workers={[worker("job-1", 1), worker("job-2", 2)]} appStore={appStore} projectDir="/tmp/p" />
        ));
        const evidence = () => new Map(drawn.filter((r) => r.component === "CitationEvidenceChicklet").map((r) => [r.key, r.props.grounding]));
        await waitFor(() => expect(evidence().get("job-2-answer")).toEqual(grounding("two")));
        expect(evidence().get("job-1-answer")).toEqual(grounding("one"));
        const assignments = new Map(drawn.filter((r) => r.component === "UserBubble").map((r) => [r.key, r.props.content]));
        expect(assignments.get("job-1-brief")).toBe("Charter for the first round");
        expect(assignments.get("job-2-brief")).toBe("Now cover the edge cases");
        const answers = drawn.filter((r) => r.component === "AssistantChatTurn").map((r) => r.key);
        expect(new Set(answers)).toEqual(new Set(["job-1-answer", "job-2-answer"]));
      });
    }

    it("reads the worker's whole child session and pages back into round 1 from the latest job", async () => {
      const session = [...round("job-1"), ...round("job-2")];
      // The host pages one session by position; its default page holds one round here.
      const listSessionMessages = vi.fn(async (sessionId: string, opts?: { limit?: number; beforeMessageId?: string }) => {
        const rows = sessionId === "child-1" ? session : [];
        const end = opts?.beforeMessageId ? rows.findIndex((m) => m.id === opts.beforeMessageId) : rows.length;
        const start = Math.max(0, end - Math.min(opts?.limit ?? 3, 3));
        return { messages: rows.slice(start, end), ...(start > 0 ? { before_cursor: "older" } : {}), watermark: 0 };
      });
      const client = stubClient({ listSessionMessages, getWorkerHistory: vi.fn().mockResolvedValue(history(false)) });
      setLycaonClientForTest(client);
      const workers = [worker("job-1", 1), worker("job-2", 2)];
      const appStore = createAppStore();
      const ids = () => appStore.state.workerTranscripts["child-1"]?.rows.map((m) => m.id);

      await hydrateWorkerTranscripts(client, [], workers, appStore.state.workerTranscripts,
        (key, page) => appStore.actions.installWorkerTranscriptTail(key, page), { selectedWorkerId: "job-2" });
      expect(ids()).toEqual(["job-2-brief", "job-2-calls", "job-2-answer"]);

      expect(await loadWorkerTranscriptPage(client, appStore, workers[1]!, "older")).toBe(true);
      expect(ids()).toEqual(session.map((m) => m.id));
      expect(listSessionMessages.mock.calls.map(([sessionId]) => sessionId)).toEqual(["child-1", "child-1"]);

      render(() => <WorkerTranscript workerId="job-2" workers={workers} appStore={appStore} projectDir="/tmp/p" />);
      const answers = [...new Set(drawn.filter((r) => r.component === "AssistantChatTurn").map((r) => r.key))];
      expect(answers).toEqual(["job-1-answer", "job-2-answer"]);
      await waitFor(() => expect(drawn.some((r) => r.component === "UserBubble" && r.key === "job-2-brief")).toBe(true));
      const assignments = [...new Set(drawn.filter((r) => r.component === "UserBubble").map((r) => r.key))];
      expect(assignments).toEqual(["job-1-brief", "job-2-brief"]);
    });
  });
});
