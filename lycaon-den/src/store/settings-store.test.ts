import { createEffect, createRoot, flush } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import { createSettingsStore, type SettingsState } from "./settings-store.ts";
import {
  createSettingsInvalidationScheduler,
  SETTINGS_INVALIDATION_MS,
} from "../settings/settings-invalidation.ts";
import { emptyProjects } from "../test/projects-fixture.ts";
import { stubClient } from "../test/client-fixture.ts";
import { wireProject } from "../api/mocks/project-fixture.ts";
import { createLycaonClient } from "../api/client-impl.ts";
import { loadSettingsPanel, refreshSettingsSlices } from "../settings/settings-actions.ts";
import type {
  ApprovalConfigResponse,
  ModelPolicy,
  ReviewSettingsResponse,
  SettingsLimitsResponse,
  SettingsPricingResponse,
} from "../api/types.ts";

describe("scoped settings projections", () => {
  it("publishes overlay and effective policies together without changing device pricing", () => {
    const device = createSettingsStore();
    const project = createSettingsStore(undefined, device);
    const policy = (model: string): ModelPolicy => ({
      coordinator: { provider_id: "local", model },
      lite: { provider_id: "local", model },
      agent_pool: { selection: "round_robin", models: [] },
    });
    const policies = vi.fn();
    const pricing = vi.fn();
    const readPolicies = () => [
      project.state.modelPolicy?.coordinator?.model,
      project.state.effectiveModelPolicy?.coordinator?.model,
    ];
    const dispose = createRoot(close => {
      createEffect(readPolicies, value => { policies(value); });
      createEffect(() => project.state.pricing, value => { pricing(value); });
      return close;
    });
    try {
      flush();
      project.actions.setModelPolicy(policy("overlay"), "project", policy("effective"));
      expect(readPolicies()).toEqual(["overlay", "effective"]);
      flush();
      expect(policies.mock.calls).toEqual([
        [[undefined, undefined]],
        [["overlay", "effective"]],
      ]);
      expect(pricing.mock.calls).toEqual([[undefined]]);

      project.actions.setPricing({ cost_tracking_enabled: true, sources: [], available_sources: [] });
      expect(project.state.pricing).toBe(device.state.pricing);
      expect(project.state.pricing?.cost_tracking_enabled).toBe(true);
      flush();
      expect(pricing).toHaveBeenCalledTimes(2);
      expect(policies).toHaveBeenCalledTimes(2);
    } finally {
      dispose();
    }
  });

  it("keeps what the host was read for during a save over the save's older answer", async () => {
    const store = createSettingsStore();
    const review = (revision: string): ReviewSettingsResponse => ({
      scope: "project",
      review_paths: [],
      owned_review_paths: [],
      inherited_review_paths: [],
      skips: [],
      revision,
      merged_from: ["project"],
    });
    store.actions.setReview(review("before"), "project");

    const overtaken = store.capture();
    await store.load({}, "edit-review", async () => ({ review: review("other window"), reviewProjectId: "project" }));
    overtaken.setReview(review("save"), "project");
    expect(store.state.review?.revision).toBe("other window");

    // Saves that overlap only each other store their answers in the order they arrive.
    const first = store.capture();
    const second = store.capture();
    first.setReview(review("first"), "project");
    second.setReview(review("second"), "project");
    expect(store.state.review?.revision).toBe("second");
  });

  it("settles unresolved project scope as a retryable panel error", async () => {
    const store = createSettingsStore();
    const policy: ModelPolicy = {
      coordinator: { provider_id: "local", model: "resolved" },
      lite: { provider_id: "local", model: "resolved" },
      agent_pool: { selection: "round_robin", models: [] },
    };
    const client = stubClient({
      listProviders: vi.fn(async () => ({ providers: [], model_rule_warnings: [] })),
      listProviderKinds: vi.fn(async () => ({ kinds: [] })),
      listModelRuleWarnings: vi.fn(async () => []),
      getModelPolicySettings: vi.fn(async () => policy),
    });
    await loadSettingsPanel(store, client, [], "providers", "/tmp/missing", { alwaysProjectScope: true });
    expect(store.panelReady(client, "providers")).toBe(true);
    expect(store.panelError(client, "providers")).toBeTruthy();

    // Retrying with a resolvable project scope clears the error and loads the panel.
    await loadSettingsPanel(store, client, [wireProject("/tmp/missing", "proj-1")], "providers", "/tmp/missing", {
      alwaysProjectScope: true,
      projectId: "proj-1",
      bypassSharedRead: true,
    });
    expect(store.panelError(client, "providers")).toBeUndefined();
    expect(store.state.modelPolicy?.coordinator?.model).toBe("resolved");
  });

  it("keeps project policy separate while sharing device providers", async () => {
    const device = createSettingsStore();
    const a = createSettingsStore(undefined, device);
    const b = createSettingsStore(undefined, device);
    const client = {};
    const policy = (model: string): ModelPolicy => ({
      coordinator: { provider_id: "local", model }, lite: { provider_id: "local", model },
      agent_pool: { selection: "round_robin", models: [] },
    });
    await Promise.all([
      a.load(client, "providers", async () => ({ modelPolicy: policy("a"), providers: [] })),
      b.load(client, "providers", async () => ({ modelPolicy: policy("b"), providers: [] })),
    ]);
    expect(a.state.modelPolicy?.coordinator?.model).toBe("a");
    expect(b.state.modelPolicy?.coordinator?.model).toBe("b");
    expect(device.state.modelPolicy).toBeUndefined();
    expect(a.state.providers).toBe(device.state.providers);
  });

  it("does not install an old client's response after the connection changes", async () => {
    const store = createSettingsStore();
    let finish!: (snapshot: Partial<SettingsState>) => void;
    const old = store.load({}, "providers", () => new Promise((resolve) => { finish = resolve; }));
    await Promise.resolve();
    const modelPolicy: ModelPolicy = {
      coordinator: { provider_id: "local", model: "current" },
      lite: { provider_id: "local", model: "current" },
      agent_pool: { selection: "round_robin", models: [] },
    };
    await store.load({}, "providers", async () => ({ providers: [], modelPolicy }));
    finish({ providers: [], modelPolicy: { ...modelPolicy, coordinator: { provider_id: "local", model: "obsolete" } } });
    await old;
    expect(store.state.modelPolicy?.coordinator?.model).toBe("current");
    expect(store.state.error).toBeUndefined();
  });
});

describe("settings invalidation", () => {
  it("debounces providers and model_policy refetch", async () => {
    vi.useFakeTimers();
    const settingsStore = createSettingsStore();
    const listProviders = vi.fn().mockResolvedValue({ providers: [] });
    const getModelPolicySettings = vi.fn().mockResolvedValue({
      coordinator: { provider_id: "openai", model: "gpt-4o" },
      lite: { provider_id: "openai", model: "gpt-4o-mini" },
      agent_pool: { selection: "round_robin", models: [] },
    });

    const scheduler = createSettingsInvalidationScheduler(
      settingsStore,
      () =>
        ({
          listProviders,
          listModelRuleWarnings: vi.fn().mockResolvedValue([]),
          getModelPolicySettings,
          getApprovalsSettings: vi.fn(),
          getLimitsSettings: vi.fn(),
          getPricingSettings: vi.fn().mockResolvedValue({
            cost_tracking_enabled: false,
            sources: [],
            available_sources: [],
          }),
        }) as never,
      () => emptyProjects,
      () => undefined,
    );

    scheduler.schedule(["providers", "model_policy"]);
    expect(listProviders).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(SETTINGS_INVALIDATION_MS);
    expect(listProviders).toHaveBeenCalledOnce();
    expect(getModelPolicySettings).toHaveBeenCalledTimes(2);
    expect(getModelPolicySettings).toHaveBeenCalledWith(undefined, true, { bypassSharedRead: true });

    scheduler.cancel();
    vi.useRealTimers();
  });
});

describe("setApprovals", () => {
  it("clears field_sources and defaults when a device-scope response omits them", () => {
    const settingsStore = createSettingsStore();
    const projectScoped: ApprovalConfigResponse = {
      scope: "project",
      rules: [],
      managed_rules: [],
      merged_from: ["project", "global"],
      approval_posture: "balanced",
      ai_rationale_enabled: true,
      never_ask: false,
      field_sources: {
        approval_posture: "override",
        ai_rationale_enabled: "default",
        never_ask: "default",
      },
      defaults: {
        approval_posture: "light",
        ai_rationale_enabled: true,
        never_ask: false,
      },
    };
    settingsStore.actions.setApprovals(projectScoped);
    expect(settingsStore.state.approvals?.field_sources).toEqual({
      approval_posture: "override",
      ai_rationale_enabled: "default",
      never_ask: "default",
    });
    expect(settingsStore.state.approvals?.defaults).toEqual({
      approval_posture: "light",
      ai_rationale_enabled: true,
      never_ask: false,
    });

    // Scope changes clear fields omitted by the new response.
    const deviceScoped: ApprovalConfigResponse = {
      scope: "global",
      rules: [],
      managed_rules: [],
      merged_from: ["global"],
      approval_posture: "strict",
      ai_rationale_enabled: true,
      never_ask: false,
    };
    settingsStore.actions.setApprovals(deviceScoped);

    expect(settingsStore.state.approvals?.scope).toBe("global");
    expect(settingsStore.state.approvals?.approval_posture).toBe("strict");
    expect(settingsStore.state.approvals?.field_sources).toBeUndefined();
    expect(settingsStore.state.approvals?.defaults).toBeUndefined();
  });
});

function limitsFixture(
  overrides: Partial<SettingsLimitsResponse> = {},
): SettingsLimitsResponse {
  return {
    scope: "project",
    max_iterations: 40,
    overlay_promote_max_iterations: 10,
    max_tool_result_bytes: 100000,
    llm_turn_timeout_ms: 120000,
    coordinator_host_turn_timeout_ms: 600000,
    coordinator_max_sleep_ms: 30000,
    await_parent_workers_timeout_ms: 600000,
    spend_soft_stop: true,
    merged_from: ["project", "global"],
    ...overrides,
  };
}

describe("setLimits", () => {
  it("clears the spend-ceiling fields when a later response omits them", () => {
    const settingsStore = createSettingsStore();
    settingsStore.actions.setLimits(
      limitsFixture({
        session_spend_ceiling_nano_usd: 5000000000,
        spend_warning_ratio: 0.8,
        spend_ceiling_enabled: true,
      }),
    );
    expect(settingsStore.state.limits?.session_spend_ceiling_nano_usd).toBe(5000000000);
    expect(settingsStore.state.limits?.spend_ceiling_enabled).toBe(true);

    // Removing the override clears the absent spend ceiling.
    settingsStore.actions.setLimits(limitsFixture({ scope: "global" }));
    expect(settingsStore.state.limits?.scope).toBe("global");
    expect(settingsStore.state.limits?.session_spend_ceiling_nano_usd).toBeUndefined();
    expect(settingsStore.state.limits?.spend_warning_ratio).toBeUndefined();
    expect(settingsStore.state.limits?.spend_ceiling_enabled).toBeUndefined();
  });
});

describe("setPricing", () => {
  it("clears cost_tracking_since on an on-to-off flip", () => {
    const settingsStore = createSettingsStore();
    const trackingOn: SettingsPricingResponse = {
      cost_tracking_enabled: true,
      cost_tracking_since_at: "2026-08-01T00:00:00Z",
      sources: [],
      available_sources: [],
    };
    settingsStore.actions.setPricing(trackingOn);
    expect(settingsStore.state.pricing?.cost_tracking_since_at).toBe(
      "2026-08-01T00:00:00Z",
    );

    // Disabled tracking omits cost_tracking_since.
    const trackingOff: SettingsPricingResponse = {
      cost_tracking_enabled: false,
      sources: [],
      available_sources: [],
    };
    settingsStore.actions.setPricing(trackingOff);
    expect(settingsStore.state.pricing?.cost_tracking_enabled).toBe(false);
    expect(settingsStore.state.pricing?.cost_tracking_since_at).toBeUndefined();
  });
});

describe("setModelPolicy", () => {
  it("drops a removed pool row instead of leaving it stale", () => {
    const settingsStore = createSettingsStore();
    const withTwoWorkers: ModelPolicy = {
      coordinator: { provider_id: "openai", model: "gpt-4o-mini" },
      lite: { provider_id: "openai", model: "gpt-4o-mini" },
      agent_pool: {
        selection: "round_robin",
        models: [
          { provider_id: "openai", model: "gpt-4o-mini" },
          { provider_id: "ollama", model: "llama3.1" },
        ],
      },
    };
    settingsStore.actions.setModelPolicy(withTwoWorkers, undefined);
    expect(settingsStore.state.modelPolicy?.agent_pool.models).toHaveLength(2);

    const withOneWorker: ModelPolicy = {
      coordinator: { provider_id: "openai", model: "gpt-4o-mini" },
      lite: { provider_id: "ollama", model: "llama3.1" },
      agent_pool: {
        selection: "round_robin",
        models: [{ provider_id: "openai", model: "gpt-4o-mini" }],
      },
    };
    settingsStore.actions.setModelPolicy(withOneWorker, undefined);

    expect(settingsStore.state.modelPolicy?.lite).toEqual({
      provider_id: "ollama",
      model: "llama3.1",
    });
    expect(settingsStore.state.modelPolicy?.agent_pool.models).toEqual([
      { provider_id: "openai", model: "gpt-4o-mini" },
    ]);
  });
});


describe("effective limits invalidation", () => {
  it("refreshes the device and active project after a limits event", async () => {
    vi.useFakeTimers();
    try {
      const store = createSettingsStore();
      store.actions.setEffectiveLimits("project-a", limitsFixture({ session_spend_ceiling_nano_usd: 1230000000 }));
      const getLimitsSettings = vi.fn(async (projectId?: string) =>
        limitsFixture({ scope: projectId ? "project" : "global", session_spend_ceiling_nano_usd: projectId ? 1240000000 : 5000000000 }));
      const client = stubClient({ getLimitsSettings });
      const scheduler = createSettingsInvalidationScheduler(store, () => client, () => [], () => "/worktree/path");
      scheduler.schedule(["limits"]);
      await vi.advanceTimersByTimeAsync(SETTINGS_INVALIDATION_MS);
      expect(store.state.limits?.session_spend_ceiling_nano_usd).toBe(5000000000);
      expect(store.state.effectiveLimits).toMatchObject({ projectId: "project-a", limits: { session_spend_ceiling_nano_usd: 1240000000 } });
      expect(getLimitsSettings).toHaveBeenCalledWith("project-a", { bypassSharedRead: true });
      scheduler.cancel();
    } finally { vi.useRealTimers(); }
  });

  it.each(["project switch", "newer refresh"] as const)("discards a late effective projection after %s", async (change) => {
    const store = createSettingsStore();
    store.actions.setEffectiveLimits("project-a", limitsFixture({ session_spend_ceiling_nano_usd: 1000000000 }));
    let finish!: (value: SettingsLimitsResponse) => void;
    const held = new Promise<SettingsLimitsResponse>((resolve) => { finish = resolve; });
    const client = stubClient({ getLimitsSettings: vi.fn(async (projectId?: string) =>
      projectId ? held : limitsFixture({ scope: "global" })) });
    const old = refreshSettingsSlices(store, client, [], ["limits"]);
    if (change === "project switch") {
      store.actions.setEffectiveLimits("project-b", limitsFixture({ session_spend_ceiling_nano_usd: 3000000000 }));
    } else {
      await refreshSettingsSlices(store, stubClient({ getLimitsSettings: vi.fn(async () =>
        limitsFixture({ session_spend_ceiling_nano_usd: 3000000000 })) }), [], ["limits"]);
    }
    finish(limitsFixture({ session_spend_ceiling_nano_usd: 2000000000 }));
    await old;
    expect(store.state.effectiveLimits?.projectId).toBe(change === "project switch" ? "project-b" : "project-a");
    expect(store.state.effectiveLimits?.limits.session_spend_ceiling_nano_usd).toBe(3000000000);
  });

  it("does not fabricate project limits when no project projection is active", async () => {
    const store = createSettingsStore();
    const getLimitsSettings = vi.fn(async () => limitsFixture({ scope: "global" }));
    await refreshSettingsSlices(store, stubClient({ getLimitsSettings }), [], ["limits"]);
    expect(getLimitsSettings).toHaveBeenCalledExactlyOnceWith(undefined, { bypassSharedRead: true });
    expect(store.state.effectiveLimits).toBeUndefined();
  });

  it("observes fresh settings across real client layers when store-driven pre-mutation loads complete late", async () => {
    vi.useFakeTimers();
    try {
      const connection = { baseUrl: "http://127.0.0.1:8787", apiToken: "settings-token" };
      const client = createLycaonClient(connection);
      const store = createSettingsStore();
      const otherStore = createSettingsStore();
      store.actions.setEffectiveLimits("project-a", limitsFixture({ scope: "project", session_spend_ceiling_nano_usd: 50 }));

      let resolvePanel!: (res: Response) => void;
      let resolveEffective!: (res: Response) => void;
      let globalCalls = 0;
      let effectiveCalls = 0;

      vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
        const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
        if (url.includes("project_id=project-a")) {
          effectiveCalls += 1;
          if (effectiveCalls === 1) return new Promise<Response>((resolve) => { resolveEffective = resolve; });
          return new Response(JSON.stringify(limitsFixture({ scope: "project", session_spend_ceiling_nano_usd: 200 })), { status: 200 });
        }
        globalCalls += 1;
        if (globalCalls === 1) return new Promise<Response>((resolve) => { resolvePanel = resolve; });
        return new Response(JSON.stringify(limitsFixture({ scope: "global", session_spend_ceiling_nano_usd: 250 })), { status: 200 });
      }));

      // Drive pre-mutation reads through actual store writers (panel load on store + otherStore, effective refresh on store).
      const pendingPanel = loadSettingsPanel(store, client, [], "budgets");
      const pendingOtherPanel = loadSettingsPanel(otherStore, client, [], "budgets");
      await Promise.resolve();
      // Ordinary same-generation panel loads share one transport fetch.
      expect(globalCalls).toBe(1);

      const pendingEffective = refreshSettingsSlices(store, client, [], ["limits"]);
      await Promise.resolve();
      expect(effectiveCalls).toBe(1);

      // Post-mutation invalidation fires while both pre-mutation store loads are still in flight.
      const scheduler = createSettingsInvalidationScheduler(store, () => client, () => [], () => undefined);
      scheduler.schedule(["limits"]);
      await vi.advanceTimersByTimeAsync(SETTINGS_INVALIDATION_MS);

      // Effective limits immediately bypassed client-impl getFlights and installed fresh 200.
      expect(effectiveCalls).toBe(2);
      expect(store.state.effectiveLimits?.limits.session_spend_ceiling_nano_usd).toBe(200);

      // Deliver stale pre-mutation responses AFTER invalidation: late completions must not install/overwrite fresh state.
      resolveEffective(new Response(JSON.stringify(limitsFixture({ scope: "project", session_spend_ceiling_nano_usd: 100 })), { status: 200 }));
      resolvePanel(new Response(JSON.stringify(limitsFixture({ scope: "global", session_spend_ceiling_nano_usd: 150 })), { status: 200 }));
      await Promise.all([pendingPanel, pendingOtherPanel, pendingEffective]);

      expect(globalCalls).toBe(2);
      expect(store.state.limits?.session_spend_ceiling_nano_usd).toBe(250);
      expect(store.state.effectiveLimits?.limits.session_spend_ceiling_nano_usd).toBe(200);
      scheduler.cancel();
    } finally {
      vi.unstubAllGlobals();
      vi.useRealTimers();
    }
  });

  it("bypasses shared HTTP reads across separate clients while the first client's panel read is still in flight", async () => {
    try {
      const connection = { baseUrl: "http://127.0.0.1:8787", apiToken: "settings-token" };
      const clientA = createLycaonClient(connection);
      const clientB = createLycaonClient(connection);
      const storeA = createSettingsStore();
      const storeB = createSettingsStore();

      let resolveA!: (res: Response) => void;
      let calls = 0;

      vi.stubGlobal("fetch", vi.fn(async () => {
        calls += 1;
        if (calls === 1) return new Promise<Response>((resolve) => { resolveA = resolve; });
        return new Response(JSON.stringify(limitsFixture({ scope: "global", session_spend_ceiling_nano_usd: 300 })), { status: 200 });
      }));

      // Client A starts an actual store panel load, populating http.ts sharedReads (not yet evicted).
      const pendingA = loadSettingsPanel(storeA, clientA, [], "budgets");
      await Promise.resolve();
      expect(calls).toBe(1);

      // While Client A's original shared read is STILL in flight, Client B refreshes after invalidation.
      await refreshSettingsSlices(storeB, clientB, [], ["limits"]);
      expect(calls).toBe(2);
      expect(storeB.state.limits?.session_spend_ceiling_nano_usd).toBe(300);

      // Resolving Client A's stale read afterwards leaves storeB untouched.
      resolveA(new Response(JSON.stringify(limitsFixture({ scope: "global", session_spend_ceiling_nano_usd: 100 })), { status: 200 }));
      await pendingA;
      expect(storeB.state.limits?.session_spend_ceiling_nano_usd).toBe(300);
    } finally {
      vi.unstubAllGlobals();
    }
  });
});


describe("effective model policy", () => {
  const policy = (model: string): ModelPolicy => ({
    coordinator: { provider_id: "local", model },
    lite: { provider_id: "local", model },
    agent_pool: { selection: "first", models: [] },
  });
  it("keeps resolved defaults separate and discards them on overlay updates", () => {
    const store = createSettingsStore();
    const overlay = policy("");
    const effective = policy("included");
    store.actions.setModelPolicy(overlay, undefined, effective);
    expect(store.state.modelPolicy).toEqual(overlay);
    expect(store.state.effectiveModelPolicy).toEqual(effective);
    store.actions.setModelPolicy(policy("external"), undefined);
    expect(store.state.effectiveModelPolicy).toBeUndefined();
    expect(store.state.modelPolicy).toEqual(policy("external"));
  });
});
