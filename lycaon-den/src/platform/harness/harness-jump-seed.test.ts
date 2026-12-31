// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { goto, type JumpDeps } from "./harness-jump.ts";

function makeDeps(): JumpDeps {
  return {
    readState: () => ({ sessionId: "session-1" }),
    waitForSettledSession: async () => ({ ok: true }),
    liveByTestid: () => null,
    liveResolve: () => null,
    waitForIdle: async () => ({ ok: true }),
    sendPrompt: async () => ({ ok: true }),
    llmManual: async () => ({ ok: true }),
    llmRespond: async () => ({ ok: true }),
  };
}

describe("goto seed failure and wait timeout reporting", () => {
  afterEach(() => {
    document.body.replaceChildren();
    vi.unstubAllGlobals();
  });

  it.each([
    "huge-transcript",
    "checkpoint-held",
    "ask-user",
    "untrusted-content",
    "review-verdict",
    "visual-fixture",
  ] as const)("returns ok:false when %s seed returns HTTP 500", async (scenario) => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () =>
        new Response(JSON.stringify({ error: "seed exploded" }), {
          status: 500,
          headers: { "Content-Type": "application/json" },
        }),
      ),
    );
    const result = await goto(makeDeps(), scenario);
    expect(result).toMatchObject({
      ok: false,
      scenario,
      error: "seed exploded",
      seeded: { ok: false, status: 500 },
    });
  });

  it("returns ok:false when fetch throws a network error during seed", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => {
        throw new TypeError("network down");
      }),
    );
    const result = await goto(makeDeps(), "ask-user");
    expect(result).toMatchObject({
      ok: false,
      scenario: "ask-user",
      error: "network down",
    });
  });

  it("returns ok:false when checkpoint-held times out waiting for tool-approval-card", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () =>
        new Response(JSON.stringify({ ok: true, id: "cp-1" }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        }),
      ),
    );
    const result = await goto(makeDeps(), "checkpoint-held", { timeoutMs: 25 });
    expect(result).toMatchObject({
      ok: false,
      scenario: "checkpoint-held",
    });
  });
});
