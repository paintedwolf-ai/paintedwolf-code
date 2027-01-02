import type { LycaonClient } from "../../api/client.ts";
import type { SecurityFinding, SourceAttributionResponse } from "../../api/types.ts";
import { CODE_SCAN_STATUS } from "../../api/vocab.generated.ts";
import { queryAllCodeScanPages } from "../../lib/scan-query-pages.ts";

type AnnotationSource = {
  projectId: string;
  rootId: string;
  path: string;
  sessionId?: string;
};

export type EditorAnnotations = {
  attribution: SourceAttributionResponse;
  findings: SecurityFinding[];
  findingsTruncated: boolean;
  scanId: string;
};

/** Identical file bytes can have different attribution and findings. */
export async function loadEditorAnnotations(
  client: LycaonClient,
  source: AnnotationSource,
): Promise<EditorAnnotations> {
  const [attribution, scan] = await Promise.all([
    Promise.resolve().then(() => client.getProjectSourceAttribution(source.projectId, {
      rootId: source.rootId, path: source.path, sessionId: source.sessionId,
    })).catch((): SourceAttributionResponse => ({ head_sha256: "", intervals: [] })),
    loadScanFindings(client, source).catch(() => ({ scanId: "", findings: [], findingsTruncated: false })),
  ]);
  return { attribution, ...scan };
}

async function loadScanFindings(client: LycaonClient, source: AnnotationSource) {
  const { scans } = await client.listCodeScans(source.projectId, { limit: 8 });
  const scanId = scans.find((scan) => scan.status === CODE_SCAN_STATUS.COMPLETE)?.id ?? "";
  if (!scanId) return { scanId, findings: [], findingsTruncated: false };
  const result = await queryAllCodeScanPages(
    client,
    source.projectId,
    scanId,
    { path: source.path, limit: 200 },
    { maxPages: 50 },
  );
  return { scanId, findings: result.findings ?? [], findingsTruncated: Boolean(result.truncated) };
}
