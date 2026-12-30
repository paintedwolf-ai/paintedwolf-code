import type { FindingLedgerEntry } from "../../api/types.ts";
import type { ResolveProjectRoot } from "../../api/project-path.ts";
import { addToChat } from "../../chat/composer/add-to-chat.ts";
import type { ChatDestination } from "../../chat/composer/shared-composer-document.ts";
import { basenameOfPath, relativeUnderRoot, resolveExactProjectFile } from "../../api/project-path.ts";
import { primaryLocation } from "../../lib/scan-display.ts";

/** Stages findings as a chat draft with file attachments without sending. */

export type FixWithAgentArgs = {
  projectId: string;
  roots: readonly ResolveProjectRoot[];
  entries: readonly FindingLedgerEntry[];
};

export function fixFindingsPrompt(entries: readonly FindingLedgerEntry[]): string {
  if (entries.length === 0) return "";
  const only = entries.length === 1 ? entries[0] : undefined;
  if (only) {
    const location = primaryLocation(only.finding);
    const where = location?.uri ? ` at ${location.uri}:${location.start_line ?? 1}` : "";
    return `Fix this security finding${where}: ${only.finding.message} (${only.finding.rule_id})`;
  }
  const rules = new Set(entries.map((entry) => entry.finding.rule_id).filter(Boolean));
  const subject =
    rules.size === 1
      ? `${entries.length} findings from ${[...rules][0]}`
      : `${entries.length} security findings across ${rules.size} rules`;
  const lines = entries.map((entry) => {
    const location = primaryLocation(entry.finding);
    const where = location?.uri ? `${location.uri}:${location.start_line ?? 1}` : "unknown location";
    return `- ${where} — ${entry.finding.message} (${entry.finding.rule_id})`;
  });
  return [`Fix ${subject}:`, ...lines].join("\n");
}

export type FixWithAgentResult = { ok: true } | { ok: false; reason: string };

export async function fixFindingsWithAgent(args: FixWithAgentArgs): Promise<FixWithAgentResult> {
  if (args.entries.length === 0) return { ok: false, reason: "Nothing selected." };
  const draft = fixFindingsPrompt(args.entries);

  // One attachment per file; the draft lists every line.
  const attached = new Set<string>();
  let staged = 0;
  let lastFailure = "";
  let destination: ChatDestination | undefined;
  let draftPrefill: string | undefined = draft;
  for (const entry of args.entries) {
    const location = primaryLocation(entry.finding);
    const uri = location?.uri;
    if (!uri) continue;
    const resolved = resolveExactProjectFile({ roots: args.roots }, uri);
    if ("error" in resolved) {
      lastFailure = `${uri} is not under this project's roots.`;
      continue;
    }
    const root = args.roots.find((r) => r.id === resolved.rootId);
    const path = root && relativeUnderRoot(resolved.absolutePath, root.path);
    if (!path) continue;
    const key = JSON.stringify([resolved.rootId, path]);
    if (attached.has(key)) continue;
    attached.add(key);
    const result = await addToChat(
      {
        kind: "path-file",
        projectId: args.projectId,
        rootId: resolved.rootId,
        path,
        name: basenameOfPath(path),
        startLine: location?.start_line,
        endLine: location?.start_line,
      },
      { destination, draftPrefill },
    );
    if (!result.ok) {
      if (result.canceled) {
        return { ok: false, reason: result.reason };
      }
      lastFailure = result.reason;
      continue;
    }
    destination ??= result.destination;
    // The draft belongs to the message, not to each attachment.
    draftPrefill = undefined;
    staged += 1;
  }
  if (staged === 0) {
    return { ok: false, reason: lastFailure || "No finding named a file in this project." };
  }
  return { ok: true };
}
