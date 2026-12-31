import { readFileSync } from "node:fs";
import path from "node:path";
import { parse as parseYaml } from "yaml";
import { describe, expect, it } from "vitest";
import { pendingAction } from "../action/part-action.ts";
import { isWaitTool } from "../session/wait-target-activity.ts";
import { isWorkerDispatchTool } from "../task/task-result-model.ts";
import { activityCandidate } from "./activity-span-model.ts";
import { isOutputReadTool } from "./command-activity-facts.ts";
import { presentedToolName } from "./presented-tool-name.ts";
import { isDiscoveryRequest } from "./structured/discovery.ts";
import { toolSchemaNames } from "./tool-catalog-tools.ts";
import { resolveChickletTitle } from "./tool-chicklet-titles.ts";
import { classifyToolKind, type ToolPartView } from "./tool-part-model.ts";
import {
  DISCOVERY_TOOLS,
  OUTPUT_READ_TOOLS,
  TOOL_ACTION_LABELS,
  TOOL_ACTIVITY_PRESENTATION,
  TOOL_CARD_KINDS,
  TOOL_CHAT_ITEMS,
  TOOL_CHICKLET_TITLE_KEYS,
  TOOL_PROGRAM_ACTIVITY,
  TOOL_RETIREMENT_SUCCESSORS,
  WAIT_TOOLS,
  WORKER_DISPATCH_TOOLS,
} from "./tool-presentation.generated.ts";
import {
  FORM_PROGRAM_TOOLS,
  isFormProgramTool,
  PROGRAM_ACTIVITY_TOOLS,
} from "./tool-transcript-visibility.ts";

type RetirementDoc = {
  vocabularies: {
    tools: Record<string, string[] | { content_contract: string; version: number }>;
  };
};

const RETIREMENTS_PATH = path.resolve(
  import.meta.dirname,
  "../../../../schemas/agent-public-retirements.json",
);
const RETIREMENTS = JSON.parse(readFileSync(RETIREMENTS_PATH, "utf8")) as RetirementDoc;

type PresentationYamlEntry = {
  activity?: {
    headline?: string;
    salience?: "incidental" | "supporting" | "primary" | "defining";
    role?: string;
  };
};
type PresentationYamlDoc = {
  tools: Record<string, PresentationYamlEntry>;
  retired_tools?: Record<string, PresentationYamlEntry>;
};

const PRESENTATION_YAML_PATH = path.resolve(
  import.meta.dirname,
  "../../../../lycaon/config/packs/painted-wolf/platform/tools/tool-presentation.yaml",
);
const PRESENTATION_YAML = parseYaml(
  readFileSync(PRESENTATION_YAML_PATH, "utf8"),
) as PresentationYamlDoc;
const SALIENCE_WEIGHTS = {
  incidental: 0,
  supporting: 1,
  primary: 3,
  defining: 6,
} as const;
const LIVE_TOOLS = Object.keys(TOOL_CHICKLET_TITLE_KEYS).sort();

function samplePart(tool: string): ToolPartView {
  return {
    id: `msg:${tool}`,
    toolCallId: `call:${tool}`,
    assistantMessageId: "msg",
    messageId: "msg",
    tool,
    kind: classifyToolKind(tool),
    status: "running",
    args: {},
  };
}

function sampleActivity(tool: string) {
  const candidate = activityCandidate({
    kind: "tool",
    key: `tool:${tool}`,
    part: samplePart(tool),
    batchOrder: 0,
  });
  return {
    headline: candidate.headline,
    weight: candidate.weight,
    role: candidate.role,
  };
}

describe("presentation catalog enumeration", () => {
  it("matches every live tool predicate to its generated presentation property", () => {
    expect(LIVE_TOOLS.length).toBeGreaterThan(0);

    for (const tool of LIVE_TOOLS) {
      const programActivity = TOOL_PROGRAM_ACTIVITY[tool];
      const wantProgram = programActivity !== undefined;
      const wantForm = programActivity === "form";
      const wantDiscovery = DISCOVERY_TOOLS.includes(tool);
      const wantDispatch = WORKER_DISPATCH_TOOLS.includes(tool);
      const wantOutputRead = OUTPUT_READ_TOOLS.includes(tool);
      const wantWait = WAIT_TOOLS.includes(tool);

      expect(PROGRAM_ACTIVITY_TOOLS.has(tool), `${tool} PROGRAM_ACTIVITY_TOOLS`).toBe(wantProgram);
      expect(isFormProgramTool(tool), `${tool} form program_activity`).toBe(wantForm);
      expect(FORM_PROGRAM_TOOLS.has(tool), `${tool} FORM_PROGRAM_TOOLS`).toBe(wantForm);

      expect(isDiscoveryRequest(tool, { need: "discovery:catalog" }), `${tool} discovery request`).toBe(wantDiscovery);

      expect(isWorkerDispatchTool(tool), `${tool} worker_dispatch`).toBe(wantDispatch);
      expect(isOutputReadTool(tool), `${tool} output_read`).toBe(wantOutputRead);
      expect(isWaitTool(tool), `${tool} wait_tool`).toBe(wantWait);

      expect(classifyToolKind(tool), `${tool} card kind`).toBe(TOOL_CARD_KINDS[tool] ?? "generic");
      expect(pendingAction(samplePart(tool)).label, `${tool} action label`).toBe(TOOL_ACTION_LABELS[tool]);

      const expectedActivity = TOOL_ACTIVITY_PRESENTATION[tool];
      expect(expectedActivity, `${tool} activity presentation`).toBeDefined();
      expect(sampleActivity(tool), `${tool} activity candidate`).toEqual({
        headline: expectedActivity!.headline,
        weight: expectedActivity!.weight,
        role: expectedActivity!.role,
      });

      if (TOOL_CHAT_ITEMS[tool]) {
        expect(expectedActivity!.role, `${tool} chat_item coordination role`).toBe("coordination");
      }
    }
  });

  it("matches every live and retired emitted activity weight to the authored YAML salience", () => {
    const authoredEntries = [
      ...Object.entries(PRESENTATION_YAML.tools),
      ...Object.entries(PRESENTATION_YAML.retired_tools ?? {}),
    ];
    expect(authoredEntries.length).toBeGreaterThan(0);

    for (const [tool, entry] of authoredEntries) {
      const salience = entry.activity?.salience;
      expect(salience, `${tool} authored salience`).toBeDefined();
      const expectedWeight = SALIENCE_WEIGHTS[salience!];
      expect(TOOL_ACTIVITY_PRESENTATION[tool]?.weight, `${tool} emitted weight`).toBe(expectedWeight);
      expect(sampleActivity(tool).weight, `${tool} candidate weight`).toBe(expectedWeight);
    }
  });

  it("resolves every retired tool absent from the live catalog and preserves live tools", () => {
    const retiredEntries = Object.entries(RETIREMENTS.vocabularies.tools);
    expect(retiredEntries.length).toBeGreaterThan(0);

    let liveOverlapCount = 0;
    let successorBackedCount = 0;
    let ownEntryCount = 0;

    for (const [name, retirement] of retiredEntries) {
      if (LIVE_TOOLS.includes(name)) {
        liveOverlapCount += 1;
        expect(TOOL_RETIREMENT_SUCCESSORS[name], `live tool ${name} must not redirect`).toBeUndefined();
        expect(presentedToolName(name), `live tool ${name} keeps its own name`).toBe(name);
        expect(classifyToolKind(name), `live tool ${name} keeps its own kind`).toBe(TOOL_CARD_KINDS[name] ?? "generic");
        expect(pendingAction(samplePart(name)).label, `live tool ${name} keeps its own label`).toBe(TOOL_ACTION_LABELS[name]);
        expect(sampleActivity(name), `live tool ${name} keeps its own activity`).toEqual({
          headline: TOOL_ACTIVITY_PRESENTATION[name]!.headline,
          weight: TOOL_ACTIVITY_PRESENTATION[name]!.weight,
          role: TOOL_ACTIVITY_PRESENTATION[name]!.role,
        });
        continue;
      }

      if (Array.isArray(retirement) && retirement.length > 0 && TOOL_PROGRAM_ACTIVITY[retirement[0]!] !== "form") {
        successorBackedCount += 1;
        const firstSuccessor = retirement[0]!;
        expect(TOOL_RETIREMENT_SUCCESSORS[name], `${name} successor`).toBe(firstSuccessor);
        expect(presentedToolName(name), `${name} presented name`).toBe(firstSuccessor);
        expect(classifyToolKind(name), `${name} card kind`).toBe(classifyToolKind(firstSuccessor));
        expect(pendingAction(samplePart(name)).label, `${name} label`).toBe(pendingAction(samplePart(firstSuccessor)).label);
        expect(sampleActivity(name), `${name} activity`).toEqual(sampleActivity(firstSuccessor));
        continue;
      }

      ownEntryCount += 1;
      expect(TOOL_RETIREMENT_SUCCESSORS[name], `${name} is not presented by a successor`).toBeUndefined();
      expect(presentedToolName(name), `${name} keeps its own retired entry`).toBe(name);
      expect(classifyToolKind(name), `${name} card kind`).toBe(TOOL_CARD_KINDS[name] ?? "generic");
      expect(TOOL_ACTION_LABELS[name], `${name} declared label`).toBeTruthy();
      expect(pendingAction(samplePart(name)).label, `${name} label`).toBe(TOOL_ACTION_LABELS[name]);
      const declaredActivity = TOOL_ACTIVITY_PRESENTATION[name];
      expect(declaredActivity, `${name} declared activity`).toBeDefined();
      expect(sampleActivity(name), `${name} activity`).toEqual({
        headline: declaredActivity!.headline,
        weight: declaredActivity!.weight,
        role: declaredActivity!.role,
      });
    }

    expect(liveOverlapCount).toBeGreaterThan(0);
    expect(successorBackedCount).toBeGreaterThan(0);
    expect(ownEntryCount).toBeGreaterThan(0);
  });

  it.each(["constructor", "__proto__", "unknown_custom_tool"])(
    "treats unknown tool %s as unknown across presentation consumers",
    (name) => {
      expect(presentedToolName(name)).toBe(name);
      expect(classifyToolKind(name)).toBe("generic");
      expect(pendingAction(samplePart(name)).label).toBe(name);
      expect(resolveChickletTitle(name, { path: "src/app.ts" })).toBe("src/app.ts");
      expect(resolveChickletTitle(name, {})).toBeUndefined();
      expect(sampleActivity(name)).toEqual({
        headline: name,
        weight: 1,
        role: undefined,
      });
      expect(isFormProgramTool(name)).toBe(false);
      expect(PROGRAM_ACTIVITY_TOOLS.has(name)).toBe(false);
      expect(isDiscoveryRequest(name, { need: "discovery:catalog" })).toBe(false);
      expect(isWorkerDispatchTool(name)).toBe(false);
      expect(isOutputReadTool(name)).toBe(false);
      expect(isWaitTool(name)).toBe(false);
    },
  );
});
