import { createRoot, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { FindingLedgerQueryRequest } from "../../api/types.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { TYPING_SETTLE_MS } from "../../ui/debounced.ts";
import { createFindingLedger } from "./create-finding-ledger.ts";

describe("createFindingLedger", () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  it("uses the shown filter text in exportQuery before debounce settles and cancels pending updates on clearFilters", async () => {
    vi.useFakeTimers();
    const queryProjectFindings = vi.fn(async (_projectId: string, _req: FindingLedgerQueryRequest) => ({
      entries: [],
      total_match: 0,
      counts: { open: 0, ignored: 0, resolved: 0, fixed: 0, dismissed: 0 },
      by_level: { critical: 0, high: 0, medium: 0, low: 0, info: 0 },
    }));
    const listProjectFindingIgnores = vi.fn(async () => ({ rules: [], invalid: [] }));
    const client = stubClient({ queryProjectFindings, listProjectFindingIgnores });

    let dispose!: () => void;
    let ledger!: ReturnType<typeof createFindingLedger>;
    createRoot((d) => {
      dispose = d;
      ledger = createFindingLedger({
        client: () => client,
        projectId: () => "proj-1",
      });
    });

    try {
      flush();
      await vi.advanceTimersByTimeAsync(0);
      queryProjectFindings.mockClear();

      // Typing immediately updates exportQuery without waiting for debounce.
      ledger.setText("sql injection");
      flush();
      expect(ledger.exportQuery().text).toBe("sql injection");
      expect(queryProjectFindings).not.toHaveBeenCalled();

      // Clearing filters cancels the pending debounced text update and triggers no stale search.
      ledger.clearFilters();
      flush();
      expect(ledger.exportQuery().text).toBeUndefined();

      await vi.advanceTimersByTimeAsync(TYPING_SETTLE_MS * 2);
      const queriedTexts = queryProjectFindings.mock.calls.map(([, req]) => req.text);
      expect(queriedTexts).not.toContain("sql injection");
    } finally {
      dispose();
    }
  });
});
