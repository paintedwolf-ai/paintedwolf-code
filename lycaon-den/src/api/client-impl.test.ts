// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { createLycaonClient } from "./client-impl.ts";

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

describe("concurrent GET requests", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("shares an in-flight response for the same resource and evicts it after settle", async () => {
    let resolveFetch: ((response: Response) => void) | undefined;
    const fetchMock = vi.fn(
      () =>
        new Promise<Response>((resolve) => {
          resolveFetch = resolve;
        }),
    );
    vi.stubGlobal("fetch", fetchMock);
    const client = createLycaonClient({
      baseUrl: "http://127.0.0.1:8787",
      apiToken: "token",
    });

    const first = client.getSessionBootstrap("s1");
    const second = client.getSessionBootstrap("s1");
    expect(fetchMock).toHaveBeenCalledTimes(1);
    resolveFetch?.(jsonResponse({ session: { id: "s1" } }));
    await Promise.all([first, second]);

    const third = client.getSessionBootstrap("s1");
    expect(fetchMock).toHaveBeenCalledTimes(2);
    resolveFetch?.(jsonResponse({ session: { id: "s1" } }));
    await third;
  });

  it("gives a signaled bootstrap read its own request", async () => {
    const fetchMock = vi.fn(async () => jsonResponse({ session: { id: "s1" } }));
    vi.stubGlobal("fetch", fetchMock);
    const client = createLycaonClient({
      baseUrl: "http://127.0.0.1:8787",
      apiToken: "token",
    });

    await Promise.all([
      client.getSessionBootstrap("s1", { signal: new AbortController().signal }),
      client.getSessionBootstrap("s1", { signal: new AbortController().signal }),
    ]);
    expect(fetchMock).toHaveBeenCalledTimes(2);
  });

  it("joins a shared bootstrap read and aborts only the signaled caller", async () => {
    let resolveFetch: ((response: Response) => void) | undefined;
    const fetchMock = vi.fn(
      () =>
        new Promise<Response>((resolve) => {
          resolveFetch = resolve;
        }),
    );
    vi.stubGlobal("fetch", fetchMock);
    const client = createLycaonClient({
      baseUrl: "http://127.0.0.1:8787",
      apiToken: "token",
    });

    const shared = client.getSessionBootstrap("s1");
    const controller = new AbortController();
    const joined = client.getSessionBootstrap("s1", { signal: controller.signal });
    expect(fetchMock).toHaveBeenCalledTimes(1);

    controller.abort(new Error("superseded"));
    await expect(joined).rejects.toThrow("superseded");
    resolveFetch?.(jsonResponse({ session: { id: "s1" } }));
    await expect(shared).resolves.toMatchObject({ session: { id: "s1" } });
  });

  it("passes file-history cancellation through to its transport", async () => {
    const controller = new AbortController();
    const fetchMock = vi.fn((_url: unknown, init?: RequestInit) => {
      const received = init?.signal;
      return new Promise<Response>((_resolve, reject) => {
        received?.addEventListener("abort", () => {
          reject(received.reason instanceof Error ? received.reason : new Error("Request aborted"));
        }, { once: true });
      });
    });
    vi.stubGlobal("fetch", fetchMock);
    const client = createLycaonClient({ baseUrl: "http://127.0.0.1:8787", apiToken: "token" });
    const request = client.listProjectSourceVersions("project", { fileId: "file" }, { lane: "git", signal: controller.signal });
    const rejected = expect(request).rejects.toThrow("closed tab");
    controller.abort(new Error("closed tab"));
    await rejected;
    expect(fetchMock.mock.calls[0]?.[1]?.signal?.aborted).toBe(true);
  });

  it("bypasses and evicts superseded GET flights without breaking newer same-generation coalescing", async () => {
    let resolveGen1!: (response: Response) => void;
    let resolveGen2!: (response: Response) => void;
    let calls = 0;
    const fetchMock = vi.fn(() => {
      calls += 1;
      if (calls === 1) {
        return new Promise<Response>((resolve) => { resolveGen1 = resolve; });
      }
      if (calls === 3) {
        return new Promise<Response>((resolve) => { resolveGen2 = resolve; });
      }
      return Promise.resolve(jsonResponse({ scope: "global", session_spend_ceiling_nano_usd: calls * 100 }));
    });
    vi.stubGlobal("fetch", fetchMock);
    const client = createLycaonClient({ baseUrl: "http://127.0.0.1:8787", apiToken: "token" });

    // Generation 1: ordinary same-generation GETs coalesce.
    const gen1a = client.getLimitsSettings();
    const gen1b = client.getLimitsSettings();
    expect(fetchMock).toHaveBeenCalledTimes(1);

    // Post-invalidation read bypasses getFlights and evicts generation 1.
    const fresh = await client.getLimitsSettings(undefined, { bypassSharedRead: true });
    expect(fresh.session_spend_ceiling_nano_usd).toBe(200);
    expect(fetchMock).toHaveBeenCalledTimes(2);

    // Generation 2 opens a new shared flight while generation 1 is still pending.
    const gen2a = client.getLimitsSettings();
    expect(fetchMock).toHaveBeenCalledTimes(3);

    // Settling generation 1 must not delete generation 2's flight entry.
    resolveGen1(jsonResponse({ scope: "global", session_spend_ceiling_nano_usd: 100 }));
    expect((await Promise.all([gen1a, gen1b])).map((r) => r.session_spend_ceiling_nano_usd)).toEqual([100, 100]);

    // A second generation-2 reader still coalesces onto gen2a.
    const gen2b = client.getLimitsSettings();
    expect(fetchMock).toHaveBeenCalledTimes(3);

    resolveGen2(jsonResponse({ scope: "global", session_spend_ceiling_nano_usd: 300 }));
    expect((await Promise.all([gen2a, gen2b])).map((r) => r.session_spend_ceiling_nano_usd)).toEqual([300, 300]);
  });

  it("never deduplicates writes", async () => {
    const fetchMock = vi.fn(async () => jsonResponse({ id: "s1" }));
    vi.stubGlobal("fetch", fetchMock);
    const client = createLycaonClient({
      baseUrl: "http://127.0.0.1:8787",
      apiToken: "token",
    });

    await Promise.all([
      client.updateSession("s1", { title: "one" }),
      client.updateSession("s1", { title: "two" }),
    ]);
    expect(fetchMock).toHaveBeenCalledTimes(2);
  });
});

describe("managed secret writes", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("uses PATCH for metadata and PUT for value replacement", async () => {
    const fetchMock = vi.fn(async () => jsonResponse({ state: "active" }));
    vi.stubGlobal("fetch", fetchMock);
    const client = createLycaonClient({
      baseUrl: "http://127.0.0.1:8787",
      apiToken: "token",
    });
    const details = { name: "Updated fixture", purpose: "Settings test" };
    const replacement = { secret_value: "disposable-fixture" };

    await client.updateProjectManagedSecret("p1", "secret1", details);
    await client.replaceProjectManagedSecretValue("p1", "secret1", replacement);
    await client.holdProjectManagedSecret("p1", "secret1");

    expect(fetchMock.mock.calls).toEqual([
      ["http://127.0.0.1:8787/v1/projects/p1/secrets/secret1", expect.objectContaining({
        method: "PATCH", body: JSON.stringify(details),
      })],
      ["http://127.0.0.1:8787/v1/projects/p1/secrets/secret1/value", expect.objectContaining({
        method: "PUT", body: JSON.stringify(replacement),
      })],
      ["http://127.0.0.1:8787/v1/projects/p1/secrets/secret1/hold", expect.objectContaining({
        method: "POST",
      })],
    ]);
  });
});

describe("detachProjectRoot", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("sends the explicit force query only for confirmed removal", async () => {
    const fetchMock = vi.fn().mockImplementation(async () => new Response(null, { status: 204 }));
    vi.stubGlobal("fetch", fetchMock);
    const client = createLycaonClient({
      baseUrl: "http://127.0.0.1:8787",
      apiToken: "token",
    });

    await expect(client.detachProjectRoot("p1", "r1")).resolves.toBeUndefined();
    await expect(client.detachProjectRoot("p1", "r1", { force: false })).resolves.toBeUndefined();
    await expect(client.detachProjectRoot("p1", "r1", { force: true })).resolves.toBeUndefined();

    await expect(
      client.detachProjectRoot("p1", "r1", {
        force: true,
        dependentsDigest: "abc123",
      }),
    ).resolves.toBeUndefined();

    expect(
      fetchMock.mock.calls.map(([url, init]) => [
        url,
        (init as RequestInit | undefined)?.method,
      ]),
    ).toEqual([
      ["http://127.0.0.1:8787/v1/projects/p1/roots/r1", "DELETE"],
      ["http://127.0.0.1:8787/v1/projects/p1/roots/r1?force=false", "DELETE"],
      ["http://127.0.0.1:8787/v1/projects/p1/roots/r1?force=true", "DELETE"],
      [
        "http://127.0.0.1:8787/v1/projects/p1/roots/r1?force=true&dependents_digest=abc123",
        "DELETE",
      ],
    ]);
  });
});

describe("getContributions", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("sends If-None-Match on a second device fetch", async () => {
    const fetchMock = vi.fn(
      async (_input: RequestInfo | URL, init?: RequestInit) => {
        const match = new Headers(init?.headers).get("If-None-Match");
        if (match) return new Response(null, { status: 304 });
        return jsonResponse({ frame_revision: "frame-1" });
      },
    );
    vi.stubGlobal("fetch", fetchMock);
    const client = createLycaonClient({
      baseUrl: "http://127.0.0.1:8787",
      apiToken: "token",
    });
    await client.getContributions();
    await client.getContributions();
    const second = fetchMock.mock.calls[1]?.[1] as RequestInit | undefined;
    expect(new Headers(second?.headers).get("If-None-Match")).toBe('"frame-1"');
  });
});

describe("review comparison selectors", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("preserves a zero unread boundary and keeps reviewed history separate from scope mode", async () => {
    const fetchMock = vi.fn().mockImplementation(async () => jsonResponse({ in_range: false, location_changed: false }));
    vi.stubGlobal("fetch", fetchMock);
    const client = createLycaonClient({ baseUrl: "http://127.0.0.1:8787", apiToken: "fixture-token" });
    await client.getProjectSourceComparison("p1", {
      fileId: "file", baseline: "presentation", presentationAfterOrdinal: 0,
    });
    const unread = new URL(fetchMock.mock.calls[0]![0] as string).searchParams;
    expect(unread.get("presentation_after_ordinal")).toBe("0");
    expect(unread.has("reviewed_through_ordinal")).toBe(false);
    await client.getProjectSourceComparison("p1", { fileId: "file", reviewedThroughOrdinal: 4 });
    const reviewed = new URL(fetchMock.mock.calls[1]![0] as string).searchParams;
    expect(reviewed.get("reviewed_through_ordinal")).toBe("4");
    expect(reviewed.has("baseline")).toBe(false);
    expect(reviewed.has("presentation_after_ordinal")).toBe(false);
  });
});

describe("cancelProjectRemoval", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("sends DELETE and decodes the removal result from HTTP 202", async () => {
    const acceptedBody = {
      operation_id: "op1",
      project_id: "p1",
      project_state: "unknown",
      cleanup_state: "not_requested",
      extensions: [],
      reason: "",
      failure_code: "",
      documents: 0,
      sessions: 0,
      workers: 0,
      overlays: 0,
      progress: { phase: "preparing", completed: 0, total: 1 },
    };
    const fetchMock = vi.fn(
      async (_input: RequestInfo | URL, _init?: RequestInit) =>
        jsonResponse(acceptedBody, 202),
    );
    vi.stubGlobal("fetch", fetchMock);
    const client = createLycaonClient({
      baseUrl: "http://127.0.0.1:8787",
      apiToken: "token",
    });

    const result = await client.cancelProjectRemoval("p1", "op1");
    expect(result).toEqual(acceptedBody);
    expect(fetchMock).toHaveBeenCalledTimes(1);
    const [url, init] = fetchMock.mock.calls[0]!;
    expect(url).toBe("http://127.0.0.1:8787/v1/projects/p1/removals/op1");
    expect(init?.method).toBe("DELETE");
  });
});

describe("deleteSession", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("names the background commands the person reviewed", async () => {
    const fetchMock = vi.fn(async (_url: string) => new Response(null, { status: 204 }));
    vi.stubGlobal("fetch", fetchMock);
    const client = createLycaonClient({ baseUrl: "http://127.0.0.1:8787", apiToken: "token" });

    await client.deleteSession("s1", { backgroundAdmission: "reviewed", expectedBackgroundProcesses: ["proc-1", "proc-2"] });
    await client.deleteSession("s2", { backgroundAdmission: "uncertain" });

    expect(fetchMock.mock.calls.map(([url]) => url)).toEqual([
      "http://127.0.0.1:8787/v1/sessions/s1?background_admission=reviewed&expected_background_processes=proc-1&expected_background_processes=proc-2",
      "http://127.0.0.1:8787/v1/sessions/s2?background_admission=uncertain",
    ]);
  });
});
