import { createMemo, createSignal, createUniqueId, useContext } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import { SCHEMA_CONSTANTS } from "../../api/schema-bounds.generated.ts";
import { createSurfaceQuery } from "../../ui/surface-query.ts";
import { draftFromSeed, normalizeDraft, usesFolders, type WatchDraft } from "../../watches/watch-draft.ts";
import { isValidTimeZone } from "../../watches/watch-format.ts";
import type { StandingWatchEditorSeed } from "../../watches/watch-schedule-preview.ts";
import { watchFolders, type FieldProblem } from "../../watches/watch-selectors.ts";
import { PrimaryRootContext } from "../shell/shell-scope.ts";
import { hasSettings } from "./WatchRunFields.tsx";
import type { WatchFields } from "./WatchSelectorFields.tsx";

export function createWatchForm(projectId: string, backend: () => LycaonClient | null, seed: StandingWatchEditorSeed) {
  const primary = useContext(PrimaryRootContext);
  const hasPrimaryRoot = () => primary(projectId);
  const initial = draftFromSeed(seed);
  const [draft, setDraft] = createSignal(initial);
  const [reported, setProblem] = createSignal<FieldProblem>();
  const problem = () => reported()?.field === "target" && hasPrimaryRoot() !== false ? undefined : reported();
  const [settings, setSettings] = createSignal(hasSettings(initial));
  const [zone, setZone] = createSignal(!isValidTimeZone(initial.timeZone));
  const source = () => {
    const client = backend();
    return client ? { client, key: projectId } : null;
  };
  const roots = createSurfaceQuery({
    name: "standing-watch-folders", source: () => usesFolders(draft()) ? source() : null, required: false,
    load: async ({ client, key }) => watchFolders(await client.getProject(key)),
  });
  const catalog = createSurfaceQuery({
    name: "standing-watch-workflows", required: false,
    source: () => settings() || draft().workflowId !== SCHEMA_CONSTANTS.DefaultWorkflowId ? source() : null,
    load: async ({ client, key }) => (await client.listWorkflows({ projectId: key })).map(row => row.id),
  });
  const workflows = createMemo(() => Array.from(new Set([SCHEMA_CONSTANTS.DefaultWorkflowId, ...(catalog.value() ?? [])])));
  const prefix = createUniqueId() + "-";
  const id = (field: string) => prefix + field;
  const focus = (field: string) => queueMicrotask(() => document.getElementById(id(field))?.focus());
  const fields: WatchFields = {
    id,
    describedBy: field => problem()?.field === field ? id("error") : undefined,
    get folders() { return roots.error() ? undefined : roots.value(); },
    get folderError() { return roots.error() ? "Could not load project folders." : undefined; },
    retry: () => void roots.refresh(),
  };
  const change = (patch: Partial<WatchDraft>) => {
    setProblem(undefined);
    setDraft(previous => ({ ...previous, ...patch }));
  };
  const report = (error: FieldProblem) => {
    if (/^(gate|session|workflow|target)/.test(error.field)) setSettings(true);
    if (error.field === "zone") setZone(true);
    setProblem(error);
    focus(error.field);
  };
  const validate = (value: WatchDraft) => normalizeDraft(value, fields.folders ?? [], workflows(), hasPrimaryRoot(), Date.now(), seed);
  const revalidate = async (value: WatchDraft, client: LycaonClient) => {
    const folders = await roots.refresh();
    return normalizeDraft(value, backend() === client && folders ? folders : [], workflows(), hasPrimaryRoot(), Date.now(), seed);
  };
  return {
    hasPrimaryRoot, draft, fields, change, settings, workflows, zone, problem, validate, revalidate, report,
    dirty: () => JSON.stringify(initial) !== JSON.stringify(draft()),
    toggleSettings: () => setSettings(value => !value),
    editZone() {
      const open = !zone();
      setZone(open);
      if (open) focus("zone");
    },
    reloadWorkflows: () => void catalog.refresh(),
    workflowError: () => catalog.error() ?? undefined,
  };
}
