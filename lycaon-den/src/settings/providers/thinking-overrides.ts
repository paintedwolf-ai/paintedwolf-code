import type { ModelPolicy, ModelRef, ProviderMeta, ThinkingCapabilities, ThinkingOverride } from "../../api/types.ts";
import { modelRefKey } from "./models-editor-model.ts";
import { THINKING_CAPABILITY_STATE, THINKING_MODE } from "../../api/vocab.generated.ts";

export function thinkingOverrideFor(policy: ModelPolicy | undefined, ref: ModelRef): ThinkingOverride | undefined {
  return policy?.thinking_overrides?.find((item) => modelRefKey(item) === modelRefKey(ref));
}

export function replaceThinkingOverride(policy: ModelPolicy, ref: ModelRef, override: ThinkingOverride | undefined): ThinkingOverride[] {
  const next = (policy.thinking_overrides ?? []).filter((item) => modelRefKey(item) !== modelRefKey(ref));
  if (override) next.push(override);
  return next;
}

export function thinkingModelRefs(policy: ModelPolicy, inherited?: ModelPolicy): ModelRef[] {
  const refs: ModelRef[] = [];
  for (const source of [policy, inherited]) {
    if (!source) continue;
    for (const slot of [source.coordinator, source.lite]) if (slot) refs.push(slot);
    refs.push(...source.agent_pool.models, ...(source.thinking_overrides ?? []));
  }
  return [...new Map(refs.filter((ref) => ref.provider_id && ref.model).map((ref) => [modelRefKey(ref), ref])).values()];
}

export function thinkingCapabilitiesFor(providers: readonly ProviderMeta[], ref: ModelRef): ThinkingCapabilities {
  return providers.find((provider) => provider.id === ref.provider_id)?.models.find((model) => model.id === ref.model)?.thinking ?? { state: "unknown" };
}

/** A fixed override sets exactly one control; any other shape is unknown. */
type ThinkingControl =
  | { kind: "application" }
  | { kind: "effort"; effort: string }
  | { kind: "enabled"; enabled: boolean }
  | { kind: "budget"; budgetTokens: number }
  | { kind: "unknown" };

function thinkingControl(override: ThinkingOverride): ThinkingControl {
  switch (override.mode) {
    case THINKING_MODE.APPLICATION:
      return { kind: "application" };
    case THINKING_MODE.FIXED: {
      const set: ThinkingControl[] = [];
      if (override.effort) set.push({ kind: "effort", effort: override.effort });
      if (override.enabled != null) set.push({ kind: "enabled", enabled: override.enabled });
      if (override.budget_tokens != null) set.push({ kind: "budget", budgetTokens: override.budget_tokens });
      return set.length === 1 && set[0] ? set[0] : { kind: "unknown" };
    }
    default:
      return { kind: "unknown" };
  }
}

export function thinkingValue(override: ThinkingOverride | undefined): string {
  if (!override) return "";
  const control = thinkingControl(override);
  switch (control.kind) {
    case "application":
      return "application";
    case "effort":
      return `effort:${control.effort}`;
    case "enabled":
      return control.enabled ? "on" : "off";
    case "budget":
      return "budget";
    case "unknown":
      return "";
  }
}

export function thinkingValueLabel(override: ThinkingOverride | undefined): string {
  if (!override) return "Application behavior";
  const control = thinkingControl(override);
  switch (control.kind) {
    case "application":
      return "Application behavior";
    case "effort":
      return control.effort.charAt(0).toUpperCase() + control.effort.slice(1);
    case "enabled":
      return control.enabled ? "Thinking on" : "Thinking off";
    case "budget":
      return `${control.budgetTokens.toLocaleString()} thinking tokens`;
    case "unknown":
      return "Unknown thinking setting";
  }
}

export function thinkingOptions(capabilities: ThinkingCapabilities, project: boolean) {
  const options: { value: string; label: string }[] = project ? [{ value: "application", label: "Use application behavior" }] : [];
  if (capabilities.state !== THINKING_CAPABILITY_STATE.SUPPORTED) return options;
  for (const effort of capabilities.efforts ?? []) options.push({ value: `effort:${effort}`, label: effort.charAt(0).toUpperCase() + effort.slice(1) });
  if (capabilities.can_enable) options.push({ value: "on", label: "On" });
  if (capabilities.can_disable) options.push({ value: "off", label: "Off" });
  if (capabilities.budget) options.push({ value: "budget", label: "Token budget" });
  return options;
}

export function thinkingOverrideValid(override: ThinkingOverride | undefined, capabilities: ThinkingCapabilities): boolean {
  if (!override || override.mode === THINKING_MODE.APPLICATION) return true;
  if (!thinkingOptions(capabilities, false).some((option) => option.value === thinkingValue(override))) return false;
  if (override.budget_tokens != null) return Boolean(capabilities.budget && override.budget_tokens >= capabilities.budget.min && (!capabilities.budget.max || override.budget_tokens <= capabilities.budget.max));
  return true;
}
