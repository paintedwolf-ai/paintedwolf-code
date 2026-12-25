import { readdirSync, readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";
import { parse as parseYAML } from "yaml";
import { openAPIBundlePath, parseTSEnumUnions } from "./openapi-sync.ts";
import * as vocab from "./vocab.generated.ts";

const repoRoot = join(dirname(fileURLToPath(import.meta.url)), "../../..");

type OpenAPIDocument = {
  components?: {
    schemas?: Record<
      string,
      {
        type?: unknown;
        enum?: unknown;
        const?: unknown;
        "x-wire-constant"?: unknown;
      }
    >;
  };
};

type VocabDeclaration = {
  name?: unknown;
  values?: Array<string | { id?: unknown }>;
  policy_family?: unknown;
  go_package?: string;
  openapi?: boolean;
};

/**
 * Compile-time constraint: every exported vocab namespace member must preserve
 * a narrowed string literal type (if `as const` were dropped, `string extends T`
 * evaluates to `never` and `den:typecheck` fails).
 */
type NarrowedVocabModule<M> = {
  [K in keyof M]: M[K] extends Record<string, string>
    ? { readonly [P in keyof M[K]]: string extends M[K][P] ? never : M[K][P] }
    : never;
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

function loadOpenAPIWireConstants(): Set<string> {
  const doc = parseYAML(readFileSync(openAPIBundlePath(), "utf8")) as OpenAPIDocument;
  const schemas = doc.components?.schemas ?? {};
  const out = new Set<string>();
  for (const [name, schema] of Object.entries(schemas)) {
    if (schema?.["x-wire-constant"] === true && schema?.type === "string" && typeof schema.const === "string") {
      out.add(name);
    }
  }
  return out;
}

function loadVocabDeclarations(): Map<string, string[] | null> {
  const vocabDir = join(repoRoot, "docs/openapi/vocab");
  const files = readdirSync(vocabDir)
    .filter((f) => f.endsWith(".yaml"))
    .sort();
  const out = new Map<string, string[] | null>();
  for (const file of files) {
    const decl = parseYAML(readFileSync(join(vocabDir, file), "utf8")) as VocabDeclaration;
    if (typeof decl?.name !== "string") {
      throw new Error(`invalid vocab declaration in docs/openapi/vocab/${file}`);
    }
    // Storage vocabularies enter the wire contract only when explicitly projected.
    if (decl.go_package && decl.openapi !== true) continue;
    if (typeof decl.policy_family === "string" && decl.policy_family.length > 0 && decl.values === undefined) {
      // Values come from the stock policy family via codegen-wire-enums.
      out.set(decl.name, null);
      continue;
    }
    if (!Array.isArray(decl.values)) {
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

    // Every wire declaration must match the OpenAPI bundle.
    for (const [name, declaredValues] of vocabDecls) {
      if (declaredValues === null) {
        expect(
          openapiEnums.get(name)?.length ?? 0,
          `policy-family vocab declaration ${name} missing or empty in docs/openapi.yaml`,
        ).toBeGreaterThan(0);
        continue;
      }
      expect(
        openapiEnums.get(name),
        `vocab declaration ${name} missing or mismatched in docs/openapi.yaml`,
      ).toEqual(declaredValues);
    }

    // docs/openapi.yaml string enums and types.ts string unions must match bidirectionally
    // (excluding x-wire-constant string `const` schemas, which live in schema-bounds.generated.ts).
    const wireConstants = loadOpenAPIWireConstants();
    const tsEnumNames = [...tsEnums.keys()].filter((name) => !wireConstants.has(name)).sort();
    expect(tsEnumNames).toEqual([...openapiEnums.keys()].sort());

    const exported: Record<string, Record<string, string>> =
      vocab satisfies NarrowedVocabModule<typeof vocab>;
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
});
