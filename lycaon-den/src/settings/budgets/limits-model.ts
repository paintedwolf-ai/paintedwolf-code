import { createMemo, createSignal } from "solid-js";
import type { SettingsLimitsPatch, SettingsLimitsResponse } from "../../api/types.ts";

type LimitsEdits = { [K in keyof SettingsLimitsPatch]?: Exclude<SettingsLimitsPatch[K], null> };

/** Only explicit field edits belong in a PATCH; effective inherited values stay at the host. */
export function changedLimitsFields(limits: SettingsLimitsResponse, edits: SettingsLimitsPatch): SettingsLimitsPatch {
  return Object.fromEntries(Object.entries(edits).filter(([key, value]) =>
    value !== undefined && (value === null || value !== limits[key as keyof SettingsLimitsPatch])));
}

export function createLimitsDraft(limits: () => SettingsLimitsResponse | undefined) {
  let edits: LimitsEdits = {};
  const [editVersion, bumpEditVersion] = createSignal(0);
  let saving = false;
  const publishEdits = (next: LimitsEdits) => {
    edits = next;
    bumpEditVersion(value => value + 1);
  };
  const value = createMemo(() => {
    const current = limits();
    editVersion();
    return current ? { ...current, ...edits } : undefined;
  });
  return {
    value,
    dirty: () => { editVersion(); return Object.keys(edits).length > 0; },
    edit<K extends keyof LimitsEdits>(key: K, next: LimitsEdits[K]) {
      const updated = { ...edits, [key]: next };
      // A revert during a save must follow the in-flight write back to the host.
      if (!saving && next === limits()?.[key]) delete updated[key];
      publishEdits(updated);
    },
    beginSave() { saving = true; return edits; },
    acknowledge(sent: LimitsEdits) {
      const remaining = { ...edits };
      for (const key of Object.keys(sent) as (keyof LimitsEdits)[]) {
        if (remaining[key] === sent[key]) delete remaining[key];
      }
      publishEdits(remaining);
    },
    finishSave() { saving = false; },
  };
}
