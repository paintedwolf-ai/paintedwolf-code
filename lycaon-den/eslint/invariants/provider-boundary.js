import { existsSync, readFileSync } from "node:fs";
import path from "node:path";

const repoRoot = path.resolve(import.meta.dirname, "../../..");

function escaped(text) {
  return text.replace(/[.*+?^${}()|[\]\\/]/g, "\\$&");
}

function loadDeclaredProviderKinds() {
  const kinds = new Set();

  const providerKindsPath = path.join(repoRoot, "lycaon/config/packs/painted-wolf/platform/host/provider-kinds.yaml");
  if (existsSync(providerKindsPath)) {
    const text = readFileSync(providerKindsPath, "utf8");
    let inKinds = false;
    for (const line of text.split(/\r?\n/)) {
      if (/^kinds:\s*$/.test(line)) {
        inKinds = true;
        continue;
      }
      if (inKinds && /^\S/.test(line) && !line.startsWith("#")) {
        inKinds = false;
      }
      if (inKinds) {
        const match = /^  ([a-z0-9][a-z0-9_-]*):\s*$/.exec(line);
        if (match) kinds.add(match[1]);
      }
    }
  }

  const providersPath = path.join(repoRoot, "lycaon/config/packs/painted-wolf/platform/host/providers.yaml");
  if (existsSync(providersPath)) {
    for (const match of readFileSync(providersPath, "utf8").matchAll(/^\s*kind:\s*([a-z0-9][a-z0-9_-]*)\s*$/gm)) {
      kinds.add(match[1]);
    }
  }

  const helpersPath = path.join(repoRoot, "lycaon/internal/llm/provider_helpers.go");
  if (existsSync(helpersPath)) {
    const text = readFileSync(helpersPath, "utf8");
    const block = /var\s+providerKindSpecs\s*=\s*map\[string\]ProviderKindSpec\s*\{([\s\S]*?)\n\}/m.exec(text);
    if (block) {
      for (const match of block[1].matchAll(/^\s*"([a-z0-9][a-z0-9_-]*)":/gm)) {
        kinds.add(match[1]);
      }
    }
  }

  if (kinds.size === 0) {
    throw new Error("provider-boundary invariant: loaded zero declared provider kinds from host catalogs");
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
  },
];
