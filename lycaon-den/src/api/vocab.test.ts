import { readdirSync, readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";
import { parse as parseYAML } from "yaml";
import { openAPIBundlePath, parseTSEnumUnions } from "./openapi-sync.ts";
import type { EventTopic, MessageKind, SessionStatus, SourceEncoding } from "./types.ts";
import * as vocab from "./vocab.generated.ts";
import {
  EVENT_TOPIC,
  MESSAGE_KIND,
  SESSION_STATUS,
  SOURCE_ENCODING,
} from "./vocab.generated.ts";

const repoRoot = join(dirname(fileURLToPath(import.meta.url)), "../../..");

type OpenAPIDocument = {
  components?: {
    schemas?: Record<string, { type?: unknown; enum?: unknown }>;
  };
};

type VocabDeclaration = {
  name?: unknown;
  values?: Array<string | { id?: unknown }>;
};

function toScreamingSnake(name: string): string {
  return name
    .replace(/([A-Z]+)([A-Z][a-z])/g, "$1_$2")
    .replace(/([a-z0-9])([A-Z])/g, "$1_$2")
    .replace(/[^A-Za-z0-9]+/g, "_")
    .replace(/^_+|_+$/g, "")
    .toUpperCase();
}

function loadOpenAPIStringEnums(): Map<string, string[]> {
  const doc = parseYAML(readFileSync(openAPIBundlePath(), "utf8")) as OpenAPIDocument;
  const schemas = doc.components?.schemas ?? {};
  const out = new Map<string, string[]>();
  for (const [name, schema] of Object.entries(schemas)) {
    if (schema?.type !== "string" || !Array.isArray(schema.enum)) continue;
    out.set(
      name,
      schema.enum.map((v) => String(v)),
    );
  }
  return out;
}

function loadVocabDeclarations(): Map<string, string[]> {
  const vocabDir = join(repoRoot, "docs/openapi/vocab");
  const files = readdirSync(vocabDir)
    .filter((f) => f.endsWith(".yaml"))
    .sort();
  const out = new Map<string, string[]>();
  for (const file of files) {
    const decl = parseYAML(readFileSync(join(vocabDir, file), "utf8")) as VocabDeclaration;
    if (typeof decl?.name !== "string" || !Array.isArray(decl.values)) {
      throw new Error(`invalid vocab declaration in docs/openapi/vocab/${file}`);
    }
    const values = decl.values.map((entry) =>
      typeof entry === "string" ? entry : String(entry?.id ?? ""),
    );
    out.set(decl.name, values);
  }
  return out;
}

describe("generated Den vocab value constants", () => {
  it("matches every OpenAPI string enum and vocab declaration bidirectionally", () => {
    const openapiEnums = loadOpenAPIStringEnums();
    const vocabDecls = loadVocabDeclarations();
    const typesPath = join(dirname(fileURLToPath(import.meta.url)), "types.ts");
    const tsEnums = parseTSEnumUnions(readFileSync(typesPath, "utf8"));

    expect(openapiEnums.size).toBeGreaterThan(0);
    expect(vocabDecls.size).toBeGreaterThan(0);

    // Every docs/openapi/vocab/*.yaml declaration must match docs/openapi.yaml.
    for (const [name, declaredValues] of vocabDecls) {
      expect(
        openapiEnums.get(name),
        `vocab declaration ${name} missing or mismatched in docs/openapi.yaml`,
      ).toEqual(declaredValues);
    }

    // docs/openapi.yaml string enums and types.ts string unions must match bidirectionally.
    expect([...tsEnums.keys()].sort()).toEqual([...openapiEnums.keys()].sort());

    const exported = vocab as Record<string, Record<string, string>>;
    const expectedExportNames = new Set<string>();

    // Forward check: every declared OpenAPI string enum and wire member is present.
    for (const [schemaName, wireValues] of openapiEnums) {
      expect(tsEnums.get(schemaName), `types.ts mismatch for ${schemaName}`).toEqual(wireValues);
      const constName = toScreamingSnake(schemaName);
      expectedExportNames.add(constName);
      const table = exported[constName];
      expect(table, `missing vocab constant export ${constName} for ${schemaName}`).toBeDefined();
      expect(Object.values(table ?? {}), `member mismatch for ${constName}`).toEqual(wireValues);
    }

    // Reverse check: no undeclared or stale namespace exists in vocab.generated.ts.
    const actualExportNames = Object.keys(exported)
      .filter((name) => name !== "$$moduleUrl")
      .sort();
    expect(actualExportNames).toEqual([...expectedExportNames].sort());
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
