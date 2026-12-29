import type { LycaonClient } from "../api/client.ts";
import { SCHEMA_CONSTANTS } from "../api/schema-bounds.generated.ts";
import type { AgentWatch, CreateStandingWatchRequest, KeepWatchRequest } from "../api/types.ts";
import { STANDING_WATCH_TARGET_KIND } from "../api/vocab.generated.ts";
import { draftFromSeed, editPatch, normalizeDraft, usesFolders } from "./watch-draft.ts";
import { scheduleKey } from "./watch-schedule-key.ts";
import type { StandingWatchEditorSeed } from "./watch-schedule-preview.ts";
import { watchFolders, type FieldProblem } from "./watch-selectors.ts";
import {
  createProjectStandingWatchAction, keepSessionWatchAction, updateProjectStandingWatchAction,
} from "./watches-actions.ts";

function reviewedRevision(seed: StandingWatchEditorSeed) {
  if (!seed.revision || seed.revision < 1) throw new Error("Reload this watch before saving.");
  return seed.revision;
}

function keepRequest(seed: StandingWatchEditorSeed, value: CreateStandingWatchRequest, enable: boolean): KeepWatchRequest {
  const { conditions, name, prompt, ...settings } = value;
  const body: KeepWatchRequest = settings;
  if (seed.watchId) body.revision = reviewedRevision(seed);
  if (seed.gate && !value.gate) body.clear_gate = true;
  if (enable) body.enable = true;
  if (value.target?.kind === STANDING_WATCH_TARGET_KIND.EXISTING_CHAT) body.workflow_id = SCHEMA_CONSTANTS.DefaultWorkflowId;
  if (seed.name !== name) body.name = name;
  if (seed.prompt !== prompt) body.prompt = prompt;
  // Pin converted one-shot relative delays to the reviewed firing instant so crossing a
  // minute boundary before Keep does not let the host recompute a later wall minute.
  if (seed.convertedRelativeDelay || scheduleKey(seed.conditions) !== scheduleKey(conditions)) {
    body.conditions = conditions;
  }
  return body;
}

export async function saveStandingDraft(
  client: LycaonClient, projectId: string, seed: StandingWatchEditorSeed,
  value: CreateStandingWatchRequest, enable: boolean,
) {
  switch (seed.mode) {
    case "create":
      return createProjectStandingWatchAction(client, projectId, value);
    case "edit": {
      if (!seed.watchId) throw new Error("This watch is unavailable.");
      const patch = editPatch(seed, value, reviewedRevision(seed), enable);
      return updateProjectStandingWatchAction(client, projectId, seed.watchId, patch);
    }
    case "keep": {
      const source = seed.keepSource;
      if (!source) throw new Error("This proposal is unavailable.");
      const request = keepRequest(seed, value, enable);
      const result = await keepSessionWatchAction(client, source.sessionId, source.handle, request);
      return result.standing_watch;
    }
  }
}

export async function keepProposal(
  client: LycaonClient, watch: AgentWatch, seed: StandingWatchEditorSeed, hasPrimaryRoot: () => boolean | undefined, current: () => boolean,
): Promise<FieldProblem | undefined> {
  const draft = draftFromSeed(seed);
  const projectId = watch.project_id;
  const folders = usesFolders(draft) ? watchFolders(await client.getProject(projectId)) : [];
  const workflows: string[] = [SCHEMA_CONSTANTS.DefaultWorkflowId];
  if (draft.workflowId !== SCHEMA_CONSTANTS.DefaultWorkflowId) {
    workflows.push(...(await client.listWorkflows({ projectId })).map(row => row.id));
  }
  if (!current()) return;
  const value = normalizeDraft(draft, folders, workflows, hasPrimaryRoot(), Date.now(), seed);
  if ("field" in value) return value;
  await saveStandingDraft(client, projectId, seed, value, false);
}
