import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";
import { parseTSEnumUnions } from "./openapi-sync.ts";
import type { EventTopic, MessageKind, SessionStatus, SourceEncoding } from "./types.ts";
import * as vocab from "./vocab.generated.ts";
import {
  EVENT_TOPIC,
  MESSAGE_KIND,
  SESSION_STATUS,
  SOURCE_ENCODING,
} from "./vocab.generated.ts";

function toScreamingSnake(name: string): string {
  return name
    .replace(/([A-Z]+)([A-Z][a-z])/g, "$1_$2")
    .replace(/([a-z0-9])([A-Z])/g, "$1_$2")
    .replace(/[^A-Za-z0-9]+/g, "_")
    .replace(/^_+|_+$/g, "")
    .toUpperCase();
}

describe("generated Den vocab value constants", () => {
  it("exports an exact constant namespace for every OpenAPI string enum in types.ts", () => {
    const typesPath = join(dirname(fileURLToPath(import.meta.url)), "types.ts");
    const tsEnums = parseTSEnumUnions(readFileSync(typesPath, "utf8"));
    expect(tsEnums.size).toBeGreaterThan(200);

    const exported = vocab as Record<string, Record<string, string>>;
    const expectedExportNames = new Set<string>();

    for (const [schemaName, wireValues] of tsEnums) {
      const constName = toScreamingSnake(schemaName);
      expectedExportNames.add(constName);
      const table = exported[constName];
      expect(table, `missing vocab constant export ${constName} for ${schemaName}`).toBeDefined();
      expect(Object.values(table ?? {})).toEqual(wireValues);
    }

    expect(new Set(Object.keys(exported))).toEqual(expectedExportNames);
  });

  it("preserves exact literal types and wire values", () => {
    const idle: "idle" = SESSION_STATUS.IDLE;
    const status: SessionStatus = idle;
    const utf8: "utf-8" = SOURCE_ENCODING.UTF_8;
    const encoding: SourceEncoding = utf8;
    const watchUpdated: "watch.updated" = EVENT_TOPIC.WATCH_UPDATED;
    const topic: EventTopic = watchUpdated;
    const boundary: "workflow_boundary" = MESSAGE_KIND.WORKFLOW_BOUNDARY;
    const kind: MessageKind = boundary;

    expect(status).toBe("idle");
    expect(encoding).toBe("utf-8");
    expect(topic).toBe("watch.updated");
    expect(kind).toBe("workflow_boundary");
  });
});
