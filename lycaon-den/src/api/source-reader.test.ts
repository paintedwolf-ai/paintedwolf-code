import { expect, it, vi } from "vitest";
import type { LycaonClient } from "./client.ts";
import type { SourceComparisonView } from "./types.ts";
import { currentComparisonAccess, loadComparisonSnapshot, sourceReaderAccess } from "./source-reader.ts";
import { stubClient } from "../test/client-fixture.ts";
import { sourceReaderFixture } from "../test/source-reader-fixture.ts";

it("releases abandoned comparison preparation before the host finishes", async () => {
  const host = sourceReaderFixture();
  const prepared = host.prepare("before\n", "after\n");
  const preparing = { ...prepared.view, state: "preparing" as const, comparison: undefined };
  const release = vi.fn(host.methods.releaseSourceView);
  const read = vi.fn(async () => preparing);
  const client = stubClient({ ...host.methods, createSourceView: async () => preparing,
    getSourceView: read, releaseSourceView: release });
  const controller = new AbortController();
  const pending = loadComparisonSnapshot(client, "project", prepared.source, undefined, controller.signal);
  const rejected = expect(pending).rejects.toMatchObject({ name: "AbortError" });
  await vi.waitFor(() => expect(read).toHaveBeenCalled());
  controller.abort();
  await rejected;
  expect(release).toHaveBeenCalledWith("project", preparing.id);
});

it("releases a late acceptance after the file open was abandoned", async () => {
  const host = sourceReaderFixture();
  const prepared = host.prepare("before\n", "after\n");
  let accept!: (view: typeof prepared.view) => void;
  const open = new Promise<typeof prepared.view>(resolve => { accept = resolve; });
  const release = vi.fn(host.methods.releaseSourceView);
  const client = stubClient({ ...host.methods, createSourceView: () => open, releaseSourceView: release });
  const controller = new AbortController();
  const pending = loadComparisonSnapshot(client, "project", prepared.source, undefined, controller.signal);
  const rejected = expect(pending).rejects.toMatchObject({ name: "AbortError" });
  controller.abort();
  await rejected;
  accept(prepared.view);
  await vi.waitFor(() => expect(release).toHaveBeenCalledWith("project", prepared.view.id));
});

it("pins current content separately for each opening", async () => {
  const host = sourceReaderFixture();
  const first = host.prepare("current one\n", "historical\n");
  const second = host.prepare("current two\n", "historical\n");
  const open = vi.fn().mockResolvedValueOnce(first.view).mockResolvedValueOnce(second.view);
  const client = stubClient({ ...host.methods, createSourceView: open });
  const request = { kind: "retained" as const, view_id: "retained", comparison: "current" as const };
  const a = sourceReaderAccess(client, "project", request);
  expect(await a.summary()).toBe(first.view.comparison?.summary);
  const b = sourceReaderAccess(client, "project", request);
  expect(await b.summary()).toBe(second.view.comparison?.summary);
  expect(await a.summary()).toBe(first.view.comparison?.summary);
  expect(open).toHaveBeenCalledTimes(2);
  expect(open.mock.calls[0]?.[1].source).not.toHaveProperty("before");
});

it("shares preparation while inline and fullscreen presentations remain independent", async () => {
  const host = sourceReaderFixture();
  const reader = host.prepare("before\n", "after\n");
  const open = vi.fn(host.createSourceView);
  const client = stubClient({ ...host.methods, createSourceView: open });
  const first = sourceReaderAccess(client, "project", reader);
  const second = sourceReaderAccess(client, "project", reader);
  expect(first).toBe(second);
  const [inline, fullscreen] = await Promise.all([first.presentation(), second.presentation({ mode: "full" })]);
  await Promise.all([inline.ready(), fullscreen.ready()]);
  expect(inline.state()?.id).not.toBe(fullscreen.state()?.id);
  await fullscreen.unfold(0, 1);
  expect(inline.state()?.intent).toEqual({ mode: "changes" });
  expect(fullscreen.state()?.intent).toEqual({ mode: "full", expanded: [{ start: 0, end: 1 }] });
  expect(open).toHaveBeenCalledTimes(2);
  await inline.close(); await fullscreen.close();
});

it("preserves reference session identity when current comparison has no explicit session", async () => {
  const host = sourceReaderFixture();
  const reader = { ...host.prepare("old\n", "retained\n", "file.ts"), session_id: "chat-session-123" };
  const open = vi.fn(host.createSourceView);
  const client = stubClient({ ...host.methods, createSourceView: open });
  const original = sourceReaderAccess(client, "project", reader);
  const current = currentComparisonAccess(original, client, "project", { root_id: "root-1", path: "file.ts" });
  await current.summary();
  expect(open).toHaveBeenCalled();
  const currentCall = open.mock.calls.find(call => call[1]?.kind === "comparison" && call[1]?.source.kind === "retained" && call[1]?.source.comparison === "current");
  expect(currentCall?.[1]?.session_id).toBe("chat-session-123");
});

it("replaces a failed shared comparison session only on explicit retry", async () => {
  const host = sourceReaderFixture();
  const ready = host.prepare("before\n", "after\n", "retry.ts");
  const failed = {
    ...ready.view,
    id: "failed-view-1",
    state: "failed" as const,
    comparison: undefined,
    failure: { code: "internal_error", message: "temporary backend error" },
  };
  const open = vi.fn()
    .mockResolvedValueOnce(failed)
    .mockImplementation(host.createSourceView);
  const getView = vi.fn(async (project: string, viewId: string) =>
    viewId === failed.id ? failed : host.methods.getSourceView(project, viewId),
  );
  const client = stubClient({ ...host.methods, createSourceView: open, getSourceView: getView });
  const access = sourceReaderAccess(client, "project", ready.source);

  await expect(access.presentation()).rejects.toThrow(/temporary backend error/u);
  expect(open).toHaveBeenCalledTimes(1);

  // Without an explicit retry, asking again does not automatically recreate the failed session.
  await expect(access.presentation()).rejects.toThrow(/temporary backend error/u);
  expect(open).toHaveBeenCalledTimes(1);

  // Explicit retry replaces the failed session so the next presentation succeeds.
  access.retry?.();
  const session = await access.presentation();
  await session.ready();
  expect(open).toHaveBeenCalledTimes(3);
  await session.close();
});

it("preserves copy result and primary error when forked copy cleanup fails", async () => {
  const host = sourceReaderFixture();
  const reader = host.prepare("before\n", "copied-after\n", "copy.ts");
  const release = vi.fn(async () => { throw new Error("cleanup transport failure"); });
  const client = stubClient({ ...host.methods, releaseSourceView: release });
  const access = sourceReaderAccess(client, "project", reader);

  await expect(access.content("after")).resolves.toBe("copied-after\n");
  expect(release).toHaveBeenCalled();

  const failingRows = vi.fn(async () => { throw new Error("primary frame failure"); });
  const failingClient = stubClient({
    ...host.methods,
    getSourceViewRows: failingRows,
    releaseSourceView: release,
  });
  const failingAccess = sourceReaderAccess(failingClient, "project", reader);
  await expect(failingAccess.content("after")).rejects.toThrow("primary frame failure");
});

it("disposes idle readers with transparent recovery and evicts oldest beyond cache bound", async () => {
  vi.useFakeTimers();
  try {
    const host = sourceReaderFixture();
    const first = host.prepare("before\n", "after\n", "idle.ts");
    const open = vi.fn(host.createSourceView);
    const release = vi.fn(host.methods.releaseSourceView);
    const client = stubClient({ ...host.methods, createSourceView: open, releaseSourceView: release });

    const access = sourceReaderAccess(client, "project", first.source);
    await expect(access.summary()).resolves.toEqual(first.view.comparison?.summary);
    expect(release).not.toHaveBeenCalled();

    // Idle timeout closes the underlying master session, and a later read recovers transparently.
    await vi.advanceTimersByTimeAsync(5 * 60_000);
    expect(release).toHaveBeenCalledTimes(1);

    await expect(access.reference()).resolves.toMatchObject({ kind: "reference", source: first.source });
    expect(open).toHaveBeenCalledTimes(2);

    // Filling beyond MAX_READERS (128) evicts the oldest entry and closes its session.
    const releasesBeforeEviction = release.mock.calls.length;
    for (let i = 0; i < 128; i += 1) {
      sourceReaderAccess(client, "project", { kind: "version", version_id: `ver-${i}` });
    }
    expect(release.mock.calls.length).toBe(releasesBeforeEviction + 1);
  } finally {
    vi.useRealTimers();
  }
});

it("opens the comparison with the current file again after its preparation failed", async () => {
  const host = sourceReaderFixture();
  const reader = host.prepare("old\n", "retained\n", "file.ts");
  const failed: SourceComparisonView = {
    ...reader.view, id: "failed-current", state: "failed", comparison: undefined,
    failure: { code: "preparation_failed", message: "temporary backend error" },
  };
  let failures = 1;
  const createSourceView: LycaonClient["createSourceView"] = async (project, request) =>
    request.kind === "comparison" && request.source.kind === "retained" && failures-- > 0
      ? failed : host.createSourceView(project, request);
  const getSourceView: LycaonClient["getSourceView"] = async (project, viewId) =>
    viewId === failed.id ? failed : host.methods.getSourceView(project, viewId);
  const client = stubClient({ ...host.methods, createSourceView, getSourceView });
  const original = sourceReaderAccess(client, "project", reader);
  const current = currentComparisonAccess(original, client, "project", { root_id: "root-1", path: "file.ts" });
  await expect(current.summary()).rejects.toThrow(/temporary backend error/u);

  current.retry?.();
  await expect(current.summary()).resolves.toEqual(reader.view.comparison?.summary);
  await expect(original.summary()).resolves.toEqual(reader.view.comparison?.summary);
});
