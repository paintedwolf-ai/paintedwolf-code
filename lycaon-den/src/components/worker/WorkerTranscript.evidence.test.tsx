import { render, screen, waitFor, within } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { CitationGrounding, Message, WorkerHistoryResponse, WorkerTask } from "../../api/types.ts";
import { acceptedReport } from "../../chat/transcript/test/transcript-catalog.ts";
import { setLycaonClientForTest } from "../../platform/connection/app-connection.ts";
import { createAppStore } from "../../store/app-state.ts";
import { disclosureToggle, isDisclosureOpen } from "../../test/transcript-disclosure-fixture.ts";
import { WorkerTranscript } from "./WorkerTranscript.tsx";

afterEach(() => setLycaonClientForTest(null));

const AT = "2026-12-07T10:00:00Z";

function worker(id: string, round: number): WorkerTask {
  return {
    id, round, label: "implement", worker_record_id: "rec-1", agent_type: "implement", status: "complete", brief: "Implement the change",
    project_id: "proj-1", parent_session_id: "parent-1", child_session_id: "child-1", created_at: AT,
  };
}

/** Evidence naming one path, so each panel shows whose round it is. */
function groundingFor(path: string): CitationGrounding {
  return {
    traced: true,
    checks: [{ id: "path_citations", label: "Path citations", status: "passed", kind: "citation",
      summary: `matched ${path}`, matched: [`\`${path}\``] }],
  };
}

const paths: Record<string, string> = { "job-1": "round_one.go", "job-2": "round_two.go" };

function round(jobId: string, firstOrd: number, own: "own" | "summary"): Message[] {
  const base = { authority: "none" as const, trust_tier: "trusted" as const, worker_id: jobId, created_at: AT };
  return [
    { ...base, id: `${jobId}-calls`, ord: firstOrd, role: "assistant", origin: "model", content: "",
      tool_calls: [{ id: `${jobId}-close`, name: "complete_leg", args: { brief: `Report for ${jobId}` } }] },
    { ...base, id: `${jobId}-answer`, ord: firstOrd + 1, role: "tool", origin: "tool", content: "ok", trust_tier: "untrusted",
      tool_result: { content: "ok", tool: "complete_leg", tool_call_id: `${jobId}-close`, assistant_message_id: `${jobId}-calls`,
        outcome: "completed",
        worker_report: { ...acceptedReport(`Report for ${jobId}`), worker_id: jobId,
          grounding: own === "own" ? groundingFor(paths[jobId]!) : { traced: false } } } },
  ];
}

function history(): WorkerHistoryResponse {
  const summary = (jobId: string) => ({
    worker_id: jobId, agent_type: "implement", status: "complete" as const, envelope: "", grounding: groundingFor(paths[jobId]!),
  });
  return {
    worker_id: "rec-1", name: "implementer", agent_type: "implement", state: "delivered", messages: [],
    rounds: [
      { ordinal: 1, worker_id: "job-1", created_at: AT, worker_summary: summary("job-1") },
      { ordinal: 2, worker_id: "job-2", created_at: AT, worker_summary: summary("job-2") },
    ],
  };
}

const chicklet = (jobId: string) =>
  screen.getAllByTestId("citation-evidence-chicklet")
    .find((el) => el.getAttribute("data-disclosure-key")?.endsWith(`${jobId}-answer`))!;

async function mountTwoRounds(source: "own" | "summary") {
  setLycaonClientForTest({ getWorkerHistory: vi.fn().mockResolvedValue(history()) } as never);
  const appStore = createAppStore();
  appStore.actions.applyWorkerTranscriptRows("child-1", [...round("job-1", 1, source), ...round("job-2", 3, source)]);
  const [workers, setWorkers] = createSignal([worker("job-1", 1), worker("job-2", 2)]);
  render(() => <WorkerTranscript workerId="job-2" workers={workers()} appStore={appStore} projectDir="/tmp/p" />);
  await waitFor(() => expect(chicklet("job-1")).toBeTruthy());
  await waitFor(() => expect(chicklet("job-2")).toBeTruthy());
  // A roster refresh delivers new row objects for the same worker.
  return { refreshRoster: () => flush(() => setWorkers(workers().map((row) => ({ ...row })))) };
}

function toggle(jobId: string) {
  flush(() => disclosureToggle(chicklet(jobId)).click());
}

function panelPaths(jobId: string): string | undefined {
  const el = chicklet(jobId);
  if (!isDisclosureOpen(el)) return undefined;
  return within(el).getByTestId("citation-evidence-chicklet-panel").textContent ?? "";
}

describe("each round's answer evidence in the drawer", () => {
  for (const source of ["own", "summary"] as const) {
    for (const order of [["job-1", "job-2"], ["job-2", "job-1"]]) {
      it(`opens independently, ${order.join(" then ")}, with evidence from the ${source === "own" ? "row" : "round summary"}`, async () => {
        await mountTwoRounds(source);
        const [first, second] = order as [string, string];
        toggle(first);
        expect(panelPaths(first)).toContain(paths[first]);
        expect(panelPaths(second)).toBeUndefined();
        toggle(second);
        for (const id of order) {
          expect(panelPaths(id)).toContain(paths[id]);
          expect(panelPaths(id)).not.toContain(paths[id === "job-1" ? "job-2" : "job-1"]);
        }
        toggle(first);
        expect(panelPaths(first)).toBeUndefined();
        expect(panelPaths(second)).toContain(paths[second]);
      });

      it(`keeps ${order[0]}'s evidence open across a roster refresh, with evidence from the ${source === "own" ? "row" : "round summary"}`, async () => {
        const { refreshRoster } = await mountTwoRounds(source);
        const [first, second] = order as [string, string];
        toggle(first);
        refreshRoster();
        expect(panelPaths(first)).toContain(paths[first]);
        toggle(second);
        refreshRoster();
        expect(panelPaths(first)).toContain(paths[first]);
        expect(panelPaths(second)).toContain(paths[second]);
      });
    }
  }
});
