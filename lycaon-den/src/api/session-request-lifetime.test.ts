import { afterEach, expect, it, vi } from "vitest";
import { createLycaonClient } from "./client-impl.ts";

afterEach(() => vi.unstubAllGlobals());

it("cancels a pending chat read and suppresses later chrome, artifacts and seen requests after deletion", async () => {
  const calls: string[] = [];
  let pending = false;
  vi.stubGlobal("fetch", vi.fn(async (url: string, init: RequestInit) => {
    const path = new URL(url).pathname;
    calls.push(path);
    if (path.endsWith("/progress") && !pending) {
      pending = true;
      return new Promise<Response>((_, reject) => init.signal?.addEventListener("abort", () => reject(init.signal?.reason instanceof Error ? init.signal.reason : new DOMException("Request aborted", "AbortError")), { once: true }));
    }
    return init.method === "DELETE" ? new Response(null, { status: 204 }) : Response.json({ artifacts: [] });
  }));
  const connection = { baseUrl: "http://localhost:2345", apiToken: "synthetic" };
  const client = createLycaonClient(connection);
  const inFlight = client.getSessionProgress("gone");
  const canceled = expect(inFlight).rejects.toMatchObject({ name: "AbortError" });
  await client.deleteSession("gone");
  const remounted = createLycaonClient(connection);
  const later = [
    remounted.getSessionProgress("gone"), remounted.getSessionFindings("gone"), remounted.getSessionQueue("gone"),
    remounted.getCoordinatorContext("gone"), remounted.listSessionBackgroundProcesses("gone"), remounted.listSessionPreviews("gone"), remounted.listSessionArtifacts("gone"), remounted.markSessionSeen("gone"),
  ];
  const settled = await Promise.allSettled(later);
  expect(calls).toEqual(["/v1/sessions/gone/progress", "/v1/sessions/gone"]);
  expect(settled.every(result => result.status === "rejected")).toBe(true);
  await canceled;
  await client.getSessionProgress("other");
  expect(calls.at(-1)).toBe("/v1/sessions/other/progress");
});

it("preserves access to a session after a failed delete or a missing or forbidden artifact", async () => {
  const calls: string[] = [];
  vi.stubGlobal("fetch", vi.fn(async (url: string, init: RequestInit) => {
    const path = new URL(url).pathname;
    calls.push(path);
    if (init.method === "DELETE" || path.endsWith("/foreign")) return Response.json({code:"forbidden", message:"denied"}, {status:403});
    if (path.endsWith("/missing")) return Response.json({code:"not_found", message:"missing"}, {status:404});
    return Response.json({});
  }));
  const client = createLycaonClient({baseUrl:"http://localhost:2345",apiToken:"synthetic"});
  await expect(client.deleteSession("live")).rejects.toMatchObject({status:403});
  for (const [id, status] of [["missing",404],["foreign",403]] as const) {
    await expect(client.getSessionArtifact("live",id)).rejects.toMatchObject({status});
  }
  await client.getSessionProgress("live");
  expect(calls.at(-1)).toBe("/v1/sessions/live/progress");
});
