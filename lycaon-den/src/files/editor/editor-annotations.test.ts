import { describe, expect, it, vi } from "vitest";
import { stubClient } from "../../test/client-fixture.ts";
import { loadEditorAnnotations } from "./editor-annotations.ts";

describe("editor annotation scope", () => {
  it("keeps annotations for identical paths in different projects independent", async () => {
    const client = stubClient({
      getProjectSourceAttribution: vi.fn(async (projectId: string) => ({ head_sha256: projectId, intervals: [] })),
      listCodeScans: vi.fn(async (projectId: string) => ({ scans: [{ id: projectId + "-scan", status: "complete" }] })),
      queryCodeScan: vi.fn(async () => ({ findings: [] })),
    });
    const first = await loadEditorAnnotations(client, { projectId: "first", rootId: "root-a", path: "main.go", sessionId: "session-a" });
    const second = await loadEditorAnnotations(client, { projectId: "second", rootId: "root-b", path: "main.go", sessionId: "session-b" });
    expect(first.scanId).toBe("first-scan");
    expect(second.scanId).toBe("second-scan");
    expect(second.attribution.head_sha256).toBe("second");
    expect(client.getProjectSourceAttribution).toHaveBeenLastCalledWith("second", { rootId: "root-b", path: "main.go", sessionId: "session-b" });
  });

  it("retains attribution when the scan query fails and retries on the next presentation", async () => {
    const client = stubClient({
      getProjectSourceAttribution: vi.fn(async () => ({ head_sha256: "content", intervals: [] })),
      listCodeScans: vi.fn().mockRejectedValueOnce(new Error("offline")).mockResolvedValue({ scans: [{ id: "recovered", status: "complete" }] }),
      queryCodeScan: vi.fn(async () => ({ findings: [] })),
    });
    const source = { projectId: "p", rootId: "r", path: "main.go" };
    const offline = await loadEditorAnnotations(client, source);
    expect(offline.attribution.head_sha256).toBe("content");
    expect(offline.scanId).toBe("");
    expect((await loadEditorAnnotations(client, source)).scanId).toBe("recovered");
  });

  it("reads all pages of findings for a file beyond the first 200", async () => {
    const page1 = Array.from({ length: 200 }, (_, i) => ({
      fingerprints: { primary: `fp-${i}` },
      level: "medium",
      message: `finding ${i}`,
      rule_id: "rule-a",
      tool: { name: "scanner" },
      locations: [],
    }));
    const page2 = [
      {
        fingerprints: { primary: "fp-200" },
        level: "high",
        message: "finding 200",
        rule_id: "rule-b",
        tool: { name: "scanner" },
        locations: [],
      },
    ];
    const queryCodeScan = vi.fn()
      .mockResolvedValueOnce({ findings: page1, next_cursor: "cursor-2" })
      .mockResolvedValueOnce({ findings: page2 });
    const client = stubClient({
      getProjectSourceAttribution: vi.fn(async () => ({ head_sha256: "sha", intervals: [] })),
      listCodeScans: vi.fn(async () => ({ scans: [{ id: "scan-1", status: "complete" }] })),
      queryCodeScan,
    });

    const loaded = await loadEditorAnnotations(client, { projectId: "p", rootId: "r", path: "big.ts" });
    expect(loaded.findings).toHaveLength(201);
    expect(loaded.findingsTruncated).toBe(false);
    expect(loaded.findings[200]?.fingerprints.primary).toBe("fp-200");
    expect(queryCodeScan).toHaveBeenCalledTimes(2);
    expect(queryCodeScan).toHaveBeenNthCalledWith(2, "p", "scan-1", { path: "big.ts", limit: 200, cursor: "cursor-2" });
  });

  it("marks findingsTruncated when a later finding page fails", async () => {
    const queryCodeScan = vi.fn()
      .mockResolvedValueOnce({
        findings: [{
          fingerprints: { primary: "fp-1" },
          level: "high",
          message: "finding 1",
          rule_id: "rule-a",
          tool: { name: "scanner" },
          locations: [],
        }],
        next_cursor: "cursor-2",
      })
      .mockRejectedValueOnce(new Error("page 2 failed"));
    const client = stubClient({
      getProjectSourceAttribution: vi.fn(async () => ({ head_sha256: "sha", intervals: [] })),
      listCodeScans: vi.fn(async () => ({ scans: [{ id: "scan-1", status: "complete" }] })),
      queryCodeScan,
    });

    const loaded = await loadEditorAnnotations(client, { projectId: "p", rootId: "r", path: "partial.ts" });
    expect(loaded.findings).toHaveLength(1);
    expect(loaded.findingsTruncated).toBe(true);
  });
});
