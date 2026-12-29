import { createRoot } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import { stubClient } from "../../test/client-fixture.ts";
import type { CodeScan, ScanQueryRequest, SecurityFinding } from "../../api/types.ts";
import { filterFindingsByLevels } from "../../lib/scan-findings-table.ts";
import { createScanDetail } from "./create-scan-detail.ts";

function finding(index: number, level: SecurityFinding["level"]): SecurityFinding {
  return {
    fingerprints: { primary: `fp-${index}` },
    level,
    rule_id: `rule-${index}`,
    message: `Finding ${index}`,
    locations: [{ uri: `src/file-${index}.ts`, start_line: index }],
  } as unknown as SecurityFinding;
}

describe("createScanDetail", () => {
  it("loads findings beyond the first 500-item page so a match at 501 is not lost", async () => {
    const firstPage = Array.from({ length: 500 }, (_, i) => finding(i + 1, "low"));
    const secondPage = [finding(501, "high")];
    const queryCodeScan = vi.fn(
      async (_projectId: string, _scanId: string, req?: ScanQueryRequest) => {
        if (!req?.cursor) {
          return {
            scan_id: "scan-501",
            findings: firstPage,
            guidance: [],
            total_match: 501,
            truncated: true,
            next_cursor: "cursor-page-2",
          };
        }
        return {
          scan_id: "scan-501",
          findings: secondPage,
          guidance: [],
          total_match: 501,
          truncated: false,
        };
      },
    );
    const client = stubClient({
      getCodeScan: vi.fn(async () => ({
        id: "scan-501",
        status: "complete",
        finding_set_id: "fs-501",
        completed_at: "2026-08-16T12:00:00Z",
        findings_by_level: { low: 500, high: 1 },
      }) as unknown as CodeScan),
      queryCodeScan,
    });

    let dispose!: () => void;
    let detail!: ReturnType<typeof createScanDetail>;
    createRoot((cleanup) => {
      dispose = cleanup;
      detail = createScanDetail({
        client: () => client,
        projectId: () => "proj-1",
        scanId: () => "scan-501",
        liveScan: () => undefined,
        subscribeCodeScans: () => undefined,
        fixedSince: () => undefined,
      });
    });

    try {
      await vi.waitFor(() => expect(detail.findings()).toHaveLength(501));
      const highMatches = filterFindingsByLevels(detail.findings(), new Set(["high"]));
      expect(highMatches).toHaveLength(1);
      expect(highMatches[0]?.fingerprints.primary).toBe("fp-501");
      expect(queryCodeScan).toHaveBeenCalledTimes(2);
      expect(queryCodeScan).toHaveBeenNthCalledWith(2, "proj-1", "scan-501", {
        limit: 500,
        cursor: "cursor-page-2",
      });
    } finally {
      dispose();
    }
  });

  it("repeats the exact filter including fixed_since_at on later pages so a filter-checking host accepts the cursor, with and without a baseline", async () => {
    for (const fixedSince of [undefined, "2026-08-15T00:00:00Z"]) {
      const filterKey = (req?: ScanQueryRequest) =>
        JSON.stringify({ limit: req?.limit, fixed_since_at: req?.fixed_since_at ?? null });
      const firstPage = [finding(1, "low")];
      const secondPage = [finding(2, "high")];
      const queryCodeScan = vi.fn(
        async (_projectId: string, _scanId: string, req?: ScanQueryRequest) => {
          const key = filterKey(req);
          if (!req?.cursor) {
            return {
              scan_id: "scan-filter",
              findings: firstPage,
              guidance: [],
              total_match: 2,
              truncated: true,
              next_cursor: `cursor:${key}`,
            };
          }
          if (req.cursor !== `cursor:${key}`) {
            throw new Error(`cursor filter mismatch: ${req.cursor} vs ${key}`);
          }
          return {
            scan_id: "scan-filter",
            findings: secondPage,
            guidance: [],
            total_match: 2,
            truncated: false,
          };
        },
      );
      const client = stubClient({
        getCodeScan: vi.fn(async () => ({
          id: "scan-filter",
          status: "complete",
          finding_set_id: "fs-filter",
          completed_at: "2026-08-16T12:00:00Z",
          findings_by_level: { low: 1, high: 1 },
        }) as unknown as CodeScan),
        queryCodeScan,
      });

      let dispose!: () => void;
      let detail!: ReturnType<typeof createScanDetail>;
      createRoot((cleanup) => {
        dispose = cleanup;
        detail = createScanDetail({
          client: () => client,
          projectId: () => "proj-1",
          scanId: () => "scan-filter",
          liveScan: () => undefined,
          subscribeCodeScans: () => undefined,
          fixedSince: () => fixedSince,
        });
      });

      try {
        await vi.waitFor(() => expect(detail.findings()).toHaveLength(2));
        expect(queryCodeScan).toHaveBeenCalledTimes(2);
        expect(queryCodeScan).toHaveBeenNthCalledWith(2, "proj-1", "scan-filter", {
          limit: 500,
          ...(fixedSince ? { fixed_since_at: fixedSince } : {}),
          cursor: `cursor:${JSON.stringify({ limit: 500, fixed_since_at: fixedSince ?? null })}`,
        });
      } finally {
        dispose();
      }
    }
  });

  it("keeps already-read pages and reports truncated when a later page fails", async () => {
    const firstPage = [finding(1, "low"), finding(2, "medium")];
    const queryCodeScan = vi.fn(
      async (_projectId: string, _scanId: string, req?: ScanQueryRequest) => {
        if (!req?.cursor) {
          return {
            scan_id: "scan-partial",
            findings: firstPage,
            guidance: [],
            total_match: 10,
            truncated: true,
            next_cursor: "cursor-page-2",
          };
        }
        throw new Error("network timeout on page 2");
      },
    );
    const client = stubClient({
      getCodeScan: vi.fn(async () => ({
        id: "scan-partial",
        status: "complete",
        finding_set_id: "fs-partial",
        completed_at: "2026-08-16T12:00:00Z",
        findings_by_level: { low: 1, medium: 1 },
      }) as unknown as CodeScan),
      queryCodeScan,
    });

    let dispose!: () => void;
    let detail!: ReturnType<typeof createScanDetail>;
    createRoot((cleanup) => {
      dispose = cleanup;
      detail = createScanDetail({
        client: () => client,
        projectId: () => "proj-1",
        scanId: () => "scan-partial",
        liveScan: () => undefined,
        subscribeCodeScans: () => undefined,
        fixedSince: () => undefined,
      });
    });

    try {
      await vi.waitFor(() => expect(detail.findings()).toHaveLength(2));
      expect(detail.results.value()?.truncated).toBe(true);
      expect(detail.results.value()?.next_cursor).toBe("cursor-page-2");
    } finally {
      dispose();
    }
  });
});
