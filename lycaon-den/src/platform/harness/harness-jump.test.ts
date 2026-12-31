// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { goto, openSearch, switchSession, type JumpDeps } from "./harness-jump.ts";
import {
  resetContributionStoreForTest,
  seedContributionFrameForTest,
} from "../../contributions/contribution-store.ts";
import { STOCK_FRAME } from "../../contributions/stock-frame.generated.ts";
import { seedStockFrame, stockBindingId } from "../../contributions/stock-frame-test.ts";
import {
  resetShortcutPrefsForTests,
  saveShortcutOverride,
} from "../../settings/system/shortcut-prefs.ts";
import {
  attachDispatcher,
  registerCommandHandler,
  resetDispatcherForTests,
} from "../../shortcuts/dispatcher.ts";

afterEach(() => {
  document.body.replaceChildren();
  resetShortcutPrefsForTests();
  resetDispatcherForTests();
  resetContributionStoreForTest();
  vi.unstubAllEnvs();
  vi.unstubAllGlobals();
});

it("selects a stage's other chat, then activates that selected row to show the conversation", async () => {
  vi.stubGlobal("CSS", { escape: (value: string) => value });
  document.body.innerHTML = '<div data-testid="focused-session-list"><button data-session-id="next">Next chat</button></div>';
  let row = document.querySelector("button")!;
  let revealed = false;
  const click = vi.fn(() => {
    if (row.getAttribute("aria-current") === "true") revealed = true;
    else {
      const selected = row.cloneNode(true) as HTMLButtonElement;
      selected.setAttribute("aria-current", "true");
      selected.addEventListener("click", click);
      row.replaceWith(selected);
      row = selected;
    }
  });
  row.addEventListener("click", click);
  const deps: JumpDeps = {
    readState: () => ({ sessionId: revealed ? "next" : null }),
    waitForSettledSession: async () => ({ ok: revealed }),
    liveByTestid: () => revealed ? row : null,
    liveResolve: () => null,
    waitForIdle: async () => ({ ok: true }),
    sendPrompt: async () => ({ ok: true }),
    llmManual: async () => ({ ok: true }),
    llmRespond: async () => ({ ok: true }),
  };
  expect(await switchSession(deps, "next")).toMatchObject({ ok: true, state: { sessionId: "next" } });
  expect(click).toHaveBeenCalledTimes(2);
});

function mountVisibleCrossbar(): HTMLDivElement {
  const el = document.createElement("div");
  el.setAttribute("data-testid", "crossbar");
  el.getClientRects = () =>
    [
      {
        left: 0,
        top: 0,
        width: 400,
        height: 300,
        right: 400,
        bottom: 300,
        x: 0,
        y: 0,
        toJSON: () => ({}),
      },
    ] as unknown as DOMRectList;
  document.body.appendChild(el);
  return el;
}

describe("openSearch", () => {
  it("returns open immediately without dispatching when crossbar is already open", async () => {
    mountVisibleCrossbar();
    const onKeyDown = vi.fn();
    window.addEventListener("keydown", onKeyDown);
    try {
      expect(await openSearch()).toEqual({ ok: true, state: "open" });
      expect(onKeyDown).not.toHaveBeenCalled();
    } finally {
      window.removeEventListener("keydown", onKeyDown);
    }
  });

  it.each([
    {
      runtimePlatform: "macos" as const,
      conflictingNavigator: { platform: "Linux x86_64", userAgent: "Mozilla/5.0 (X11; Linux x86_64)" },
      expectedMeta: true,
      expectedCtrl: false,
    },
    {
      runtimePlatform: "linux" as const,
      conflictingNavigator: { platform: "MacIntel", userAgent: "Mozilla/5.0 (Macintosh; Intel Mac OS X)" },
      expectedMeta: false,
      expectedCtrl: true,
    },
    {
      runtimePlatform: "windows" as const,
      conflictingNavigator: { platform: "MacIntel", userAgent: "Mozilla/5.0 (Macintosh; Intel Mac OS X)" },
      expectedMeta: false,
      expectedCtrl: true,
    },
  ])(
    "drives the real shortcut handler on $runtimePlatform even when navigator.platform conflicts",
    async ({ runtimePlatform, conflictingNavigator, expectedMeta, expectedCtrl }) => {
      seedStockFrame();
      vi.stubEnv("TAURI_ENV_PLATFORM", runtimePlatform);
      vi.stubGlobal("navigator", conflictingNavigator);

      const detach = attachDispatcher();
      const observed: KeyboardEvent[] = [];
      const observer = (event: KeyboardEvent) => observed.push(event);
      window.addEventListener("keydown", observer);
      const unregister = registerCommandHandler("search.open", () => {
        mountVisibleCrossbar();
      });

      try {
        const result = await openSearch();
        expect(result).toMatchObject({ ok: true });
        expect(observed).toHaveLength(1);
        expect(observed[0]!.key).toBe("k");
        expect(observed[0]!.code).toBe("KeyK");
        expect(observed[0]!.metaKey).toBe(expectedMeta);
        expect(observed[0]!.ctrlKey).toBe(expectedCtrl);
        expect(observed[0]!.defaultPrevented).toBe(true);
      } finally {
        unregister();
        window.removeEventListener("keydown", observer);
        detach();
      }
    },
  );

  it("dispatches a remapped search binding through the real shortcut handler", async () => {
    seedStockFrame();
    vi.stubEnv("TAURI_ENV_PLATFORM", "linux");
    vi.stubGlobal("navigator", {
      platform: "MacIntel",
      userAgent: "Mozilla/5.0 (Macintosh; Intel Mac OS X)",
    });
    expect(await saveShortcutOverride(stockBindingId("search-open"), "Mod+J")).toEqual({
      ok: true,
    });

    const detach = attachDispatcher();
    const observed: KeyboardEvent[] = [];
    const observer = (event: KeyboardEvent) => observed.push(event);
    window.addEventListener("keydown", observer);
    const unregister = registerCommandHandler("search.open", () => {
      mountVisibleCrossbar();
    });

    try {
      const result = await openSearch();
      expect(result).toMatchObject({ ok: true });
      expect(observed).toHaveLength(1);
      expect(observed[0]!.key).toBe("j");
      expect(observed[0]!.code).toBe("KeyJ");
      expect(observed[0]!.metaKey).toBe(false);
      expect(observed[0]!.ctrlKey).toBe(true);
      expect(observed[0]!.defaultPrevented).toBe(true);
    } finally {
      unregister();
      window.removeEventListener("keydown", observer);
      detach();
    }
  });

  it("fails clearly without dispatching keydown when the contribution frame is absent", async () => {
    resetContributionStoreForTest();
    const onKeyDown = vi.fn();
    window.addEventListener("keydown", onKeyDown);
    try {
      expect(await openSearch()).toEqual({
        ok: false,
        error: "no active search shortcut binding",
      });
      expect(onKeyDown).not.toHaveBeenCalled();
    } finally {
      window.removeEventListener("keydown", onKeyDown);
    }
  });

  it("fails clearly without dispatching keydown when search has no active binding in the frame", async () => {
    const searchBindingId = stockBindingId("search-open");
    seedContributionFrameForTest({
      ...STOCK_FRAME,
      binding_defaults: STOCK_FRAME.binding_defaults.filter(
        (row) => row.active !== searchBindingId,
      ),
    });
    const onKeyDown = vi.fn();
    window.addEventListener("keydown", onKeyDown);
    try {
      expect(await openSearch()).toEqual({
        ok: false,
        error: "no active search shortcut binding",
      });
      expect(onKeyDown).not.toHaveBeenCalled();
    } finally {
      window.removeEventListener("keydown", onKeyDown);
    }
  });
});

describe("goto prompt-backed scenarios", () => {
  it.each(["mid-stream", "plan-awaiting"] as const)(
    "returns ok:false without awaiting pending LLM when sendPrompt fails in %s",
    async (scenario) => {
      const fetchSpy = vi.fn();
      vi.stubGlobal("fetch", fetchSpy);
      const deps: JumpDeps = {
        readState: () => ({ sessionId: "session-1" }),
        waitForSettledSession: async () => ({ ok: true }),
        liveByTestid: () => null,
        liveResolve: () => null,
        waitForIdle: async () => ({ ok: true }),
        sendPrompt: vi.fn(async () => ({ ok: false, error: "prompt submission was rejected" })),
        llmManual: vi.fn(async () => ({ ok: true })),
        llmRespond: async () => ({ ok: true }),
      };
      const result = await goto(deps, scenario);
      expect(result).toMatchObject({
        ok: false,
        scenario,
        sent: { ok: false, error: "prompt submission was rejected" },
      });
      expect(fetchSpy).not.toHaveBeenCalled();
    },
  );

  it.each(["mid-stream", "plan-awaiting"] as const)(
    "stops before sending when llmManual fails in %s",
    async (scenario) => {
      const fetchSpy = vi.fn();
      vi.stubGlobal("fetch", fetchSpy);
      const sendPrompt = vi.fn(async () => ({ ok: true }));
      const deps: JumpDeps = {
        readState: () => ({ sessionId: "session-1" }),
        waitForSettledSession: async () => ({ ok: true }),
        liveByTestid: () => null,
        liveResolve: () => null,
        waitForIdle: async () => ({ ok: true }),
        sendPrompt,
        llmManual: vi.fn(async () => ({ ok: false, error: "manual mode unavailable" })),
        llmRespond: async () => ({ ok: true }),
      };
      const result = await goto(deps, scenario);
      expect(result).toMatchObject({
        ok: false,
        scenario,
        manual: { ok: false, error: "manual mode unavailable" },
      });
      expect(sendPrompt).not.toHaveBeenCalled();
      expect(fetchSpy).not.toHaveBeenCalled();
    },
  );

  it.each(["mid-stream", "plan-awaiting"] as const)(
    "carries session_id when awaiting pending completion in %s",
    async (scenario) => {
      const fetchSpy = vi.fn(async (_input: RequestInfo | URL) =>
        new Response(JSON.stringify({ pending: true, id: "req-1", session_id: "session-1" }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        }),
      );
      vi.stubGlobal("fetch", fetchSpy);
      const deps: JumpDeps = {
        readState: () => ({ sessionId: "session-1" }),
        waitForSettledSession: async () => ({ ok: true }),
        liveByTestid: () => null,
        liveResolve: () => null,
        waitForIdle: async () => ({ ok: true }),
        sendPrompt: vi.fn(async () => ({ ok: true, messageId: "m-1", operationId: "op-1" })),
        llmManual: vi.fn(async () => ({ ok: true })),
        llmRespond: async () => ({ ok: true }),
      };
      const result = await goto(deps, scenario);
      expect(result).toMatchObject({ ok: true, scenario, pendingId: "req-1" });
      expect(String(fetchSpy.mock.calls[0]?.[0])).toContain(
        "/harness/llm/pending?wait=15000&session_id=session-1",
      );
    },
  );

  it.each(["mid-stream", "plan-awaiting"] as const)(
    "restores auto LLM mode when sendPrompt fails in %s",
    async (scenario) => {
      const fetchSpy = vi.fn();
      vi.stubGlobal("fetch", fetchSpy);
      const llmAuto = vi.fn(async () => ({ ok: true, enabled: true }));
      const deps: JumpDeps = {
        readState: () => ({ sessionId: "session-1" }),
        waitForSettledSession: async () => ({ ok: true }),
        liveByTestid: () => null,
        liveResolve: () => null,
        waitForIdle: async () => ({ ok: true }),
        sendPrompt: vi.fn(async () => ({ ok: false, error: "rejected" })),
        llmAuto,
        llmManual: vi.fn(async () => ({ ok: true })),
        llmRespond: async () => ({ ok: true }),
      };
      const result = await goto(deps, scenario);
      expect(result).toMatchObject({
        ok: false,
        scenario,
        sent: { ok: false, error: "rejected" },
        restored: { ok: true, enabled: true },
      });
      expect(llmAuto).toHaveBeenCalledTimes(1);
      expect(fetchSpy).not.toHaveBeenCalled();
    },
  );

  it.each(["mid-stream", "plan-awaiting"] as const)(
    "aborts dispatch and restores auto mode when active session changes during manual setup in %s",
    async (scenario) => {
      const fetchSpy = vi.fn();
      vi.stubGlobal("fetch", fetchSpy);
      let activeSession = "session-1";
      const sendPrompt = vi.fn(async () => ({ ok: true }));
      const llmAuto = vi.fn(async () => ({ ok: true, enabled: true }));
      const deps: JumpDeps = {
        readState: () => ({ sessionId: activeSession }),
        waitForSettledSession: async () => ({ ok: true }),
        liveByTestid: () => null,
        liveResolve: () => null,
        waitForIdle: async () => ({ ok: true }),
        sendPrompt,
        llmAuto,
        llmManual: vi.fn(async () => {
          activeSession = "session-2";
          return { ok: true };
        }),
        llmRespond: async () => ({ ok: true }),
      };
      const result = await goto(deps, scenario);
      expect(result).toMatchObject({
        ok: false,
        scenario,
        error: "active session changed during manual LLM setup",
      });
      expect(sendPrompt).not.toHaveBeenCalled();
      expect(llmAuto).toHaveBeenCalledTimes(1);
      expect(fetchSpy).not.toHaveBeenCalled();
    },
  );

  it.each([
    {
      label: "timeout (pending: false)",
      response: () =>
        new Response(JSON.stringify({ pending: false }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        }),
    },
    {
      label: "foreign session",
      response: () =>
        new Response(JSON.stringify({ pending: true, id: "req-foreign", session_id: "session-other" }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        }),
    },
    {
      label: "HTTP failure",
      response: () =>
        new Response(JSON.stringify({ error: "server error" }), {
          status: 500,
          headers: { "Content-Type": "application/json" },
        }),
    },
  ])(
    "returns ok:false when pending completion check fails ($label)",
    async ({ response }) => {
      const fetchSpy = vi.fn(async () => response());
      vi.stubGlobal("fetch", fetchSpy);
      const deps: JumpDeps = {
        readState: () => ({ sessionId: "session-1" }),
        waitForSettledSession: async () => ({ ok: true }),
        liveByTestid: () => null,
        liveResolve: () => null,
        waitForIdle: async () => ({ ok: true }),
        sendPrompt: vi.fn(async () => ({ ok: true, messageId: "m-1", operationId: "op-1" })),
        llmAuto: vi.fn(async () => ({ ok: true, enabled: true })),
        llmManual: vi.fn(async () => ({ ok: true })),
        llmRespond: async () => ({ ok: true }),
      };
      for (const scenario of ["mid-stream", "plan-awaiting"] as const) {
        const result = await goto(deps, scenario);
        expect(result).toMatchObject({ ok: false, scenario });
      }
    },
  );
});
