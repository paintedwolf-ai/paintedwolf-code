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
  if (!existsSync(providerKindsPath)) {
    throw new Error(`provider-boundary invariant: missing required catalog ${providerKindsPath}`);
  }
  const kindsDoc = parseYAML(readFileSync(providerKindsPath, "utf8"));
  let kindsFromCatalog = 0;
  if (kindsDoc && typeof kindsDoc === "object" && kindsDoc.kinds && typeof kindsDoc.kinds === "object") {
    for (const kind of Object.keys(kindsDoc.kinds)) {
      const trimmed = kind.trim();
      if (trimmed) {
        kinds.add(trimmed);
        kindsFromCatalog += 1;
      }
    }
  }
  if (kindsFromCatalog === 0) {
    throw new Error(`provider-boundary invariant: loaded zero provider kinds from ${providerKindsPath}`);
  }

  const providersPath = path.join(root, "lycaon/config/packs/painted-wolf/platform/host/providers.yaml");
  if (!existsSync(providersPath)) {
    throw new Error(`provider-boundary invariant: missing required catalog ${providersPath}`);
  }
  const providersDoc = parseYAML(readFileSync(providersPath, "utf8"));
  let kindsFromProviders = 0;
  if (providersDoc && typeof providersDoc === "object" && Array.isArray(providersDoc.providers)) {
    for (const entry of providersDoc.providers) {
      if (entry && typeof entry.kind === "string") {
        const trimmed = entry.kind.trim();
        if (trimmed) {
          kinds.add(trimmed);
          kindsFromProviders += 1;
        }
      }
    }
  }
  if (kindsFromProviders === 0) {
    throw new Error(`provider-boundary invariant: loaded zero provider kinds from ${providersPath}`);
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
