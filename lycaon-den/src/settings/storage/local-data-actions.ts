import type { LycaonClient } from "../../api/client.ts";
import type { WebResearchIndexStatus } from "../../api/types.ts";

/**
 * Clear the personal web index through POST /v1/local-data/clear (same host
 * path as the web_index local-data bucket), then return fresh index status for
 * the Web research panel.
 */
export async function clearWebIndexViaLocalData(
  client: LycaonClient,
): Promise<WebResearchIndexStatus> {
  const res = await client.clearLocalData({ buckets: ["web_index"] });
  const failed = res.results.filter((result) => !result.ok);
  if (failed.length > 0) {
    throw new Error(
      failed
        .map((result) => result.message || result.code || result.id)
        .join("; "),
    );
  }
  if (!res.results.some((result) => result.id === "web_index" && result.ok)) {
    throw new Error("Local web index clear did not report completion.");
  }
  return client.getWebResearchIndex();
}
