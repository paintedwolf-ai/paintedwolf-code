// @vitest-environment jsdom
import { createRoot, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { SourceReaderAccess } from "../../../api/source-reader.ts";
import { registerFindRevealHost } from "../../../find/find-reveal.ts";
import { bindReaderFind } from "./source-reader-find.ts";

let capturedReveal: ((index: number) => void) | undefined;

vi.mock("../../../find/find-reveal.ts", () => ({
  registerFindRevealHost: vi.fn((opts: { revealRemoteMatch?: (index: number) => void }) => {
    capturedReveal = opts.revealRemoteMatch;
    return () => { capturedReveal = undefined; };
  }),
}));

vi.mock("../../../find/find-controller.ts", () => ({
  findController: {
    query: () => "needle",
    caseSensitive: () => false,
    isOpen: () => true,
    activeViewId: () => "v1",
    primaryViewId: () => "v1",
  },
  refreshFindResults: vi.fn(),
  isInFindScope: () => true,
}));

describe("bindReaderFind", () => {
  afterEach(() => {
    vi.useRealTimers();
    capturedReveal = undefined;
  });

  it("allows retrying the only match after reveal fails", async () => {
    vi.useFakeTimers();
    const hostEl = document.createElement("div");
    const access = {
      search: vi.fn(async () => ({
        matches: [{ row: 10, from: 0, to: 6 }],
      })),
    } as unknown as SourceReaderAccess;

    const reveal = vi.fn()
      .mockRejectedValueOnce(new Error("transient load failure"))
      .mockResolvedValueOnce(undefined);

    let dispose!: () => void;
    let state!: ReturnType<typeof bindReaderFind>;
    createRoot((end) => {
      dispose = end;
      state = bindReaderFind({
        access: () => access,
        host: () => hostEl,
        reveal,
      });
    });

    try {
      flush();
      expect(registerFindRevealHost).toHaveBeenCalled();
      await vi.advanceTimersByTimeAsync(150);
      expect(capturedReveal).toBeDefined();

      // First reveal attempt fails.
      capturedReveal!(0);
      await vi.advanceTimersByTimeAsync(0);
      expect(reveal).toHaveBeenCalledTimes(1);
      expect(state.error()).toContain("transient load failure");

      // Retrying the same single match (index 0) must run reveal again and clear the error.
      capturedReveal!(0);
      await vi.advanceTimersByTimeAsync(0);
      expect(reveal).toHaveBeenCalledTimes(2);
      expect(state.error()).toBeUndefined();
    } finally {
      dispose();
    }
  });
});
