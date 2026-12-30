import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { createLycaonClient } from "../../api/client-impl.ts";
import { stubClient } from "../../test/client-fixture.ts";
import type { SourceWalkResponse } from "../../api/types.ts";
import { invalidateWalkLoads, loadWalk, resetWalkLoadsForTests, setWalkLoadSubscription } from "./walk-loader.ts";

const empty = (): SourceWalkResponse => ({ baseline: "session:s1", files: [], git_changes: [], commands: [], turns: [], commit_available: false, next_cursor: undefined });
function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>(accept => { resolve = accept; });
  return { promise, resolve };
}

beforeEach(() => { resetWalkLoadsForTests(); setWalkLoadSubscription("p"); });
afterEach(() => { vi.unstubAllGlobals(); });
describe("complete Walk acquisition", () => {
  it("shares every page and only caches the completed walk", async () => {
    const second = deferred<SourceWalkResponse>();
    const listProjectSourceWalk = vi.fn().mockResolvedValueOnce({ ...empty(), next_cursor: "cursor-4" }).mockReturnValueOnce(second.promise);
    const client = stubClient({ listProjectSourceWalk });
    const first = loadWalk(client, "p", "s");
    const duplicate = loadWalk(client, "p", "s");
    expect(duplicate).toBe(first);
    let settled = false;
    void first.then(() => { settled = true; });
    await vi.waitFor(() => expect(listProjectSourceWalk).toHaveBeenCalledTimes(2));
    expect(settled).toBe(false);
    second.resolve(empty());
    const walk = await first;
    expect(await loadWalk(client, "p", "s")).toBe(walk);
    expect(listProjectSourceWalk).toHaveBeenCalledTimes(2);
  });
  it("does not retain responses overtaken by invalidation", async () => {
    const old = deferred<SourceWalkResponse>();
    const listProjectSourceWalk = vi.fn().mockReturnValueOnce(old.promise).mockResolvedValue(empty());
    const client = stubClient({ listProjectSourceWalk });
    const stale = loadWalk(client, "p", "s");
    invalidateWalkLoads("p");
    const fresh = await loadWalk(client, "p", "s");
    old.resolve(empty());
    expect(await stale).not.toBe(fresh);
    expect(await loadWalk(client, "p", "s")).toBe(fresh);
    expect(listProjectSourceWalk).toHaveBeenCalledTimes(2);
  });
  it("fetches a new file list when the source changes while a walk read is under way", async () => {
    const makeWalkEffect = (id: string, ordinal: number, path: string, observedAt: string) => ({
      id,
      project_id: "p",
      operation_id: `op-${id}`,
      file_id: `file:${path}`,
      after_version_id: `ver-${id}`,
      workspace_kind: "project" as const,
      root_id: "r1",
      path,
      op: "write" as const,
      entry_kind: "file",
      origin: "agent" as const,
      session_id: "s",
      turn: 1,
      ordinal,
      cause: "edit",
      capture_quality: "exact" as const,
      observed_at: observedAt,
      contributors: [{ origin: "agent" as const, session_id: "s", turn: 1, actor_label: "agent" }],
    });
    const beforeList: SourceWalkResponse = {
      ...empty(),
      files: [{
        file_id: "file:src/old.ts",
        root_id: "r1",
        path: "src/old.ts",
        changed_since_presented: false,
        unpresented_agent_effects: 0,
        tip: { state: "content", sha256: "old" },
        head_match: "differs",
        effects: [makeWalkEffect("eff-old", 1, "src/old.ts", "2026-10-01T00:00:00Z")],
      }],
    };
    const afterList: SourceWalkResponse = {
      ...empty(),
      files: [{
        file_id: "file:src/new.ts",
        root_id: "r1",
        path: "src/new.ts",
        changed_since_presented: false,
        unpresented_agent_effects: 0,
        tip: { state: "content", sha256: "new" },
        head_match: "differs",
        effects: [makeWalkEffect("eff-new", 2, "src/new.ts", "2026-10-01T00:00:01Z")],
      }],
    };
    let releaseFirstWalk!: (res: Response) => void;
    let walkCalls = 0;
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = (init?.method ?? "GET").toUpperCase();
      if (url.startsWith("http://127.0.0.1:8787/v1/projects/p/source/walk?") && method === "GET") {
        walkCalls++;
        if (walkCalls === 1) {
          return new Promise<Response>((resolve) => { releaseFirstWalk = resolve; });
        }
        return new Response(JSON.stringify(afterList), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url.startsWith("http://127.0.0.1:8787/v1/projects/p/source?") && method === "DELETE") {
        return new Response(null, { status: 204 });
      }
      throw new Error(`unexpected ${method} ${url}`);
    }));

    const client = createLycaonClient({ baseUrl: "http://127.0.0.1:8787", apiToken: "token" });
    const inFlight = loadWalk(client, "p", "s");
    await vi.waitFor(() => expect(releaseFirstWalk).toBeTypeOf("function"));

    await client.deleteProjectSource("p", "src/old.ts", { operationId: "op-walk-change-1", checkoutTarget: "project" });
    invalidateWalkLoads("p");

    const freshPromise = loadWalk(client, "p", "s");
    expect(walkCalls).toBe(2);
    const fresh = await freshPromise;
    expect(fresh.steps.map(step => step.kind === "effect" ? step.effect.path : step.key)).toEqual(["src/new.ts"]);

    releaseFirstWalk(new Response(JSON.stringify(beforeList), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    }));
    await inFlight;
  });
  it("isolates connections and sessions and bounds retained snapshots", async () => {
    const listProjectSourceWalk = vi.fn().mockResolvedValue(empty());
    const client = stubClient({ listProjectSourceWalk });
    await loadWalk(client, "p", "s");
    await loadWalk(stubClient({ listProjectSourceWalk }), "p", "s");
    for (let index = 0; index < 16; index++) await loadWalk(client, "p", `other-${index}`);
    await loadWalk(client, "p", "s");
    expect(listProjectSourceWalk).toHaveBeenCalledTimes(19);
  });
  it("does not reuse settled snapshots while source events are disconnected", async () => {
    const listProjectSourceWalk = vi.fn().mockResolvedValue(empty());
    const client = stubClient({ listProjectSourceWalk });
    await loadWalk(client, "p", "s");
    setWalkLoadSubscription(null);
    await loadWalk(client, "p", "s");
    await loadWalk(client, "p", "s");
    expect(listProjectSourceWalk).toHaveBeenCalledTimes(3);
  });
  it("does not cache failures", async () => {
    const listProjectSourceWalk = vi.fn().mockRejectedValueOnce(new Error("offline")).mockResolvedValue(empty());
    const client = stubClient({ listProjectSourceWalk });
    await expect(loadWalk(client, "p", "s")).rejects.toThrow("offline");
    await loadWalk(client, "p", "s");
    expect(listProjectSourceWalk).toHaveBeenCalledTimes(2);
  });
});

it("loads commit-only pages into the invoking chapter and links their tool calls", async () => {
  const movement = (id: string, ordinal: number) => ({
    id, ordinal, root_id: "root", kind: "commit" as const, observed_at: "2026-09-18T04:20:00Z",
    session_id: "s", turn: 1, tool_call_id: `call-${id}`, tool_name: "git_commit",
  });
  const turn = {session_id: "s", turn: 1, message_id: "prompt", prompt: "Check in logical groups", observed_at: "2026-09-18T04:15:00Z"};
  const listProjectSourceWalk = vi.fn()
    .mockResolvedValueOnce({...empty(), git_changes: [movement("newer", 20)], turns: [turn], next_cursor: "cursor-20"})
    .mockResolvedValueOnce({...empty(), git_changes: [movement("older", 10)], turns: [turn]});
  const walk = await loadWalk(stubClient({listProjectSourceWalk}), "p", "s");
  expect(walk.steps.map(step => [step.key, step.toolCallId])).toEqual([["git:older", "call-older"], ["git:newer", "call-newer"]]);
  expect(walk.chapters).toHaveLength(1);
  expect(walk.chapters[0]).toMatchObject({sessionId: "s", turn: 1, messageId: "prompt", prompt: "Check in logical groups"});
  expect(listProjectSourceWalk.mock.calls[1]![1].cursor).toBe("cursor-20");
});

it("suppresses partial briefing targets for outside groups split across Walk pages while keeping complete groups", async () => {
  const outsideEffect = (id: string, ordinal: number, path: string) => ({
    id,
    ordinal,
    root_id: "r1",
    path,
    op: "write" as const,
    observed_at: "2026-10-01T00:00:00Z",
    contributors: [{ origin: "external" as const }],
  });
  const fileWith = (path: string, effects: ReturnType<typeof outsideEffect>[]) => ({
    file_id: `file:${path}`,
    root_id: "r1",
    path,
    effects,
  });
  const agentSep = {
    id: "agent-sep",
    ordinal: 3,
    root_id: "r1",
    path: "src/agent.ts",
    op: "write" as const,
    observed_at: "2026-10-01T00:00:03Z",
    contributors: [{ origin: "agent" as const, session_id: "s" }],
  };
  const listProjectSourceWalk = vi.fn()
    .mockResolvedValueOnce({
      ...empty(),
      files: [
        fileWith("src/same-a.ts", [outsideEffect("same-1", 1, "src/same-a.ts")]),
        fileWith("src/same-b.ts", [outsideEffect("same-2", 2, "src/same-b.ts")]),
        { file_id: "file:src/agent.ts", root_id: "r1", path: "src/agent.ts", effects: [agentSep] },
        fileWith("src/split-a.ts", [outsideEffect("split-1", 4, "src/split-a.ts")]),
        fileWith("src/split-b.ts", [outsideEffect("split-2", 5, "src/split-b.ts")]),
      ],
      next_cursor: "cursor-page-2",
      briefing_targets: {
        "outside:same-1": { kind: "outside", target_key: "outside:same-1", scope_fingerprint: "fp-same", effect_ids: ["same-1", "same-2"], scope: { kind: "outside", root_ids: ["r1"] } },
        "agent-sep": { kind: "effect", target_key: "agent-sep", scope_fingerprint: "fp-agent", scope: { kind: "effect", root_ids: ["r1"] } },
        "outside:split-1": { kind: "outside", target_key: "outside:split-1", scope_fingerprint: "fp-split-p1", effect_ids: ["split-1", "split-2"], scope: { kind: "outside", root_ids: ["r1"] } },
      },
    })
    .mockResolvedValueOnce({
      ...empty(),
      files: [
        fileWith("src/split-c.ts", [outsideEffect("split-3", 6, "src/split-c.ts")]),
        fileWith("src/split-d.ts", [outsideEffect("split-4", 7, "src/split-d.ts")]),
      ],
      briefing_targets: {
        "outside:split-3": { kind: "outside", target_key: "outside:split-3", scope_fingerprint: "fp-split-p2", effect_ids: ["split-3", "split-4"], scope: { kind: "outside", root_ids: ["r1"] } },
      },
    });

  const walk = await loadWalk(stubClient({ listProjectSourceWalk }), "p", "s");
  const splitStep = walk.steps.find((step) => step.key === "outside:split-1");
  expect(splitStep?.kind).toBe("outside");
  expect(splitStep?.kind === "outside" ? splitStep.effects.map((e) => e.id) : []).toEqual([
    "split-1", "split-2", "split-3", "split-4",
  ]);
  expect(walk.briefingTargets?.has("outside:split-1")).toBe(false);
  expect(walk.briefingTargets?.has("outside:split-3")).toBe(false);
  expect(walk.briefingTargets?.get("outside:same-1")?.effect_ids).toEqual(["same-1", "same-2"]);
  expect(walk.briefingTargets?.get("agent-sep")?.scope_fingerprint).toBe("fp-agent");
});
