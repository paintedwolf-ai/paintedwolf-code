import { describe, expect, it } from "vitest";
import { changedLimitsFields } from "./limits-model.ts";
import type { SettingsLimitsResponse } from "../../api/types.ts";

const sampleLimits = (): SettingsLimitsResponse => ({
  scope: "global",
  max_iterations: 500,
  overlay_promote_max_iterations: 150,
  max_tool_result_bytes: 131072,
  coordinator_loop: true,
  max_coordinator_loop_cycles: 64,
  llm_turn_timeout_ms: 10800000,
  coordinator_host_turn_timeout_ms: 10800000,
  coordinator_max_sleep_ms: 10800000,
  await_parent_workers_timeout_ms: 10800000,
  session_spend_ceiling_nano_usd: 5000000000,
  spend_ceiling_enabled: true,
  spend_soft_stop: true,
  merged_from: ["bundled"],
});

describe("limits field edits", () => {
  it("sends changed fields and explicit inheritance resets", () => {
    expect(changedLimitsFields(sampleLimits(), {
      max_iterations: 500,
      spend_ceiling_enabled: false,
      session_spend_ceiling_nano_usd: null,
    })).toEqual({ spend_ceiling_enabled: false, session_spend_ceiling_nano_usd: null });
  });
});
