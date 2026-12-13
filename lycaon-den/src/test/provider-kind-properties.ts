import { readFileSync } from "node:fs";
import { join } from "node:path";
import YAML from "yaml";
import type { ProviderKindTemplate } from "../api/types.ts";

type FormProperties = Pick<ProviderKindTemplate,
  "picker_group" | "api_key_optional" | "requires_account_id" | "requires_deployments">;

const catalog = join(import.meta.dirname, "../../../lycaon/config/packs/painted-wolf/platform/host/provider-kinds.yaml");
const declarations = YAML.parse(readFileSync(catalog, "utf8")) as { kinds: Record<string, FormProperties> };

export const providerKindProperties = Object.fromEntries(Object.entries(declarations.kinds).map(([kind, entry]) => [
  kind, {
    picker_group: entry.picker_group,
    api_key_optional: entry.api_key_optional,
    requires_account_id: entry.requires_account_id,
    requires_deployments: entry.requires_deployments,
  },
])) as Record<string, FormProperties>;
