import { expect, it, vi } from "vitest";
import { createSourceViewsClient as wireClient } from "../../api/source-views-client.ts";
import { SourceComparisonSession } from "../../api/source-comparison-session.ts";
import { LycaonApiError } from "../../api/http.ts";
import type { SourceComparisonView, SourceTreeView } from "../../api/types.ts";
import { endSourceViewsForChat, receiveSourceViewEvent, resyncSourceViews, SourceViewSession } from "./source-view-session.ts";
import { heldLeaseExpiry } from "../../test/source-view-lease.ts";

const LEASE_EXPIRY = heldLeaseExpiry();

function state(revision = "one", expiresAt = LEASE_EXPIRY): SourceTreeView {
  return { kind: "tree", id: "view", intent_revision: "intent", projection_revision: revision,
    state: "ready", extent: { rows: 1, complete: true }, expires_at: expiresAt,
    workspace_id: "workspace", roots: [], outside_locations: [], loading_directories: 0, intent: {} };
}

const snapshots = new Map<string, SourceTreeView>();
const presentationState = (path: string) => snapshots.get(new URL(path, "http://fixture").pathname.split("/").at(-2)!)!;
function createSourceViewsClient(json: <T>(path: string, init?: RequestInit) => Promise<T>) {
 return wireClient(async <T>(path: string, init?: RequestInit): Promise<T> => {
  if (init?.method === "POST" && path.endsWith("/presentations")) {
   const view = await json<SourceTreeView>(path.slice(0, -14));
   const id = crypto.randomUUID(), saved = structuredClone(view);
   snapshots.set(id, saved);
   return { id, view: saved } as T;
  }
  return json<T>(path, init);
 });
}

it("detaches viewport requests without canceling or releasing the host view", async () => {
  const calls: string[] = [];
  let viewportSignal: AbortSignal | undefined;
  const client = createSourceViewsClient(async <T>(path: string, init?: RequestInit): Promise<T> => {
    calls.push(`${init?.method ?? "GET"} ${path}`);
    if (path.includes("/rows?")) {
      viewportSignal = init?.signal ?? undefined;
      return new Promise<T>((_resolve, reject) => viewportSignal?.addEventListener("abort", () => reject(new DOMException("Canceled", "AbortError")), { once: true }));
    }
    return state() as T;
  });
  const session = new SourceViewSession(client, "project", { kind: "tree", client_id: "window:main", operation_id: "create", workspace_id: "workspace", intent: {} }, frame => ({ rows: frame.rows.length, bytes: 256 }));
  const detach = session.attach();
  await session.refresh();
  const reading = session.frame(0).catch(error => error);
  await vi.waitFor(() => expect(viewportSignal).toBeDefined());
  detach();
  expect(viewportSignal?.aborted).toBe(true);
  expect((await reading).name).toBe("AbortError");
  expect(calls.some(call => call.includes("/cancel") || call.startsWith("DELETE"))).toBe(false);
  expect(session.state()?.id).toBe("view");
  await session.close();
  // Releasing the view releases its presentations with it.
  const deletes = calls.filter(call => call.startsWith("DELETE"));
  expect(deletes).toHaveLength(1);
  expect(deletes[0]).toMatch(/\/source\/views\/view$/);
});

it("keeps a view healthy while the host refuses admission and honors Retry-After", async () => {
  vi.useFakeTimers();
  let refusals = 0;
  const client = createSourceViewsClient(async <T>(_path: string, init?: RequestInit): Promise<T> => {
    if (!init?.method && refusals < 2) { refusals++; throw new LycaonApiError("Busy", 429, "rate_limited", { retryAfterMs: 1000 }); }
    return state() as T;
  });
  const session = new SourceViewSession(client, "project", { kind: "tree", client_id: "window:main", operation_id: "create", workspace_id: "workspace", intent: {} }, frame => ({ rows: frame.rows.length, bytes: 256 }));
  const detach = session.attach();
  try {
    await vi.advanceTimersByTimeAsync(0);
    expect(refusals).toBe(1);
    expect(session.error()).toBeUndefined();
    await vi.advanceTimersByTimeAsync(999);
    expect(refusals).toBe(1);
    await vi.advanceTimersByTimeAsync(1);
    expect(refusals).toBe(2);
    await vi.advanceTimersByTimeAsync(999);
    expect(session.state()?.projection_revision).toBe("one");
    expect(refusals).toBe(2);
    await vi.advanceTimersByTimeAsync(1);
    expect(session.state()?.projection_revision).toBe("one");
    expect(session.error()).toBeUndefined();
  } finally { detach(); await session.close(); vi.useRealTimers(); }
});

it("restarts preparing poll when reopening a detached preparing view", async () => {
  vi.useFakeTimers();
  let reads = 0;
  let ready = false;
  const client = createSourceViewsClient(async <T>(_path: string, init?: RequestInit): Promise<T> => {
    if (!init?.method) reads++;
    return { ...state(ready ? "two" : "one"), state: ready ? "ready" : "preparing" } as T;
  });
  const session = new SourceViewSession(client, "project", { kind: "tree", client_id: "window:main", operation_id: "create", workspace_id: "workspace", intent: {} }, frame => ({ rows: frame.rows.length, bytes: 256 }));
  const detachFirst = session.attach();
  try {
    await vi.advanceTimersByTimeAsync(0);
    expect(session.state()?.state).toBe("preparing");
    expect(reads).toBe(1);
    detachFirst();
    ready = true;
    await vi.advanceTimersByTimeAsync(2000);
    expect(reads).toBe(1);

    const detachSecond = session.attach();
    try {
      await vi.advanceTimersByTimeAsync(1000);
      expect(reads).toBeGreaterThan(1);
      expect(session.state()?.state).toBe("ready");
    } finally { detachSecond(); }
  } finally { await session.close(); vi.useRealTimers(); }
});

it("refetches host progress after returning to a detached stage", async () => {
  let current = state();
  let reads = 0;
  const client = createSourceViewsClient(async <T>(_path: string, init?: RequestInit): Promise<T> => {
    if (!init?.method) reads++;
    return current as T;
  });
  const session = new SourceViewSession(client, "project", { kind: "tree", client_id: "window:main", operation_id: "create", workspace_id: "workspace", intent: {} }, frame => ({ rows: frame.rows.length, bytes: 256 }));
  const detach = session.attach();
  await session.refresh();
  detach();
  const previousReads = reads;
  current = state("two");
  receiveSourceViewEvent({ view_id: "view", kind: "tree", intent_revision: "intent", projection_revision: "two", invalidated: false, terminal: true });
  expect(reads).toBe(previousReads);
  const detachAgain = session.attach();
  await session.refresh();
  expect(session.state()?.projection_revision).toBe("two");
  detachAgain();
  await session.close();
});

it("serializes intent changes using the previously accepted revision", async () => {
  let current = state();
  const client = createSourceViewsClient(async <T>(): Promise<T> => current as T);
  const session = new SourceViewSession(client, "project", { kind: "tree", client_id: "window:main", operation_id: "create", workspace_id: "workspace", intent: {} }, frame => ({ rows: frame.rows.length, bytes: 256 }));
  const revisions: string[] = [];
  await Promise.all(["two", "three"].map(revision => session.mutate(async previous => {
    revisions.push(previous.intent_revision);
    current = { ...current, intent_revision: revision, projection_revision: revision };
    return current;
  })));
  expect(revisions).toEqual(["intent", "two"]);
  expect(session.state()?.intent_revision).toBe("three");
  await session.close();
});

it("keeps the presented coordinates while the head moves, and adopts only through an anchored follow", async () => {
  let current = state();
  const strict: string[] = [];
  const released: string[] = [];
  const client = createSourceViewsClient(async <T>(path: string, init?: RequestInit): Promise<T> => {
    if (init?.method === "DELETE") released.push(path);
    if (path.includes("/rows?")) {
      // A retained presentation fixes both rows and extent.
      const revision = presentationState(path).projection_revision;
      strict.push(revision);
      return { kind: "tree", view_id: "view", projection_revision: revision,
        intent_revision: "intent", extent: { rows: revision === "one" ? 1 : 2, complete: true }, span: { start: 0, end: 1 }, ancestors: [],
        anchor: { root_id: "root", path: "." }, rows: [{ address: { root_id: "root", path: "." }, name: revision, kind: "directory", depth: 0, expanded: true }] } as T;
    }
    return current as T;
  });
  const session = new SourceViewSession(client, "project", { kind: "tree", client_id: "window:main", operation_id: "create", workspace_id: "workspace", intent: {} }, frame => ({ rows: frame.rows.length, bytes: 256 }));
  const detach = session.attach(); await session.refresh(); await session.frame(0);
  const published = session.presentation();
  const releasePaint = session.retainPresentation(published.id!);
  await session.refresh();
  expect(session.presentation()).toEqual(published);
  current = { ...state("two"), extent: { rows: 2, complete: true } }; await session.refresh();
  expect(session.state()?.projection_revision).toBe("two");
  expect(session.presentation().state?.projection_revision).toBe("one");
  expect(session.presentation().state?.extent.rows).toBe(1);
  await session.frame(0);
  expect(strict).toEqual(["one", "one"].slice(0, strict.length));
  expect(session.presentation().state?.projection_revision).toBe("one");
  await session.frameAt({ root_id: "root", path: "." });
  expect(session.presentation().state?.projection_revision).toBe("two");
  expect(session.presentation().state?.extent.rows).toBe(2);
  expect(session.presentation().frames[0]?.projection_revision).toBe("two");
  expect(released.some(path => path.endsWith(published.id!))).toBe(false);
  releasePaint();
  await vi.waitFor(() => expect(released.some(path => path.endsWith(published.id!))).toBe(true));
  detach(); await session.close();
});

it("reacquires an expired presentation without reopening its view", async () => {
  let expired = false;
  let creates = 0;
  const client = createSourceViewsClient(async <T>(path: string, init?: RequestInit): Promise<T> => {
    if (init?.method === "POST") creates++;
    if (path.includes("/rows?")) {
      if (expired) { expired = false; throw Object.assign(new Error("Expired"), { code: "source_view_not_found" }); }
      const start = Number(new URL(path, "http://fixture").searchParams.get("offset"));
      return { kind: "tree", view_id: "view", projection_revision: "one", intent_revision: "intent", extent: { rows: 400, complete: true },
        span: { start, end: start + 1 }, ancestors: [], anchor: { root_id: "root", path: "." },
        rows: [{ address: { root_id: "root", path: "." }, name: "repo", kind: "directory", depth: 0, expanded: true }] } as T;
    }
    return { ...state(), extent: { rows: 400, complete: true } } as T;
  });
  const session = new SourceViewSession(client, "project", { kind: "tree", client_id: "window:main", operation_id: "create", workspace_id: "workspace", intent: {} }, frame => ({ rows: frame.rows.length, bytes: 256 }));
  const detach = session.attach();
  try {
    await session.frame(0);
    expired = true;
    expect((await session.frame(200)).span.start).toBe(200);
    expect(creates).toBe(1);
  } finally { detach(); await session.close(); }
});

it("adopts a newer anchored frame atomically while discovery advances", async () => {
  let current = { ...state("published"), extent: { rows: 11, complete: true } };
  const client = createSourceViewsClient(async <T>(path: string): Promise<T> => {
    if (path.includes("/rows?")) {
      expect(new URL(path, "http://fixture").searchParams.has("anchor")).toBe(true);
      current = state("published");
      return { kind: "tree", view_id: "view", intent_revision: "intent", projection_revision: "published",
        extent: { rows: 11, complete: true }, span: { start: 10, end: 11 }, ancestors: [],
        anchor: { root_id: "root", path: "selected.ts" }, rows: [{ address: { root_id: "root", path: "selected.ts" }, name: "selected.ts", kind: "file", depth: 1, expanded: false }] } as T;
    }
    return current as T;
  });
  const session = new SourceViewSession(client, "project", { kind: "tree", client_id: "window:main", operation_id: "create", workspace_id: "workspace", intent: {} }, frame => ({ rows: frame.rows.length, bytes: 256 }));
  const detach = session.attach(); await session.refresh();
  const frame = await session.frameAt({ root_id: "root", path: "selected.ts" });
  expect(frame.span.start).toBe(10);
  expect(session.presentation().state?.projection_revision).toBe("published");
  expect(session.presentation().frames.map(held => held.projection_revision)).toEqual(["published"]);
  detach(); await session.close();
});

it("coalesces repeated invalidations without postponing the next refresh", async () => {
  vi.useFakeTimers();
  let reads = 0;
  const client = createSourceViewsClient(async <T>(_path: string, init?: RequestInit): Promise<T> => {
    if (!init?.method) reads++;
    return state() as T;
  });
  const session = new SourceViewSession(client, "project", { kind: "tree", client_id: "window:main", operation_id: "create", workspace_id: "workspace", intent: {} }, frame => ({ rows: frame.rows.length, bytes: 256 }));
  const detach = session.attach();
  try {
    await session.refresh();
    const before = reads;
    for (let i = 0; i < 10; i++) { session.invalidate(); await vi.advanceTimersByTimeAsync(20); }
    expect(reads).toBe(before);
    await vi.advanceTimersByTimeAsync(50);
    expect(reads).toBe(before + 1);
  } finally { detach(); await session.close(); vi.useRealTimers(); }
});

it("a reconnect resynchronizes active views and marks detached views for return", async () => {
  let current = state();
  let reads = 0;
  const client = createSourceViewsClient(async <T>(_path: string, init?: RequestInit): Promise<T> => {
    if (!init?.method) reads++;
    return current as T;
  });
  const session = new SourceViewSession(client, "project", { kind: "tree", client_id: "window:main", operation_id: "create", workspace_id: "workspace", intent: {} }, frame => ({ rows: frame.rows.length, bytes: 256 }));
  const detach = session.attach(); await session.refresh();
  current = state("two"); resyncSourceViews("project");
  await vi.waitFor(() => expect(session.state()?.projection_revision).toBe("two"));
  detach(); const previousReads = reads;
  current = state("three"); resyncSourceViews("project");
  expect(reads).toBe(previousReads);
  const again = session.attach(); await session.refresh();
  expect(session.state()?.projection_revision).toBe("three");
  again(); await session.close();
});

it("reads a preparing view again when its readiness event does not arrive", async () => {
  vi.useFakeTimers();
  let current: SourceTreeView = { ...state(), state: "preparing" };
  const client = createSourceViewsClient(async <T>(): Promise<T> => current as T);
  const session = new SourceViewSession(client, "project", { kind: "tree", client_id: "window:main", operation_id: "create", workspace_id: "workspace", intent: {} }, frame => ({ rows: frame.rows.length, bytes: 256 }));
  try {
    const ready = session.ready();
    await vi.advanceTimersByTimeAsync(300);
    expect(session.state()?.state).toBe("preparing");
    current = state("ready");
    await vi.advanceTimersByTimeAsync(1_000);
    expect((await ready).state).toBe("ready");
  } finally { await session.close(); vi.useRealTimers(); }
});

it("preparation waiters can cancel independently without canceling the accepted view", async () => {
  let current: SourceTreeView = { ...state(), state: "preparing" };
  const calls: string[] = [];
  const client = createSourceViewsClient(async <T>(path: string, init?: RequestInit): Promise<T> => {
    calls.push(`${init?.method ?? "GET"} ${path}`);
    return current as T;
  });
  const session = new SourceViewSession(client, "project", { kind: "tree", client_id: "window:main", operation_id: "create", workspace_id: "workspace", intent: {} }, frame => ({ rows: frame.rows.length, bytes: 256 }));
  const abort = new AbortController();
  const first = session.ready(abort.signal).catch(error => error.name);
  const second = session.ready();
  abort.abort(); expect(await first).toBe("AbortError");
  current = state("ready"); await session.refresh();
  expect((await second).state).toBe("ready");
  expect(calls.some(call => call.includes("/cancel") || call.startsWith("DELETE"))).toBe(false);
  await session.close();
});


it("reopens an evicted view when a frame first discovers it expired", async () => {
  let current = state();
  let evicted = false;
  let creates = 0;
  const client = createSourceViewsClient(async <T>(path: string, init?: RequestInit): Promise<T> => {
    if (init?.method === "POST") {
      creates++;
      current = { ...state(), id: `view-${creates}` };
      evicted = false;
      return current as T;
    }
    if (init?.method === "DELETE") return undefined as T;
    if (evicted) throw Object.assign(new Error("View expired"), { code: "source_view_not_found" });
    if (path.includes("/rows?")) return { kind: "tree", view_id: current.id,
      projection_revision: current.projection_revision, intent_revision: current.intent_revision,
      extent: current.extent, span: { start: 0, end: 1 }, ancestors: [],
      anchor: { root_id: "root", path: "." }, rows: [] } as T;
    return current as T;
  });
  const session = new SourceViewSession(client, "project", { kind: "tree", client_id: "window:main", operation_id: "create", workspace_id: "workspace", intent: {} }, frame => ({ rows: frame.rows.length, bytes: 256 }));
  const detach = session.attach();
  try {
    await session.refresh();
    evicted = true;
    expect((await session.frame(0)).view_id).toBe("view-2");
    expect(creates).toBe(2);
    expect(session.error()).toBeUndefined();
  } finally { detach(); await session.close(); }
});

it("keeps a pending replacement acquisition when an outgoing page finishes", async () => {
  let current = { ...state("one"), extent: { rows: 400, complete: true } };
  let releaseReplacement!: () => void;
  const waiting = new Promise<void>(resolve => { releaseReplacement = resolve; });
  let acquiring = false;
  const releases: string[] = [];
  const retained = new Map<string, SourceTreeView>();
  const client = wireClient(async <T>(path: string, init?: RequestInit): Promise<T> => {
    if (path.endsWith("/presentations") && init?.method === "POST") {
      const view = structuredClone(current), id = view.projection_revision;
      retained.set(id, view);
      if (id === "two") { acquiring = true; await waiting; }
      return { id, view } as T;
    }
    if (init?.method === "DELETE") { releases.push(path); return undefined as T; }
    if (path.includes("/rows?")) {
      const url = new URL(path, "http://fixture");
      const id = url.pathname.split("/presentations/")[1]!.split("/")[0]!;
      const view = retained.get(id)!;
      const start = Number(url.searchParams.get("offset") ?? 0);
      return { kind: "tree", view_id: view.id, intent_revision: view.intent_revision,
        projection_revision: view.projection_revision, extent: view.extent,
        span: { start, end: start + 1 }, ancestors: [], anchor: { root_id: "root", path: "." },
        rows: [{ address: { root_id: "root", path: "." }, name: id, kind: "directory", depth: 0, expanded: true }] } as T;
    }
    return current as T;
  });
  const session = new SourceViewSession(client, "project", { kind: "tree", client_id: "window:main", operation_id: "create", workspace_id: "workspace", intent: {} }, frame => ({ rows: frame.rows.length, bytes: 256 }));
  const detach = session.attach();
  try {
    await session.frame(0);
    current = { ...current, projection_revision: "two" };
    await session.refresh();
    const replacement = session.frameAt({ root_id: "root", path: "." });
    await vi.waitFor(() => expect(acquiring).toBe(true));
    await session.frame(200);
    expect(session.presentation().state?.projection_revision).toBe("one");
    expect(releases).toEqual([]);
    releaseReplacement();
    expect((await replacement).projection_revision).toBe("two");
    expect(session.presentation().state?.projection_revision).toBe("two");
    await vi.waitFor(() => expect(releases).toEqual(["/v1/projects/project/source/views/view/presentations/one"]));
  } finally { releaseReplacement(); detach(); await session.close(); }
});

it("cancels an acquisition waiter without cancelling the shared acquisition", async () => {
  let release!: (value: { id: string; view: SourceTreeView }) => void;
  const acquisition = new Promise<{ id: string; view: SourceTreeView }>(resolve => { release = resolve; });
  const base = createSourceViewsClient(async <T>(): Promise<T> => state() as T);
  const acquire = vi.fn(() => acquisition);
  const client = { ...base, createSourcePresentation: acquire, getSourceViewRows: vi.fn(async () => ({
    kind: "tree" as const, view_id: "view", intent_revision: "intent", projection_revision: "one",
    sections: [{ kind: "project" as const, start: 0 }],
    extent: { rows: 1, complete: true }, span: { start: 0, end: 1 }, ancestors: [],
    anchor: { root_id: "root", path: "." }, rows: [],
  })) };
  const session = new SourceViewSession(client, "project", { kind: "tree", client_id: "window:main", operation_id: "create", workspace_id: "workspace", intent: {} }, frame => ({ rows: frame.rows.length, bytes: 256 }));
  const detach = session.attach();
  try {
    await session.ready();
    const abort = new AbortController();
    const first = session.frameAt({ root_id: "root", path: "." }, abort.signal);
    const cancelled = expect(first).rejects.toMatchObject({ name: "AbortError" });
    const second = session.frameAt({ root_id: "root", path: "." });
    await vi.waitFor(() => expect(acquire).toHaveBeenCalledTimes(1));
    abort.abort(); await cancelled;
    expect(client.getSourceViewRows).not.toHaveBeenCalled();
    release({ id: "presentation", view: state() });
    await second;
    expect(acquire).toHaveBeenCalledTimes(1);
    expect(client.getSourceViewRows).toHaveBeenCalledTimes(1);
  } finally { release({ id: "presentation", view: state() }); detach(); await session.close(); }
});

it.each(["expired", "failed", "failed after refresh"] as const)("applies collapse after replacing a %s view without waiting for coverage or cleanup", async outcome => {
  const preparing: SourceTreeView = { ...state(), id: "replacement", state: "preparing", extent: { rows: 0, complete: false } };
  let creates = 0;
  let finishCleanup!: () => void;
  const cleanup = new Promise<void>(resolve => { finishCleanup = resolve; });
  const client = createSourceViewsClient(async <T>(path: string, init?: RequestInit): Promise<T> => {
    if (init?.method === "POST") creates++;
    if (init?.method === "DELETE" && path.endsWith("/view")) await cleanup;
    return (creates > 1 ? preparing : { ...state(), state: outcome === "failed" || outcome === "failed after refresh" && !init?.method ? "failed" : "ready" }) as T;
  });
  const session = new SourceViewSession(client, "project", { kind: "tree", client_id: "window:main", operation_id: "create", workspace_id: "workspace", intent: {} }, frame => ({ rows: frame.rows.length, bytes: 256 }));
  const attempts: string[] = [];
  try {
    await session.open();
    const result = await session.mutate(async previous => {
      attempts.push(previous.id);
      if (previous.id === "view") throw Object.assign(new Error("Unavailable"), { code: outcome === "expired" ? "source_view_not_found" : "source_view_preparing" });
      return { ...previous, state: "ready", extent: { rows: 1, complete: true } };
    }, { restartFailed: true });
    expect(attempts).toEqual(outcome === "failed" ? ["replacement"] : ["view", "replacement"]);
    expect(result.state).toBe("ready");
  } finally { finishCleanup(); await session.close(); }
});

it("retries command admission during initialization without requiring complete coverage", async () => {
  vi.useFakeTimers();
  const current: SourceTreeView = { ...state(), state: "preparing", extent: { rows: 0, complete: false } };
  const client = createSourceViewsClient(async <T>(): Promise<T> => current as T);
  const session = new SourceViewSession(client, "project", { kind: "tree", client_id: "window:main", operation_id: "create", workspace_id: "workspace", intent: {} }, frame => ({ rows: frame.rows.length, bytes: 256 }));
  const apply = vi.fn(async (previous: SourceTreeView): Promise<SourceTreeView> => {
    if (apply.mock.calls.length === 1) throw Object.assign(new Error("Initializing"), { code: "source_view_preparing" });
    return { ...previous, state: "ready" };
  });
  try {
    const result = session.mutate(apply);
    await vi.advanceTimersByTimeAsync(249);
    expect(apply).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(1);
    expect((await result).state).toBe("ready");
    expect(apply).toHaveBeenCalledTimes(2);
  } finally { await session.close(); vi.useRealTimers(); }
});

it("cancels a readiness waiter while the shared view is still being created", async () => {
  let release!: (value: SourceTreeView) => void;
  const creating = new Promise<SourceTreeView>(resolve => { release = resolve; });
  const base = createSourceViewsClient(async <T>(): Promise<T> => state() as T);
  const client = { ...base, createSourceView: vi.fn(() => creating) };
  const session = new SourceViewSession(client, "project", { kind: "tree", client_id: "window:main", operation_id: "create", workspace_id: "workspace", intent: {} }, frame => ({ rows: frame.rows.length, bytes: 256 }));
  try {
    const abort = new AbortController();
    const first = session.ready(abort.signal);
    const cancelled = expect(first).rejects.toMatchObject({ name: "AbortError" });
    const second = session.ready();
    abort.abort(); await cancelled;
    release(state());
    expect((await second).state).toBe("ready");
    expect(client.createSourceView).toHaveBeenCalledTimes(1);
  } finally { release(state()); await session.close(); }
});

it("replaces an expired view on source_workspace_mismatch during refresh and carries latest accepted disclosure without tight loops", async () => {
  const acceptedDisclosure = {
    address: { root_id: "root", path: "src" },
    open: true,
    recursive: false,
  };
  let creates = 0;
  let mismatchGets = 0;
  let mismatch = false;
  const createBodies: Array<{ operation_id?: string; intent?: SourceTreeView["intent"] }> = [];
  const client = createSourceViewsClient(async <T>(_path: string, init?: RequestInit): Promise<T> => {
    if (init?.method === "POST") {
      creates++;
      const body = JSON.parse(String(init.body ?? "{}")) as {
        operation_id?: string;
        intent?: SourceTreeView["intent"];
      };
      createBodies.push(body);
      return { ...state(), id: `view-${creates}`, intent: body.intent ?? {} } as T;
    }
    if (init?.method === "DELETE") return undefined as T;
    if (mismatch && creates === 1) {
      mismatchGets++;
      throw new LycaonApiError("Workspace mismatch", 409, "source_workspace_mismatch");
    }
    return {
      ...state(),
      id: `view-${creates}`,
      intent: createBodies[creates - 1]?.intent ?? {},
    } as T;
  });
  const session = new SourceViewSession(
    client,
    "project",
    { kind: "tree", client_id: "window:main", operation_id: "create", workspace_id: "workspace", intent: {} },
    frame => ({ rows: frame.rows.length, bytes: 256 }),
  );
  try {
    await session.open();
    await session.mutate(async previous => ({
      ...previous,
      intent_revision: "intent-2",
      intent: { disclosures: [acceptedDisclosure] },
    }));
    mismatch = true;
    const detach = session.attach();
    try {
      const refreshed = await session.refresh();
      expect(creates).toBe(2);
      expect(mismatchGets).toBe(1);
      expect(createBodies[0]?.intent).toEqual({});
      expect(createBodies[1]?.intent).toEqual({ disclosures: [acceptedDisclosure] });
      expect(createBodies[1]?.operation_id).not.toBe(createBodies[0]?.operation_id);
      expect(refreshed.id).toBe("view-2");
      expect(session.state()?.id).toBe("view-2");
      expect(session.state()?.intent).toEqual({ disclosures: [acceptedDisclosure] });
      expect(session.error()).toBeUndefined();
    } finally {
      detach();
    }
  } finally {
    await session.close();
  }
});


const treeRequest = (sessionId?: string) => ({ kind: "tree" as const, client_id: "window:main", operation_id: "create", workspace_id: "workspace",
  ...(sessionId ? { session_id: sessionId } : {}), intent: {} });

it("reopens an expired view with the latest accepted disclosure and never reads not_found as expiry", async () => {
  const acceptedDisclosure = {
    address: { root_id: "root", path: "lib" },
    open: true,
    recursive: false,
  };
  let creates = 0;
  let expired = false;
  const createBodies: Array<{ operation_id?: string; intent?: SourceTreeView["intent"] }> = [];
  const client = createSourceViewsClient(async <T>(path: string, init?: RequestInit): Promise<T> => {
    if (path.endsWith("/apply")) throw new LycaonApiError("File edit not found.", 404, "not_found");
    if (init?.method === "POST") {
      creates++;
      const body = JSON.parse(String(init.body ?? "{}")) as {
        operation_id?: string;
        intent?: SourceTreeView["intent"];
      };
      createBodies.push(body);
      return { ...state(), id: `view-${creates}`, intent: body.intent ?? {} } as T;
    }
    if (init?.method === "DELETE") return undefined as T;
    if (expired && creates === 1) {
      expired = false;
      throw new LycaonApiError("Expired", 404, "source_view_not_found");
    }
    return {
      ...state(),
      id: `view-${creates}`,
      intent: createBodies[creates - 1]?.intent ?? {},
    } as T;
  });
  const session = new SourceViewSession(client, "project", treeRequest(), frame => ({ rows: frame.rows.length, bytes: 256 }));
  try {
    await session.open();
    await session.mutate(async previous => ({
      ...previous,
      intent_revision: "intent-2",
      intent: { disclosures: [acceptedDisclosure] },
    }));
    expired = true;
    const detach = session.attach();
    try {
      await vi.waitFor(() => expect(session.state()?.id).toBe("view-2"));
      expect(createBodies[0]?.intent).toEqual({});
      expect(createBodies[1]?.intent).toEqual({ disclosures: [acceptedDisclosure] });
      expect(createBodies[1]?.operation_id).not.toBe(createBodies[0]?.operation_id);
      expect(session.error()).toBeUndefined();
      const failed = await session.mutate(async previous => client.applySourceViewIntent("project", previous.id,
        { kind: "tree", operation_id: "reveal", expected_intent_revision: previous.intent_revision, command: { kind: "reveal", address: { root_id: "r", path: "gone.ts" } } })).catch(error => error);
      expect(failed).toMatchObject({ code: "not_found" });
      expect(creates).toBe(2);
    } finally {
      detach();
    }
  } finally {
    await session.close();
  }
});

it("ends with its chat: session_not_found closes the view as superseded work, not a failure", async () => {
  const calls: string[] = [];
  let chatDeleted = false;
  const client = createSourceViewsClient(async <T>(path: string, init?: RequestInit): Promise<T> => {
    calls.push(`${init?.method ?? "GET"} ${path}`);
    if (init?.method === "DELETE") return undefined as T;
    if (chatDeleted) throw new LycaonApiError("This chat no longer exists.", 404, "session_not_found");
    return state() as T;
  });
  const session = new SourceViewSession(client, "project", treeRequest("chat-1"), frame => ({ rows: frame.rows.length, bytes: 256 }));
  const detach = session.attach();
  await vi.waitFor(() => expect(session.state()?.id).toBe("view"));
  chatDeleted = true;
  const refreshed = await session.refresh().catch(error => error);
  expect(refreshed.name).toBe("AbortError");
  expect(session.isReleased()).toBe(true);
  await vi.waitFor(() => expect(calls.filter(call => call.startsWith("POST"))).toHaveLength(1));
  expect(calls.some(call => call.startsWith("DELETE") && call.endsWith("/source/views/view"))).toBe(true);
  const reading = await session.ready().catch(error => error);
  expect(reading.name).toBe("AbortError");
  detach();
});

it("a deleted chat ends only the views it addressed", async () => {
  const client = createSourceViewsClient(async <T>(_path: string, init?: RequestInit): Promise<T> =>
    (init?.method === "DELETE" ? undefined : state()) as T);
  const addressed = new SourceViewSession(client, "project", treeRequest("chat-1"), frame => ({ rows: frame.rows.length, bytes: 256 }));
  const other = new SourceViewSession(client, "project", treeRequest("chat-2"), frame => ({ rows: frame.rows.length, bytes: 256 }));
  const unaddressed = new SourceViewSession(client, "project", treeRequest(), frame => ({ rows: frame.rows.length, bytes: 256 }));
  await Promise.all([addressed.open(), other.open(), unaddressed.open()]);
  endSourceViewsForChat("chat-1");
  await vi.waitFor(() => expect(addressed.isReleased()).toBe(true));
  expect(other.isReleased()).toBe(false);
  expect(unaddressed.isReleased()).toBe(false);
  endSourceViewsForChat("chat-1");
  await Promise.all([other.close(), unaddressed.close()]);
});

it("a readiness wait on a detached view makes no request while the host lease holds", async () => {
  vi.useFakeTimers();
  const held = new Date(Date.now() + 10 * 60_000).toISOString();
  let reads = 0;
  const client = createSourceViewsClient(async <T>(_path: string, init?: RequestInit): Promise<T> => {
    if (!init?.method) reads++;
    return state("one", held) as T;
  });
  const session = new SourceViewSession(client, "project", { kind: "tree", client_id: "window:main", operation_id: "create", workspace_id: "workspace", intent: {} }, frame => ({ rows: frame.rows.length, bytes: 256 }));
  try {
    const detach = session.attach();
    // The first attach validates the opened handle with one read.
    await vi.advanceTimersByTimeAsync(0);
    expect(reads).toBe(1);
    expect(session.state()?.projection_revision).toBe("one");
    detach();
    await session.ready();
    await session.ready();
    const again = session.attach();
    await session.open();
    await vi.advanceTimersByTimeAsync(59_999);
    expect(reads).toBe(1);
    // Once one lease renewal period elapses on the reopened ready view, renewal fires.
    await vi.advanceTimersByTimeAsync(1);
    expect(reads).toBe(2);
    again();
  } finally { await session.close(); vi.useRealTimers(); }
});

it("attach reads a detached view again once its host lease has lapsed", async () => {
  vi.useFakeTimers();
  const lapsed = new Date(Date.now() + 30_000).toISOString();
  let reads = 0;
  const client = createSourceViewsClient(async <T>(_path: string, init?: RequestInit): Promise<T> => {
    if (!init?.method) reads++;
    return state("one", lapsed) as T;
  });
  const session = new SourceViewSession(client, "project", { kind: "tree", client_id: "window:main", operation_id: "create", workspace_id: "workspace", intent: {} }, frame => ({ rows: frame.rows.length, bytes: 256 }));
  try {
    const detach = session.attach();
    await vi.advanceTimersByTimeAsync(0);
    expect(reads).toBe(1);
    expect(session.state()?.projection_revision).toBe("one");
    detach();
    const again = session.attach();
    await vi.advanceTimersByTimeAsync(0);
    expect(reads).toBe(2);
    again();
  } finally { await session.close(); vi.useRealTimers(); }
});

it("keeps concurrent first pages when the host captures the presentation past the view state", async () => {
  const current = { ...state("one"), extent: { rows: 400, complete: true } };
  let arrived!: () => void, releaseSecond!: () => void;
  const secondArrived = new Promise<void>(resolve => { arrived = resolve; });
  const second = new Promise<void>(resolve => { releaseSecond = resolve; });
  const client = wireClient(async <T>(path: string, init?: RequestInit): Promise<T> => {
    // A projection landed after the view was read; the presentation holds it.
    if (path.endsWith("/presentations") && init?.method === "POST") return { id: "presented", view: { ...current, projection_revision: "two" } } as T;
    if (init?.method === "DELETE") return undefined as T;
    if (path.includes("/rows?")) {
      const start = Number(new URL(path, "http://fixture").searchParams.get("offset") ?? 0);
      if (start === 0) await secondArrived; else { arrived(); await second; }
      return { kind: "tree", view_id: "view", intent_revision: "intent", projection_revision: "two", extent: current.extent,
        span: { start, end: start + 1 }, ancestors: [], anchor: { root_id: "root", path: "." },
        rows: [{ address: { root_id: "root", path: "." }, name: String(start), kind: "directory", depth: 0, expanded: true }] } as T;
    }
    return current as T;
  });
  const session = new SourceViewSession(client, "project", { kind: "tree", client_id: "window:main", operation_id: "create", workspace_id: "workspace", intent: {} }, frame => ({ rows: frame.rows.length, bytes: 256 }));
  const detach = session.attach();
  try {
    await session.ready();
    const first = session.frame(0), next = session.frame(200).catch(error => error);
    expect((await first).projection_revision).toBe("two");
    releaseSecond();
    expect(await next).toMatchObject({ projection_revision: "two", span: { start: 200 } });
  } finally { releaseSecond(); detach(); await session.close(); }
});

it("ignores an echoed ready comparison event at the same revision without scheduling a redundant read", async () => {
  vi.useFakeTimers();
  let current: SourceComparisonView = {
    kind: "comparison",
    id: "cmp-view",
    intent_revision: "intent-1",
    projection_revision: "proj-1",
    state: "ready",
    extent: { rows: 1, complete: true },
    expires_at: LEASE_EXPIRY,
    intent: { mode: "changes" },
  };
  let reads = 0;
  const client = createSourceViewsClient(async <T>(_path: string, init?: RequestInit): Promise<T> => {
    if (!init?.method) reads++;
    return current as T;
  });
  const session = new SourceViewSession(
    client,
    "project",
    {
      kind: "comparison",
      client_id: "window:main",
      operation_id: "create-cmp",
      source: { kind: "text", path: "a.ts", before: "a\n", after: "b\n" },
      intent: { mode: "changes" },
    },
    frame => ({ rows: frame.rows.length, bytes: 256 }),
  );
  const detach = session.attach();
  try {
    await session.ready();
    await vi.advanceTimersByTimeAsync(0);
    const afterInitial = reads;
    expect(afterInitial).toBe(1);

    // Same-revision non-invalidating comparison event is already installed.
    receiveSourceViewEvent({
      view_id: "cmp-view",
      kind: "comparison",
      intent_revision: "intent-1",
      projection_revision: "proj-1",
      invalidated: false,
      terminal: true,
    });
    await vi.advanceTimersByTimeAsync(1_000);
    expect(reads).toBe(afterInitial);

    // A newer projection revision still refreshes.
    current = { ...current, projection_revision: "proj-2" };
    receiveSourceViewEvent({
      view_id: "cmp-view",
      kind: "comparison",
      intent_revision: "intent-1",
      projection_revision: "proj-2",
      invalidated: false,
      terminal: true,
    });
    await vi.advanceTimersByTimeAsync(300);
    expect(reads).toBe(afterInitial + 1);
    expect(session.state()?.projection_revision).toBe("proj-2");

    // An explicit invalidation at the same revision still refreshes.
    receiveSourceViewEvent({
      view_id: "cmp-view",
      kind: "comparison",
      intent_revision: "intent-1",
      projection_revision: "proj-2",
      invalidated: true,
      terminal: true,
    });
    await vi.advanceTimersByTimeAsync(300);
    expect(reads).toBe(afterInitial + 2);
  } finally {
    detach();
    await session.close();
    vi.useRealTimers();
  }
});

it.each(["before", "after"] as const)("retires the preparation timer when the ready event arrives %s the read installs", async order => {
  vi.useFakeTimers();
  const preparing: SourceComparisonView = {
    kind: "comparison",
    id: "cmp-prep",
    intent_revision: "intent-1",
    projection_revision: "proj-0",
    state: "preparing",
    extent: { rows: 0, complete: false },
    expires_at: LEASE_EXPIRY,
    intent: { mode: "changes" },
  };
  const ready: SourceComparisonView = {
    ...preparing,
    projection_revision: "proj-1",
    state: "ready",
    extent: { rows: 1, complete: true },
  };
  let reads = 0;
  let releaseRead!: () => void;
  const readHeld = new Promise<void>(resolve => { releaseRead = resolve; });
  const client = createSourceViewsClient(async <T>(_path: string, init?: RequestInit): Promise<T> => {
    if (init?.method === "POST") return preparing as T;
    if (!init?.method) {
      reads++;
      if (reads === 1) await readHeld;
      return ready as T;
    }
    return ready as T;
  });
  const session = new SourceViewSession(
    client,
    "project",
    {
      kind: "comparison",
      client_id: "window:main",
      operation_id: "create-cmp-prep",
      source: { kind: "text", path: "a.ts", before: "a\n", after: "b\n" },
      intent: { mode: "changes" },
    },
    frame => ({ rows: frame.rows.length, bytes: 256 }),
  );
  const detach = session.attach();
  try {
    await vi.waitFor(() => expect(reads).toBe(1));
    const announceReady = () => receiveSourceViewEvent({
      view_id: "cmp-prep",
      kind: "comparison",
      intent_revision: "intent-1",
      projection_revision: "proj-1",
      invalidated: false,
      terminal: true,
    });
    if (order === "before") announceReady();
    releaseRead();
    await session.ready();
    if (order === "after") announceReady();
    await vi.advanceTimersByTimeAsync(1_000);
    expect(reads).toBe(1);
  } finally {
    releaseRead();
    detach();
    await session.close();
    vi.useRealTimers();
  }
});

it("holds interest across unattached search so an expired view is reopened instead of failing", async () => {
  let creates = 0;
  let searchCalls = 0;
  let expired = false;
  let current: SourceComparisonView = {
    kind: "comparison",
    id: "cmp-1",
    intent_revision: "intent-1",
    projection_revision: "proj-1",
    state: "ready",
    extent: { rows: 2, complete: true },
    expires_at: LEASE_EXPIRY,
    comparison: {
      in_range: true,
      location_changed: false,
      summary: {
        before: { path: "a.ts", lines: 2, sha256: "a", availability: "available" },
        after: { path: "a.ts", lines: 2, sha256: "b", availability: "available" },
        rows: 2,
        added: 1,
        removed: 0,
        change_areas: [],
        change_area_count: 1,
      },
    },
    intent: { mode: "changes" },
  };
  const client = createSourceViewsClient(async <T>(path: string, init?: RequestInit): Promise<T> => {
    if (init?.method === "POST") {
      creates++;
      current = { ...current, id: `cmp-${creates}` };
      expired = false;
      return current as T;
    }
    if (init?.method === "DELETE") return undefined as T;
    if (expired) {
      throw Object.assign(new Error("View expired"), { code: "source_view_not_found" });
    }
    if (path.includes("/search?")) {
      searchCalls++;
      if (searchCalls === 1) {
        expired = true;
        throw Object.assign(new Error("View expired"), { code: "source_view_not_found" });
      }
      return {
        kind: "comparison",
        view_id: current.id,
        intent_revision: current.intent_revision,
        projection_revision: current.projection_revision,
        query: "needle",
        case_sensitive: false,
        matches: [{ row: 1, start: 0, end: 6 }],
        total: 1,
        complete: true,
      } as T;
    }
    return current as T;
  });

  const session = new SourceComparisonSession(
    client,
    "project",
    { kind: "text", path: "a.ts", before: "a\n", after: "needle\n" },
  );
  try {
    // No attach() held by caller: search must still hold interest so an expired view reopens.
    const page = await session.search("needle", undefined, false);
    expect(creates).toBe(2);
    expect(searchCalls).toBe(2);
    expect(page.view_id).toBe("cmp-2");
    expect(page.matches).toHaveLength(1);
  } finally {
    await session.close();
  }
});
