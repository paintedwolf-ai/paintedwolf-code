import { createEffect, createMemo, onCleanup } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type { CodeScanEvent } from "../../api/types.ts";
import { isCodeScanStatusActive } from "../../api/vocab-groups.generated.ts";
import { SCANS_LIVE_REFRESH_MS, SCANS_LIVE_REFRESH_MAX_MS } from "../../lib/scan-display.ts";
import { FINDINGS_QUERY_LIMIT } from "../../lib/scan-findings-table.ts";
import type { CodeScanSubscription } from "../../store/app-state-model.ts";
import { createAdaptivePoller } from "../../store/adaptive-poller.ts";
import { createSurfaceQuery } from "../../ui/surface-query.ts";
import { useResidentLive } from "../../ui/resident-activity.ts";
import { CODE_SCAN_STATUS } from "../../api/vocab.generated.ts";

/** A selected run stays observable even when it leaves the history page. */
export function createScanDetail(options: {
  client: () => LycaonClient | undefined;
  projectId: () => string | undefined;
  scanId: () => string | null;
  liveScan: () => CodeScanEvent | undefined;
  subscribeCodeScans: () => CodeScanSubscription | undefined;
  fixedSince: () => string | undefined;
}) {
  const live = useResidentLive();
  const summary = createSurfaceQuery({
    name: "scan-summary",
    source: () => {
      const client = options.client(), projectId = options.projectId(), scanId = options.scanId();
      return client && projectId && scanId ? { client, projectId, scanId, key: `${projectId}:${scanId}` } : null;
    },
    load: ({ client, projectId, scanId }) => client.getCodeScan(projectId, scanId, "summary"),
    required: false,
  });
  const scan = () => summary.value() ?? null;
  const active = () => isCodeScanStatusActive(scan()?.status);
  const resultSource = createMemo(() => {
    const client = options.client(), projectId = options.projectId(), current = scan();
    const since = options.fixedSince();
    if (!client || !projectId || current?.status !== CODE_SCAN_STATUS.COMPLETE) return null;
    const scope = `${projectId}:${current.id}`;
    return { client, projectId, scanId: current.id, since, scope,
      key: JSON.stringify([scope, current.finding_set_id, current.completed_at, since]) };
  }, { equals: (before, after) => before?.client === after?.client && before?.key === after?.key });
  const results = createSurfaceQuery({
    name: "scan-results",
    source: resultSource,
    scope: ({ scope }) => scope,
    load: async ({ client, projectId, scanId, since }, signal) => {
      const first = await client.queryCodeScan(projectId, scanId, {
        limit: FINDINGS_QUERY_LIMIT,
        ...(since ? { fixed_since_at: since } : {}),
      });
      if (!first.next_cursor) return first;
      const findings = [...(first.findings ?? [])];
      let cursor: string | undefined = first.next_cursor;
      let truncated = first.truncated;
      const seen = new Set<string>();
      while (cursor && !seen.has(cursor) && !signal.aborted) {
        seen.add(cursor);
        const next = await client.queryCodeScan(projectId, scanId, {
          limit: FINDINGS_QUERY_LIMIT,
          cursor,
        });
        if (next.findings?.length) findings.push(...next.findings);
        cursor = next.next_cursor;
        truncated = next.truncated;
      }
      return {
        ...first,
        findings,
        truncated: Boolean(truncated || cursor),
        next_cursor: cursor,
      };
    },
    required: false,
  });
  const refresh = async () => {
    await summary.refresh();
    await results.refresh();
  };
  const poll = createAdaptivePoller(async () => { await summary.refresh(); }, SCANS_LIVE_REFRESH_MS, SCANS_LIVE_REFRESH_MAX_MS);
  onCleanup(poll.cancel);
  createEffect(() => live() && active(), poll.setEnabled);
  const refreshOnScan = (event: CodeScanEvent | undefined) => {
    if (live() && event && event.scan_id === options.scanId()) void summary.refresh();
  };
  createEffect(options.subscribeCodeScans, (subscribe) => subscribe?.(refreshOnScan));
  createEffect(
    () => ({
      event: options.subscribeCodeScans() ? undefined : options.liveScan(),
      live: live(), scanId: options.scanId(),
    }),
    ({ event, live, scanId }) => {
      if (live && event && event.scan_id === scanId) void summary.refresh();
    },
  );
  return {
    summary, results, scan, active, refresh,
    findings: () => results.value()?.findings ?? [],
    fixedFindings: () => options.fixedSince() && results.displayed()?.source.since === options.fixedSince()
      ? results.value()?.fixed_findings ?? [] : [],
  };
}
