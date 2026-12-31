// @vitest-environment jsdom
import { createRoot, createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { LycaonApiError } from "../../../api/http.ts";
import { findMatchCount, openFind, resetFindControllerForTests, setFindQuery } from "../../../find/find-controller.ts";
import { getFindRevealHost, listFindRevealHosts } from "../../../find/find-reveal.ts";
import { bindFindableView } from "../../../find/use-findable-view.ts";
import { bindChatContentFind } from "./chat-content-find.ts";
import type { ChatContentAccess, ChatContentFindPage } from "./chat-content-reader.ts";

afterEach(() => { resetFindControllerForTests(); vi.useRealTimers(); });

const expired = () => new LycaonApiError("Expired", 409, "cursor_generation_expired");
const changed = () => new LycaonApiError("Changed", 409, "chat_content_changed");

function bind(find: ChatContentAccess["find"], refresh?: (access: { setRevision: (value: string) => void }) => void) {
  const [revision, setRevision] = createSignal("r1");
  const access = { revision, find, refresh: vi.fn(async () => refresh?.({ setRevision })) } as unknown as ChatContentAccess;
  const onError = vi.fn();
  const host = document.createElement("div");
  document.body.append(host);
  const dispose = createRoot(dispose => {
    bindFindableView({ id: "chat-content-find-test", root: () => host, primary: true });
    bindChatContentFind({ access: () => access, host: () => host, collapsed: () => false, expand: () => () => {}, reveal: () => {}, onError });
    return dispose;
  });
  flush();
  const matches = () => {
    const found = listFindRevealHosts().find(candidate => candidate.hostEl() === host);
    return found ? getFindRevealHost(found.id)?.remoteMatches?.() ?? [] : [];
  };
  return { access, onError, dispose: () => { dispose(); host.remove(); }, matches };
}

async function search(query: string) {
  flush(() => {
    openFind();
    setFindQuery(query);
  });
  await vi.advanceTimersByTimeAsync(200);
}

describe("chat content Find", () => {
  it("starts over once when the engine expires its cursor", async () => {
    vi.useFakeTimers();
    let firstRun = true;
    const find = vi.fn(async (_query: string, cursor: string | undefined): Promise<ChatContentFindPage> => {
      if (!cursor) return { matches: [{ offset: firstRun ? 1 : 2, length: 1 }], next_cursor: "page-2" };
      if (firstRun) { firstRun = false; throw expired(); }
      return { matches: [{ offset: 9, length: 1 }] };
    });
    const bound = bind(find);
    await search("x");
    expect(find.mock.calls.map(call => call[1])).toEqual([undefined, "page-2", undefined, "page-2"]);
    expect(bound.matches()).toHaveLength(2);
    bound.dispose();
  });

  it("stops after a second expired cursor", async () => {
    vi.useFakeTimers();
    const find = vi.fn(async (_query: string, cursor: string | undefined): Promise<ChatContentFindPage> => {
      if (cursor) throw expired();
      return { matches: [{ offset: 1, length: 1 }], next_cursor: "page-2" };
    });
    const bound = bind(find);
    await search("x");
    expect(find).toHaveBeenCalledTimes(4);
    expect(bound.matches()).toHaveLength(0);
    expect(findMatchCount().incomplete).toBe(true);
    bound.dispose();
  });

  it("refreshes once when the content changes under a search, then reports it", async () => {
    vi.useFakeTimers();
    const find = vi.fn(async (): Promise<ChatContentFindPage> => { throw changed(); });
    let revision = 1;
    const bound = bind(find, ({ setRevision }) => setRevision(`r${++revision}`));
    await search("x");
    await vi.advanceTimersByTimeAsync(200);
    expect(bound.access.refresh).toHaveBeenCalledTimes(1);
    expect(find).toHaveBeenCalledTimes(2);
    expect(bound.onError).toHaveBeenCalledTimes(1);
    expect(findMatchCount().incomplete).toBe(true);
    bound.dispose();
  });

  it("marks a failed search incomplete until a later search answers", async () => {
    vi.useFakeTimers();
    const find = vi.fn(async (query: string): Promise<ChatContentFindPage> => {
      if (query === "x") throw new Error("connection lost");
      return { matches: [] };
    });
    const bound = bind(find);
    await search("x");
    expect(findMatchCount()).toMatchObject({ total: 0, incomplete: true });
    await search("y");
    expect(findMatchCount()).toMatchObject({ total: 0, incomplete: false });
    bound.dispose();
  });
});
