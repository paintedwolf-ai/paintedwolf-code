import { randomUUID } from "node:crypto";
import { expect, type APIRequestContext } from "@playwright/test";
import type { WorkerTask } from "../src/api/types.ts";
import { apiConfig, apiJson } from "./helpers.ts";

/** One literal word of a command program. */
export function shellWord(value: string): string {
  return `'${value.replaceAll("'", "'\\''")}'`;
}

export type RecordRow = Record<string, unknown>;

/** A command that runs SQL on the chat's records. */
export function recordsCommand(sql: string): string {
  return `sqlite3 "$db/records.db" <<'SQL'\n${sql}\nSQL`;
}

/** A command that inserts rows into one relation; a value that is not text goes in as JSON. */
export function insertCommand(relation: string, ...rows: [RecordRow, ...RecordRow[]]): string {
  const names = Object.keys(rows[0]).sort();
  const literal = (value: unknown) =>
    `'${(typeof value === "string" ? value : JSON.stringify(value)).replaceAll("'", "''")}'`;
  const values = rows.map((row) => `(${names.map((name) => literal(row[name])).join(", ")})`);
  return recordsCommand(`INSERT INTO ${relation}(${names.join(", ")}) VALUES ${values.join(", ")};`);
}

export function manualHarnessTools(request: APIRequestContext, sessionId: string) {
  const { apiUrl, token } = apiConfig();
  const headers = { Authorization: `Bearer ${token}` };
  return {
    async invoke(name: string, args: Record<string, unknown>) {
      const response = await request.get(`${apiUrl}/harness/llm/pending?wait=30000&session_id=${sessionId}`, { headers });
      expect(response.ok(), await response.text()).toBeTruthy();
      const pending = await response.json() as {
        pending: boolean; id: string; session_id: string; tools: string[];
      };
      expect(pending.pending).toBe(true);
      expect(pending.session_id).toBe(sessionId);
      expect(pending.tools).toContain(name);
      const id = randomUUID();
      const reply = await request.post(`${apiUrl}/harness/llm/respond`, {
        headers, data: { id: pending.id, content: "", tool_calls: [{ id, name, args }] },
      });
      expect(reply.ok(), await reply.text()).toBeTruthy();
      return id;
    },
    // An exact tool name loads that tool without ranking, so each name is one call.
    async loadTools(...names: string[]) {
      for (const need of names) await this.completed(await this.invoke("request_tools", { need }));
    },
    async completed(callId: string) {
      let result: { outcome?: string; content: string } | undefined;
      await expect.poll(async () => {
        const response = await request.get(`${apiUrl}/v1/sessions/${sessionId}/messages`, { headers });
        expect(response.ok(), await response.text()).toBeTruthy();
        const body = await response.json() as {
          messages: Array<{ tool_result?: { tool_call_id?: string; outcome?: string; content: string } }>;
        };
        result = body.messages.find((message) => message.tool_result?.tool_call_id === callId)?.tool_result;
        return result;
      }, { timeout: 45_000 }).toBeTruthy();
      expect(result?.outcome, result?.content).toBe("completed");
      return result!.content;
    },
    /** Runs a command that must succeed. Its result is one line of JSON that text may surround. */
    async run(command: string) {
      const content = await this.completed(await this.invoke("command", { command }));
      const [json] = content.slice(content.indexOf("{")).split("\n", 1);
      const result = JSON.parse(json!) as { status: number; stdout: string; stderr: string };
      expect(result.status, content).toBe(0);
      return { ...result, content };
    },
    async insert(relation: string, ...rows: [RecordRow, ...RecordRow[]]) {
      return this.run(insertCommand(relation, ...rows));
    },
    /** Marks every item of the plan as done. */
    async finishPlan() {
      await this.run(recordsCommand("UPDATE plan SET state = 'done';"));
    },
    async worker(projectId: string, name: string, ready: (worker: WorkerTask) => boolean) {
      let found: WorkerTask | undefined;
      await expect.poll(async () => {
        const { workers } = await apiJson<{ workers: WorkerTask[] }>(
          request, "GET", `/v1/workers?project_id=${projectId}&session_id=${sessionId}`,
        );
        found = workers.find((worker) => worker.worker_name === name && ready(worker));
        return found !== undefined;
      }, { message: `worker ${name}`, timeout: 60_000 }).toBe(true);
      return found!;
    },
    /** Starts a worker and returns it once it has a chat of its own. */
    async startWorker(projectId: string, row: RecordRow & { name: string }) {
      await this.insert("workers", row);
      return this.worker(projectId, row.name, (worker) => Boolean(worker.child_session_id));
    },
    /** Waits for a worker's completed round and acknowledges what it delivered. */
    async settleWorker(projectId: string, name: string, round = 1) {
      const settled = await this.worker(projectId, name, (worker) => worker.round === round && worker.status === "complete");
      await this.run(recordsCommand(
        "INSERT INTO result_acknowledgements(result_ref) SELECT result_ref FROM tasks WHERE state = 'done' AND accounted = 0;",
      ));
      return settled;
    },
  };
}
