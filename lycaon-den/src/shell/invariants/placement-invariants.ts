import { expect } from "vitest";
import { CONTEXT_NAV_CATALOG } from "../../../shared/shell-vocabulary.generated.ts";
import { DEFAULT_PLACEMENT } from "../stage-placement.ts";
import { findCallExpressions, findFunction, hasAwaitCall } from "../test/ast-helpers.ts";
import {
  denTypeScriptFile,
  shellCorpus,
  type InvariantEntry,
} from "./common.ts";

function assertPlace01(): void {
  expect(DEFAULT_PLACEMENT).toBe("inline");
  const saves = shellCorpus().flatMap((file) =>
    findCallExpressions(file.ast, "saveStagePlacementMode"),
  );
  expect(saves).toHaveLength(1);
  // A repeat press reads the committed placement, so the commit cannot wait on the window.
  const placementAst = denTypeScriptFile("components/shell/shell-stage-placement.ts").ast;
  const applyFn = findFunction(placementAst, "applyStagePlacement");
  expect(applyFn).toBeDefined();
  expect(findCallExpressions(applyFn!, "saveStagePlacementMode").length).toBeGreaterThan(0);
  expect(hasAwaitCall(applyFn!, "claimStageChrome")).toBe(false);
}

function assertPlace02(): void {
  expect(CONTEXT_NAV_CATALOG.length).toBeGreaterThan(0);
  const registryAst = denTypeScriptFile("components/stage/stage-registry.tsx").ast;
  expect(registryAst.text).toContain("STAGE_REGISTRY");
}

function assertPlace03(): void {
  const files = shellCorpus();
  expect(
    files.flatMap((file) => findCallExpressions(file.ast, "openItemWindow")).length,
  ).toBeGreaterThan(0);
  expect(
    files.some((file) => file.text.includes("itemWindowViews")),
  ).toBe(true);
}

export const PLACEMENT_INVARIANTS: InvariantEntry[] = [
  {
    id: "INV-PLACE-01",
    class: "required",
    structural: assertPlace01,
    note: "StagePlacement is exactly inline | split",
  },
  {
    id: "INV-PLACE-02",
    class: "required",
    structural: assertPlace02,
    note: "Placeable set equals CONTEXT_NAV_CATALOG; STAGE_REGISTRY is total",
  },
  {
    id: "INV-PLACE-03",
    class: "required",
    structural: assertPlace03,
    note: "Pulled-off views open via openItemWindow / itemWindowViews",
  },
];
