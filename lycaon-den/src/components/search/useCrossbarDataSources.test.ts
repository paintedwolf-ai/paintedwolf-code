import { createRoot, createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { LycaonClient } from "../../api/client.ts";
import { applyFilesBufferLoad } from "../../files/documents/project-files-buffer-io.ts";
import { openFilesBuffer, resetProjectFilesForTests } from "../../files/documents/project-files-buffer-lifecycle.ts";
import { recordOutsideRoot } from "../../files/source/outside-namespace.ts";
import { resetSourceSymbolsCacheForTests } from "../../files/source/source-symbols-cache.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { DEFAULT_SEARCH_MATCH_PREFS } from "../../search/search-match-prefs.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { useCrossbarDataSources } from "./useCrossbarDataSources.ts";

vi.mock("../../platform/connection/app-connection.ts", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../platform/connection/app-connection.ts")>();
  return { ...actual, getLycaonClient: vi.fn(() => null) };
});

describe("useCrossbarDataSources outside file symbols", () => {
  afterEach(() => {
    vi.mocked(getLycaonClient).mockReturnValue(null);
    resetProjectFilesForTests();
    resetSourceSymbolsCacheForTests();
    vi.useRealTimers();
  });

  it("forwards fileId for an outside buffer and reacts cleanly to late registration", async () => {
    vi.useFakeTimers();
    const list = vi.fn<LycaonClient["listProjectSourceSymbols"]>(async () => ({
      sha256: "sha-crossbar",
      symbols: [{ name: "outsideFn", kind: "function", line: 12 }],
      truncated: false,
    }));
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({ listProjectSourceSymbols: list }));

    const pid = "p-crossbar-outside";
    const key = openFilesBuffer(pid, {
      rootId: "outside-crossbar",
      rootLabel: "Outside project",
      fileId: "file-crossbar-1",
      path: "tmp/example.ts",
      intent: "permanent",
    });
    applyFilesBufferLoad(pid, key, {
      file_id: "file-crossbar-1",
      version_id: "",
      workspace_id: "ws-1",
      workspace_kind: "project",
      path: "tmp/example.ts",
      content: "export function outsideFn() {}\n",
      sha256: "sha-crossbar",
      encoding: "utf-8",
      writable: true,
      over_limit: false,
      binary: false,
      size_bytes: 31,
    });

    const [open] = createSignal(true);
    const [query] = createSignal("@");
    let sources!: ReturnType<typeof useCrossbarDataSources>;
    const dispose = createRoot((stop) => {
      sources = useCrossbarDataSources({
        open,
        originProjectId: () => pid,
        originSessionId: () => "session-1",
        query,
        mode: () => "everything",
        activeMode: () => "everything",
        matchPrefs: () => DEFAULT_SEARCH_MATCH_PREFS,
      });
      return stop;
    });

    try {
      flush();
      await vi.runAllTimersAsync();
      expect(list).toHaveBeenCalledTimes(1);
      expect(list.mock.calls[0]![2]?.fileId).toBeUndefined();

      recordOutsideRoot(pid, "outside-crossbar");
      flush();
      await vi.runAllTimersAsync();
      expect(list).toHaveBeenCalledTimes(2);
      expect(list.mock.calls[1]![2]).toMatchObject({ fileId: "file-crossbar-1", rootId: "outside-crossbar" });
      expect(sources.symbolRows()).toEqual([
        expect.objectContaining({ name: "outsideFn", kind: "function", line: 12, rootId: "outside-crossbar", path: "tmp/example.ts" }),
      ]);
    } finally {
      dispose();
    }
  });
});
