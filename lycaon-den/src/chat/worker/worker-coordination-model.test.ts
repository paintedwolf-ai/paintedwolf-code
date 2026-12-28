import { describe, expect, it } from "vitest";
import type { BoardView, FindingsDigest, WorkerTask } from "../../api/types.ts";
import {
  findingAgentLabel,
  findingsByWorker,
  reservationsFor,
  siblingNotesFor,
} from "./worker-coordination-model.ts";

const findings: FindingsDigest = {
  revision: 1,
  findings: [
    { agent: "job-a", summary: "Posted by A", ref: "a.go" },
    { agent: "job-b", summary: "Posted by B", ref: "b.go" },
    {
      agent: "job-c",
      summary: "Old batch note",
      ref: "old.go",
      recorded_at: "2026-01-01T00:00:00Z",
    },
    {
      agent: "job-c",
      summary: "Fresh sibling note",
      ref: "fresh.go",
      recorded_at: "2026-01-02T00:00:00Z",
    },
  ],
};

describe("worker-coordination-model", () => {
  it("findingsByWorker returns only this job's notes", () => {
    expect(findingsByWorker(findings, "job-a").map((row) => row.summary)).toEqual([
      "Posted by A",
    ]);
    expect(findingsByWorker(findings, "job-missing")).toEqual([]);
  });

  it("siblingNotesFor excludes own notes and optional pre-spawn findings", () => {
    expect(siblingNotesFor(findings, "job-a").map((row) => row.summary)).toEqual([
      "Posted by B",
      "Old batch note",
      "Fresh sibling note",
    ]);
    expect(
      siblingNotesFor(findings, "job-b", "2026-01-01T12:00:00Z").map(
        (row) => row.summary,
      ),
    ).toEqual(["Posted by A", "Fresh sibling note"]);
  });

  it("reservationsFor reads the board worker's live round reservations", () => {
    const parserRow = {
      name: "parser",
      agent_type: "implementer",
      state: "working",
      latest_job_id: "job-a",
      reservations: ["pkg/a.go", " "],
    };
    const board = {
      session_id: "sess-1",
      workers: [parserRow],
    } as unknown as BoardView;
    const unscopedBoard = {
      workers: [parserRow],
    } as unknown as BoardView;
    const otherSessionBoard = {
      session_id: "sess-2",
      workers: [parserRow],
    } as unknown as BoardView;
    const row = (id: string, name?: string, parentSessionId?: string): WorkerTask => ({
      label: "implementer",
      id,
      agent_type: "implementer",
      status: "running",
      created_at: "t",
      worker_name: name,
      ...(parentSessionId ? { parent_session_id: parentSessionId } : {}),
    });

    // Exact job match resolves live round reservations.
    expect(reservationsFor(board, row("job-a"))).toEqual(["pkg/a.go"]);
    expect(reservationsFor(board, row("job-a", undefined, "sess-1"))).toEqual(["pkg/a.go"]);

    // Historical job falls back by name only when board and worker share a parent session.
    expect(reservationsFor(board, row("job-old", "parser", "sess-1"))).toEqual(["pkg/a.go"]);

    // Missing or mismatched session scope refuses name fallback.
    expect(reservationsFor(board, row("job-old", "parser"))).toEqual([]);
    expect(reservationsFor(unscopedBoard, row("job-old", "parser", "sess-1"))).toEqual([]);
    expect(reservationsFor(unscopedBoard, row("job-old", "parser"))).toEqual([]);
    expect(reservationsFor(board, row("job-old", "parser", "sess-2"))).toEqual([]);
    expect(reservationsFor(otherSessionBoard, row("job-old", "parser", "sess-1"))).toEqual([]);

    // Unrelated worker and absent board controls.
    expect(reservationsFor(board, row("job-b", "lexer", "sess-1"))).toEqual([]);
    expect(reservationsFor(undefined, row("job-a", undefined, "sess-1"))).toEqual([]);
  });

  it("findingAgentLabel uses the roster label for a known author", () => {
    const workers: WorkerTask[] = [
      { id: "job-a", label: "named reviewer", agent_type: "code-reviewer", status: "running", created_at: "t", worker_name: "reviewer" },
      { id: "job-b", label: "second reviewer", agent_type: "code-reviewer", status: "running", created_at: "t" },
    ];
    expect(findingAgentLabel(workers, "job-a")).toBe("named reviewer");
    expect(findingAgentLabel(workers, "job-b")).toBe("second reviewer");
    expect(
      findingAgentLabel(workers, "C7503D7A-EC68-4AE8-B6FC-CBDEC7350B17"),
    ).toBe("");
    expect(findingAgentLabel(workers, "")).toBe("");
    expect(findingAgentLabel(undefined, "short")).toBe("");
  });
});
