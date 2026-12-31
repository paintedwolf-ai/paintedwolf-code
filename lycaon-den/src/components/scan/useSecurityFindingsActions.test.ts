import { createRoot, createSignal, flush } from "solid-js";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { stubClient } from "../../test/client-fixture.ts";
import type { LycaonClient } from "../../api/client.ts";
import { LycaonApiError } from "../../api/http.ts";
import type { CodeScan, FindingLedgerEntry, ProjectRoot, SecurityFinding } from "../../api/types.ts";
import type { FindingLedgerModel } from "./create-finding-ledger.ts";
import { useSecurityFindingsActions } from "./useSecurityFindingsActions.ts";

const addFindingsToChat = vi.hoisted(() => vi.fn());
const fixFindingsWithAgent = vi.hoisted(() => vi.fn());
const downloadExport = vi.hoisted(() => vi.fn(async (..._args: unknown[]) => undefined));

vi.mock("./add-findings-to-chat.ts", () => ({
  addFindingsToChat: (...args: unknown[]) => addFindingsToChat(...args),
}));

vi.mock("./fix-findings-with-agent.ts", () => ({
  fixFindingsWithAgent: (...args: unknown[]) => fixFindingsWithAgent(...args),
}));

vi.mock("../../platform/files/save-file.ts", () => ({
  downloadExport: (...args: unknown[]) => downloadExport(...args),
}));

const sampleFinding: SecurityFinding = {
  rule_id: "opengrep:sql",
  level: "high",
  message: "SQL injection",
  locations: [{ uri: "app.rb", start_line: 9 }],
  fingerprints: { primary: "fp-1" },
  tool: { driver_id: "opengrep", name: "OpenGrep" },
};

const secondFinding: SecurityFinding = {
  rule_id: "gitleaks:token",
  level: "critical",
  message: "Hardcoded token",
  locations: [{ uri: "config.ts", start_line: 4 }],
  fingerprints: { primary: "fp-2" },
  tool: { driver_id: "gitleaks", name: "Gitleaks" },
};

const sampleEntry = {
  finding: sampleFinding,
  state: "open",
  scanner_id: "opengrep",
  first_seen_at: "2026-01-01T00:00:00Z",
  last_seen_at: "2026-01-01T00:00:00Z",
  last_scan_id: "scan-1",
  observations: 1,
} as unknown as FindingLedgerEntry;

const sampleScan: CodeScan = {
  id: "scan-1",
  categories: ["sast"],
  status: "complete",
  findings_count: 1,
  long_running: false,
  created_at: "2026-01-01T00:00:00Z",
};

const sampleRoot: ProjectRoot = {
  id: "root-1",
  path: "/repo",
  label: "Repo",
  is_primary: true,
  added_at: "2026-01-01T00:00:00Z",
  kind: "attached",
};

describe("useSecurityFindingsActions", () => {
  beforeEach(() => {
    addFindingsToChat.mockReset();
    fixFindingsWithAgent.mockReset();
    downloadExport.mockClear();
  });

  it("exports ledger and run formats and triggers navigation callbacks", async () => {
    const [isLedger, setIsLedger] = createSignal(true);
    const [filtersActive, setFiltersActive] = createSignal(true);
    const [currentScan, setCurrentScan] = createSignal<CodeScan>(sampleScan);
    const errors: (string | null)[] = [];
    const onOpenCatalog = vi.fn();
    const onOpenRuns = vi.fn();
    const onBackToLedger = vi.fn();
    const clearSelection = vi.fn();

    const client = stubClient({
      exportCodeScanSARIF: vi.fn(async () => ({
        blob: new Blob(["sarif"]),
        filename: "scan-1.sarif",
      })),
      exportProjectFindings: vi.fn(async () => ({
        blob: new Blob(["ledger"]),
        filename: "ledger.sarif",
      })),
    });

    const ledger = {
      totalMatch: () => 1,
      entries: () => [sampleEntry],
      exportQuery: () => ({ status: ["open" as const] }),
      clearSelection,
    } as unknown as FindingLedgerModel;

    await createRoot(async (dispose) => {
      const actions = useSecurityFindingsActions({
        client: () => client,
        projectId: () => "proj-1",
        rootId: () => "root-1",
        repoRoot: () => "/repo",
        roots: () => [sampleRoot],
        isLedger,
        ledger,
        selectedScan: currentScan,
        scanResultsValue: () => ({ truncated: true }),
        scanResultsLoading: () => false,
        allFindings: () => [sampleFinding, secondFinding],
        runFilteredFindings: () => [sampleFinding],
        runFiltersActive: filtersActive,
        setError: (err) => errors.push(err),
        onOpenCatalog,
        onOpenRuns,
        onBackToLedger,
      });

      const findAction = (testId: string) => {
        const item = actions.overflowItems().find((entry) => "testId" in entry && entry.testId === testId);
        expect(item, `missing overflow item ${testId}`).toBeDefined();
        if (!item || !("onSelect" in item)) throw new Error(`item ${testId} is not an action`);
        return item;
      };

      for (const item of actions.overflowItems()) {
        if ("onSelect" in item) item.onSelect?.();
      }
      await Promise.resolve();
      expect(client.exportProjectFindings).toHaveBeenCalledTimes(2);
      expect(onOpenCatalog).toHaveBeenCalledOnce();
      expect(onOpenRuns).toHaveBeenCalledOnce();

      setIsLedger(false);
      flush();

      const backItem = findAction("scans-back-to-ledger");
      backItem.onSelect?.();
      expect(onBackToLedger).toHaveBeenCalledOnce();

      // Run SARIF export invokes the host SARIF endpoint and downloads its blob.
      downloadExport.mockClear();
      const sarifItem = findAction("scans-export-run-sarif");
      expect(sarifItem.disabled).toBe(false);
      sarifItem.onSelect?.();
      await Promise.resolve();
      expect(client.exportCodeScanSARIF).toHaveBeenCalledWith("proj-1", "scan-1");
      expect(downloadExport).toHaveBeenCalledTimes(1);
      expect(downloadExport.mock.calls[0]?.[1]).toBe("scan-1.sarif");

      // Full run CSV includes both allFindings rows.
      downloadExport.mockClear();
      const fullCsvItem = findAction("scans-export-run-csv");
      expect(fullCsvItem.disabled).toBe(false);
      fullCsvItem.onSelect?.();
      await Promise.resolve();
      expect(downloadExport).toHaveBeenCalledTimes(1);
      const [fullBlob, fullFilename] = downloadExport.mock.calls[0] as [Blob, string];
      expect(fullFilename).toMatch(/\.csv$/);
      const fullText = await fullBlob.text();
      expect(fullText).toContain("opengrep:sql");
      expect(fullText).toContain("gitleaks:token");
      expect(errors.some((e) => e?.includes("loaded findings"))).toBe(true);

      // Filtered CSV downloads only the visible subset with a distinct filename.
      downloadExport.mockClear();
      const visibleCsvItem = findAction("scans-export-visible-csv");
      expect(visibleCsvItem.disabled).toBe(false);
      visibleCsvItem.onSelect?.();
      await Promise.resolve();
      expect(downloadExport).toHaveBeenCalledTimes(1);
      const [visibleBlob, visibleFilename] = downloadExport.mock.calls[0] as [Blob, string];
      expect(visibleFilename).toMatch(/\.csv$/);
      expect(visibleFilename).not.toBe(fullFilename);
      const visibleText = await visibleBlob.text();
      expect(visibleText).toContain("opengrep:sql");
      expect(visibleText).not.toContain("gitleaks:token");

      // Turning off run filters omits the filtered CSV option.
      setFiltersActive(false);
      flush();
      expect(actions.overflowItems().some((entry) => "testId" in entry && entry.testId === "scans-export-visible-csv")).toBe(false);

      // Running scan disables run exports.
      setFiltersActive(true);
      setCurrentScan({ ...sampleScan, status: "running" });
      flush();
      expect(findAction("scans-export-run-csv").disabled).toBe(true);
      expect(findAction("scans-export-visible-csv").disabled).toBe(true);

      addFindingsToChat.mockResolvedValueOnce({ ok: false, reason: "chat busy" });
      await actions.attachFindings([{ finding: sampleFinding, last_scan_id: "scan-1" }]);
      expect(errors).toContain("chat busy");

      addFindingsToChat.mockRejectedValueOnce(new Error("chat failed"));
      await actions.attachFindings([{ finding: sampleFinding, last_scan_id: "scan-1" }]);
      expect(errors.some((e) => e?.includes("chat failed"))).toBe(true);

      fixFindingsWithAgent.mockResolvedValueOnce({ ok: true });
      await actions.handOffToAgent([sampleEntry]);
      expect(clearSelection).toHaveBeenCalledOnce();

      fixFindingsWithAgent.mockResolvedValueOnce({ ok: false, reason: "agent busy" });
      await actions.handOffToAgent([sampleEntry]);
      expect(errors).toContain("agent busy");

      dispose();
    });
  });

  it("surfaces host ledger export ceiling errors without downloading and clears errors on retry", async () => {
    const [projectId, setProjectId] = createSignal("proj-1");
    const errors: (string | null)[] = [];
    const ceilingReason =
      "export matches 5001 findings, which exceeds the limit of 5000; narrow the filters and try again";

    const exportProjectFindings = vi
      .fn<LycaonClient["exportProjectFindings"]>()
      .mockRejectedValueOnce(
        new LycaonApiError("Invalid request", 400, "invalid_request", {
          suggestedAction: "Check the fields and try again.",
          details: {
            field: "query",
            reason: ceilingReason,
            total_match: 5001,
            limit: 5000,
          },
        }),
      )
      .mockResolvedValueOnce({
        blob: new Blob(["{}"], { type: "application/sarif+json" }),
        filename: "project-findings.sarif",
      });

    const client = stubClient({ exportProjectFindings });
    const ledger = {
      totalMatch: () => 5001,
      entries: () => [sampleEntry],
      exportQuery: () => ({ levels: ["high" as const] }),
      clearSelection: vi.fn(),
    } as unknown as FindingLedgerModel;

    await createRoot(async (dispose) => {
      const actions = useSecurityFindingsActions({
        client: () => client,
        projectId,
        rootId: () => "root-1",
        repoRoot: () => "/repo",
        roots: () => [sampleRoot],
        isLedger: () => true,
        ledger,
        selectedScan: () => sampleScan,
        scanResultsValue: () => undefined,
        scanResultsLoading: () => false,
        allFindings: () => [sampleFinding],
        runFilteredFindings: () => [sampleFinding],
        runFiltersActive: () => false,
        setError: (err) => errors.push(err),
        onOpenCatalog: vi.fn(),
        onOpenRuns: vi.fn(),
        onBackToLedger: vi.fn(),
      });

      const sarifAction = actions
        .overflowItems()
        .find((item) => "testId" in item && item.testId === "ledger-export-sarif");
      expect(sarifAction && "onSelect" in sarifAction).toBe(true);

      if (sarifAction && "onSelect" in sarifAction) sarifAction.onSelect?.();
      await vi.waitFor(() => expect(errors).toContain(ceilingReason));
      expect(errors.some((e) => e?.includes("Check the fields and try again."))).toBe(false);
      expect(downloadExport).not.toHaveBeenCalled();

      // Retry after narrowing filters clears error and downloads.
      if (sarifAction && "onSelect" in sarifAction) sarifAction.onSelect?.();
      await vi.waitFor(() => expect(downloadExport).toHaveBeenCalledOnce());
      expect(errors.at(-1)).toBeNull();

      // Overlapping exports on the same project: older failure settling last must not overwrite newer result.
      let rejectOlder!: (error: Error) => void;
      let resolveNewer!: (result: { blob: Blob; filename: string }) => void;
      exportProjectFindings
        .mockImplementationOnce(
          () => new Promise((_, reject) => { rejectOlder = reject; }),
        )
        .mockImplementationOnce(
          () => new Promise((resolve) => { resolveNewer = resolve; }),
        );
      if (sarifAction && "onSelect" in sarifAction) sarifAction.onSelect?.();
      await Promise.resolve();
      if (sarifAction && "onSelect" in sarifAction) sarifAction.onSelect?.();
      await Promise.resolve();
      resolveNewer({
        blob: new Blob(["{}"], { type: "application/sarif+json" }),
        filename: "newer.sarif",
      });
      await vi.waitFor(() => expect(downloadExport).toHaveBeenCalledTimes(2));
      expect(errors.at(-1)).toBeNull();
      rejectOlder(new LycaonApiError("older export failed", 500, "internal_error"));
      await Promise.resolve();
      await Promise.resolve();
      expect(errors.at(-1)).toBeNull();
      expect(errors).not.toContain("older export failed");

      // Both overlapping exports may still finish downloading when both succeed.
      let resolveFirst!: (result: { blob: Blob; filename: string }) => void;
      let resolveSecond!: (result: { blob: Blob; filename: string }) => void;
      exportProjectFindings
        .mockImplementationOnce(
          () => new Promise((resolve) => { resolveFirst = resolve; }),
        )
        .mockImplementationOnce(
          () => new Promise((resolve) => { resolveSecond = resolve; }),
        );
      if (sarifAction && "onSelect" in sarifAction) sarifAction.onSelect?.();
      await Promise.resolve();
      if (sarifAction && "onSelect" in sarifAction) sarifAction.onSelect?.();
      await Promise.resolve();
      resolveSecond({
        blob: new Blob(["second"], { type: "application/sarif+json" }),
        filename: "second.sarif",
      });
      resolveFirst({
        blob: new Blob(["first"], { type: "application/sarif+json" }),
        filename: "first.sarif",
      });
      await vi.waitFor(() => expect(downloadExport).toHaveBeenCalledTimes(4));

      // Project switch during in-flight rejection drops stale error.
      let rejectPending!: (error: Error) => void;
      exportProjectFindings.mockImplementationOnce(
        () => new Promise((_, reject) => { rejectPending = reject; }),
      );
      if (sarifAction && "onSelect" in sarifAction) sarifAction.onSelect?.();
      await Promise.resolve();
      setProjectId("proj-2");
      rejectPending(new LycaonApiError("stale error", 400, "invalid_request"));
      await Promise.resolve();
      await Promise.resolve();
      expect(errors).not.toContain("stale error");

      dispose();
    });
  });
});
