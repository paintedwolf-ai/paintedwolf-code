// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { createRoot, flush } from "solid-js";
import { LycaonApiError } from "../../api/http.ts";
import { closeFind, openFind, registerFindableView, resetFindControllerForTests, setFindQuery, setPrimaryFindableView } from "../../find/find-controller.ts";
import { listFindRevealHosts } from "../../find/find-reveal.ts";
import { bindVirtualListFind } from "../../find/virtual-list-find.ts";
import { setLycaonClientForTest } from "../../platform/connection/app-connection.ts";
import { stubClient } from "../../test/client-fixture.ts";
import type { ToolPartView } from "./tool-part-model.ts";
import { searchToolPart, toolPartFindCorpus } from "./tool-part-find.ts";

afterEach(() => {
  setLycaonClientForTest(null);
  vi.useRealTimers();
  closeFind();
  resetFindControllerForTests();
});

it("keeps each folded call searchable with its own reveal identity", async () => {
 const source = (id:string,text:string):ToolPartView => ({ id,toolCallId:id,assistantMessageId:"assistant",messageId:"result",tool:"command",kind:"command",status:"completed",args:{command:text} });
 const first=source("first","cat first.rs");
 const second=source("second","cat second.rs");
 const row:ToolPartView={...first,commandActivity:{fact:{id:"activity",label:"Read files",subject:"files",group:"Exploring files", headline_tier: 1,phase:"inspect",outcome:"Completed",state:"completed",execution_ids:[],spans:[]},members:[],calls:[first,second],receiptScopes:[]}};
 expect(toolPartFindCorpus(row)).toContain("second.rs");
 const { matches, incomplete }=await searchToolPart(row,undefined,"second.rs",true,new AbortController().signal);
 expect(incomplete).toBe(false);
 expect(matches).toHaveLength(1);
 expect(matches[0]!.toolCallId).toBe("second");
});

it("pages retained tool content, retries once on expired cursor, and marks partial failures incomplete", async () => {
  let attempt = 0;
  const searchChatContent = vi.fn(async (_s: string, _m: string, _r: unknown, _q: string, cursor?: string) => {
    attempt++;
    if (attempt === 1) return { matches: [{ offset: 2, length: 4 }], next_cursor: "c1" };
    if (attempt === 2 && cursor === "c1") throw new LycaonApiError("expired", 409, "cursor_generation_expired");
    if (attempt === 3) return { matches: [{ offset: 2, length: 4 }], next_cursor: "c2" };
    return { matches: [{ offset: 10, length: 4 }], next_cursor: "" };
  });
  setLycaonClientForTest(stubClient({ searchChatContent }));
  const part: ToolPartView = {
    id: "p1", toolCallId: "c1", assistantMessageId: "a1", messageId: "m1", tool: "read", kind: "read", status: "completed",
    args: {}, outputReference: { field: "tool_output", sha256: "h", rows: 2, total_runes: 20, size_bytes: 20, preview_rows: [] },
  };
  const result = await searchToolPart(part, "sess-1", "test", true, new AbortController().signal);
  expect(result).toEqual({
    matches: [
      { from: 2, to: 6, field: "tool_output" },
      { from: 10, to: 14, field: "tool_output" },
    ],
    incomplete: false,
  });
  expect(searchChatContent).toHaveBeenCalledTimes(4);

  setLycaonClientForTest(
    stubClient({
      searchChatContent: () => Promise.reject(new Error("boom")),
    }),
  );
  const partWithHealthyTitle: ToolPartView = { ...part, title: "test output" };
  await expect(
    searchToolPart(partWithHealthyTitle, "sess-1", "test", true, new AbortController().signal),
  ).resolves.toEqual({
    matches: [{ from: 0, to: 4, field: "title" }],
    incomplete: true,
  });

  // Propagates incomplete through bindVirtualListFind up to isIncomplete while retaining healthy matches.
  vi.useFakeTimers();
  const hostEl = document.createElement("div");
  document.body.appendChild(hostEl);
  const unregisterView = registerFindableView({
    id: "test-find",
    kind: "dom",
    label: "Test",
    rootEl: () => hostEl,
  });
  setPrimaryFindableView("test-find");
  const dispose = createRoot((end) => {
    bindVirtualListFind({
      items: () => [partWithHealthyTitle],
      host: () => hostEl,
      enabled: () => true,
      search: (item, query, sensitive, signal) => searchToolPart(item, "sess-1", query, sensitive, signal),
      reveal: () => {},
    });
    return end;
  });
  try {
    flush(() => {
      openFind();
      setFindQuery("test");
    });
    await vi.advanceTimersByTimeAsync(150);
    const registered = listFindRevealHosts().find((host) => host.hostEl() === hostEl);
    expect(registered).toBeDefined();
    expect(registered?.remoteMatches?.()).toEqual([
      { from: 0, to: 4, field: "title", index: 0 },
    ]);
    expect(registered?.isIncomplete?.()).toBe(true);
  } finally {
    dispose();
    unregisterView();
    hostEl.remove();
  }
});
