import { existsSync, readFileSync } from "node:fs";
import path from "node:path";
import { parse as parseYAML } from "yaml";

const repoRoot = path.resolve(import.meta.dirname, "../../..");

function escaped(text) {
  return text.replace(/[.*+?^${}()|[\]\\/]/g, "\\$&");
}

export function loadDeclaredProviderKinds(root = repoRoot) {
  const kinds = new Set();

  const providerKindsPath = path.join(root, "lycaon/config/packs/painted-wolf/platform/host/provider-kinds.yaml");
  if (existsSync(providerKindsPath)) {
    const doc = parseYAML(readFileSync(providerKindsPath, "utf8"));
    if (doc && typeof doc === "object" && doc.kinds && typeof doc.kinds === "object") {
      for (const kind of Object.keys(doc.kinds)) {
        const trimmed = kind.trim();
        if (trimmed) kinds.add(trimmed);
      }
    }
  }

  const providersPath = path.join(root, "lycaon/config/packs/painted-wolf/platform/host/providers.yaml");
  if (existsSync(providersPath)) {
    const doc = parseYAML(readFileSync(providersPath, "utf8"));
    if (doc && typeof doc === "object" && Array.isArray(doc.providers)) {
      for (const entry of doc.providers) {
        if (entry && typeof entry.kind === "string") {
          const trimmed = entry.kind.trim();
          if (trimmed) kinds.add(trimmed);
        }
      }
    }
  }

  if (kinds.size === 0) {
    throw new Error("provider-boundary invariant: loaded zero declared provider kinds from structured YAML catalogs");
  }
  return [...kinds].sort();
}

const PROVIDER_KIND_PATTERN = loadDeclaredProviderKinds().map(escaped).join("|");

/** Den reads provider behavior from declared wire/catalog properties, never provider-kind literals. */
export default [
  {
    name: "no-provider-kind-literals",
    message: "Read provider capabilities from declared wire properties or the generated provider catalog, never provider-kind literals.",
    files: ["src/**/*.{ts,tsx}"],
    ignores: [
      "src/**/*.generated.{ts,tsx}",
      "src/api/types.ts",
      "src/test/**/*.{ts,tsx}",
      "src/api/mocks/**/*.{ts,tsx}",
    ],
    syntax: [
      `Literal[value=/^(?:${PROVIDER_KIND_PATTERN})$/]`,
      `TemplateElement[value.raw=/^(?:${PROVIDER_KIND_PATTERN})$/]`,
    ],
    seed: {
      file: "src/settings/providers/cloudflare-endpoint.ts",
      code: `export const isAnthropic = (kind: string) => kind === "anthropic";`,
    },
    cases: [
      {
        file: "src/settings/providers/cloudflare-endpoint.ts",
        code: `export const isNative = (kind: string) => kind === "nativegen";`,
        errors: 1,
      },
      {
        file: "src/settings/providers/cloudflare-endpoint.ts",
        code: "export const tmpl = () => `nativegen`;",
        errors: 1,
      },
      {
        file: "src/settings/providers/cloudflare-endpoint.ts",
        code: `export const unknownKind = (kind: string) => kind === "unknown_vendor";`,
        errors: 0,
      },
      {
        file: "src/test/client-fixture.ts",
        code: `export const mockKind = () => "anthropic";`,
        errors: 0,
      },
    ],
  },
];
