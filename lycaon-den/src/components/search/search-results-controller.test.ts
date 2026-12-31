import { createRoot, createSignal, flush } from "solid-js";
import { beforeEach, describe, expect, it, vi } from "vitest";
import type { LycaonClient } from "../../api/client.ts";
import type { SearchResponse } from "../../api/types.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { createSearchResultsController } from "./search-results-controller.ts";

const connection = vi.hoisted(() => ({ client: null as LycaonClient | null }));
vi.mock("../../platform/connection/app-connection.ts", () => ({
  getLycaonClient: () => connection.client,
}));

const sampleResponse: SearchResponse = {
  query: "needle",
  hits: [
    {
      kind: "file",
      path: "src/app.ts",
      line: 10,
      preview: "const needle = 1;",
    },
  ],
  total_hits: 1,
  truncated: false,
} as unknown as SearchResponse;

beforeEach(() => {
  connection.client = null;
});

describe("createSearchResultsController", () => {
  it("includes the current session in request identity so session switches mark the request changed", async () => {
    const search = vi.fn().mockResolvedValue(sampleResponse);
    connection.client = stubClient({ search });

    const [sessionId, setSessionId] = createSignal<string | null>("sess-1");
    const { controller, dispose } = createRoot((dispose) => ({
      dispose,
      controller: createSearchResultsController({
        originProjectId: () => "proj-1",
        originSessionId: sessionId,
        residentLive: () => true,
        query: () => "needle",
        matchOptions: () => ({}),
        stopPreview: vi.fn(),
        setPreviewLint: vi.fn(),
        clearReplace: vi.fn(),
        updateRecent: vi.fn(),
        reportError: vi.fn(),
        replaceMode: () => false,
        previewCurrent: () => false,
        runReplacePreview: vi.fn(),
      }),
    }));
    // The controller's first effects run before the first search, as in the mounted page.
    flush();
    await controller.runSearch("needle", "foreground");
    expect(search).toHaveBeenCalledWith(
      "needle",
      "proj-1",
      expect.objectContaining({ sessionId: "sess-1" }),
      expect.any(AbortSignal),
    );
    expect(controller.searchRequestChanged()).toBe(false);

    setSessionId("sess-2");
    flush();
    expect(controller.searchRequestChanged()).toBe(true);
    dispose();
  });

  it("keeps search results usable when updating recent history throws", async () => {
    const search = vi.fn().mockResolvedValue(sampleResponse);
    const reportError = vi.fn();
    connection.client = stubClient({ search });

    const { controller, dispose } = createRoot((dispose) => ({
      dispose,
      controller: createSearchResultsController({
        originProjectId: () => "proj-1",
        residentLive: () => true,
        query: () => "needle",
        matchOptions: () => ({}),
        stopPreview: vi.fn(),
        setPreviewLint: vi.fn(),
        clearReplace: vi.fn(),
        updateRecent: () => {
          throw new Error("storage quota exceeded");
        },
        reportError,
        replaceMode: () => false,
        previewCurrent: () => false,
        runReplacePreview: vi.fn(),
      }),
    }));
    // The controller's first effects run before the first search, as in the mounted page.
    flush();
    await controller.runSearch("needle", "foreground");
    expect(controller.response()?.hits).toHaveLength(1);
    expect(controller.searchFailed()).toBe(false);
    expect(reportError).not.toHaveBeenCalled();
    dispose();
  });
});
