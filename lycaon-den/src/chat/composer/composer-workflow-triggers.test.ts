import { describe, expect, it } from "vitest";
import type { WorkflowSummary } from "../../api/types.ts";
import { resolveComposerWorkflowStart } from "../workflow/workflow-arm.ts";
import {
  filterWorkflowSlashSuggestions,
  workflowSlashSuggestionsFromCatalog,
} from "./composer-workflow-triggers.ts";

const catalog: WorkflowSummary[] = [
  { id: "plan", version: "1.0.0", name: "Plan", trigger: "/plan" },
  { id: "options", version: "1.0.0", name: "Design options", trigger: "/options" },
  { id: "recon-pack", version: "1.0.0", name: "Recon", trigger: "/recon" },
  { id: "security-survey", version: "1.0.0", name: "Security", trigger: "/security-survey" },
  { id: "bugbash", version: "1.0.0", name: "Bugbash", trigger: "/bugbash" },
];

describe("composer-workflow-triggers", () => {
  it("builds structured slash suggestions and filters by prefix", () => {
    const rows = workflowSlashSuggestionsFromCatalog(catalog);
    expect(rows.find((r) => r.trigger === "/options")?.label).toBe("Design options");
    expect(rows.find((r) => r.trigger === "/plan")?.workflow_id).toBe("plan");
    expect(rows.find((r) => r.trigger === "/plan")?.preset_id).toBeUndefined();
    expect(filterWorkflowSlashSuggestions("/opt", catalog).map((r) => r.trigger)).toEqual([
      "/options",
    ]);
  });

  it("carries and selects the workflow version that declares a slash trigger", () => {
    const multiVersionCatalog: WorkflowSummary[] = [
      { id: "plan", version: "1.0.0", name: "Plan v1", trigger: "/plan-v1" },
      {
        id: "plan",
        version: "2.0.0",
        name: "Plan v2",
        trigger: "/plan-v2",
        presets: [{ id: "fast", name: "Fast plan", trigger: "/plan-fast" }],
      },
    ];
    const rows = workflowSlashSuggestionsFromCatalog(multiVersionCatalog);
    expect(rows.find((r) => r.trigger === "/plan-v2")).toMatchObject({
      workflow_id: "plan",
      workflow_version: "2.0.0",
    });
    expect(rows.find((r) => r.trigger === "/plan-fast")).toMatchObject({
      workflow_id: "plan",
      workflow_version: "2.0.0",
      preset_id: "fast",
    });

    const resolved = resolveComposerWorkflowStart({
      text: "/plan-v2",
      catalog: multiVersionCatalog,
      armed: null,
    });
    expect(resolved).toMatchObject({
      kind: "arm",
      armed: { workflow_id: "plan", workflow_version: "2.0.0", trigger: "/plan-v2" },
    });

    const resolvedPreset = resolveComposerWorkflowStart({
      text: "/plan-fast",
      catalog: multiVersionCatalog,
      armed: null,
    });
    expect(resolvedPreset).toMatchObject({
      kind: "arm",
      armed: { workflow_id: "plan", workflow_version: "2.0.0", preset_id: "fast", trigger: "/plan-fast" },
    });
  });
});
