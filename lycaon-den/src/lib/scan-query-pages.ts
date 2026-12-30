import type { LycaonClient } from "../api/client.ts";
import type { ScanQueryRequest, ScanQueryResponse } from "../api/types.ts";

/**
 * Fetches all pages of a scan query by repeating the exact base request while
 * advancing only `cursor`. If a later page fails after the first page succeeds,
 * keeps already-read findings and marks the response incomplete (`truncated: true`).
 */
export async function queryAllCodeScanPages(
  client: Pick<LycaonClient, "queryCodeScan">,
  projectId: string,
  scanId: string,
  baseRequest: Omit<ScanQueryRequest, "cursor">,
  options?: { signal?: AbortSignal; maxPages?: number },
): Promise<ScanQueryResponse> {
  const first = await client.queryCodeScan(projectId, scanId, { ...baseRequest });
  if (!first.next_cursor) return first;

  const findings = [...(first.findings ?? [])];
  let cursor: string | undefined = first.next_cursor;
  let truncated = Boolean(first.truncated);
  const seen = new Set<string>();
  const maxPages = options?.maxPages ?? Number.POSITIVE_INFINITY;
  let pagesRead = 1;

  while (cursor && !seen.has(cursor) && !options?.signal?.aborted && pagesRead < maxPages) {
    seen.add(cursor);
    try {
      const next = await client.queryCodeScan(projectId, scanId, {
        ...baseRequest,
        cursor,
      });
      pagesRead += 1;
      if (next.findings?.length) findings.push(...next.findings);
      cursor = next.next_cursor;
      truncated = Boolean(next.truncated);
    } catch {
      return {
        ...first,
        findings,
        truncated: true,
        next_cursor: cursor,
      };
    }
  }

  return {
    ...first,
    findings,
    truncated: Boolean(truncated || cursor),
    next_cursor: cursor,
  };
}
