/** Reverts an exact replacement effect only while its after-image is current. */

import type { LycaonClient } from "../api/client.ts";
import type { SourceFileVersion } from "../api/types.ts";
import { fileMutationError, restoreComparisonStart } from "../files/commands/file-mutations.ts";

export type ReplaceRevertTarget = {
  root_id: string;
  path: string;
};

export type ReplaceRevertReport = {
  ok: number;
  skipped: Array<{ path: string; reason: string }>;
};

export async function revertReplaceBatch(
  client: LycaonClient,
  projectId: string,
  batchId: string,
  applied: readonly ReplaceRevertTarget[],
): Promise<ReplaceRevertReport> {
  const report: ReplaceRevertReport = { ok: 0, skipped: [] };
  for (const target of applied) {
    const reason = await revertReplacement(client, projectId, batchId, target);
    if (reason === null) report.ok++;
    else report.skipped.push({ path: target.path, reason });
  }
  return report;
}

/** Answers why the file was left as it is, or null once it is reverted. */
async function revertReplacement(
  client: LycaonClient,
  projectId: string,
  batchId: string,
  target: ReplaceRevertTarget,
): Promise<string | null> {
  let replacement: SourceFileVersion | undefined;
  try {
    const live = await client.getProjectSource(projectId, target.path, {
      rootId: target.root_id || undefined,
    });
    if (live.file_id) replacement = await findBatchVersion(client, projectId, live.file_id, batchId);
  } catch (err) {
    const failure = fileMutationError(err, "Revert failed");
    return failure.conflict ? "changed since replacement" : failure.error;
  }
  if (!replacement?.effect_id) return "history unavailable";
  const result = await restoreComparisonStart(client, projectId, {
    comparison: { kind: "effect", effect_id: replacement.effect_id },
    rootId: target.root_id,
    path: target.path,
    base: { state: "content", sha256: replacement.content_sha256 },
  });
  if (result.ok) return null;
  return result.conflict ? "changed since replacement" : result.error;
}

async function findBatchVersion(
  client: LycaonClient,
  projectId: string,
  fileId: string,
  batchId: string,
): Promise<SourceFileVersion | undefined> {
  let cursor: string | undefined;
  for (;;) {
    const page = await client.listProjectSourceVersions(
      projectId, { fileId }, { lane: "retained", limit: 100, cursor },
    );
    const version = page.versions.find((entry) => entry.batch_id === batchId);
    if (version) return version;
    if (!page.next_cursor) return undefined;
    cursor = page.next_cursor;
  }
}
