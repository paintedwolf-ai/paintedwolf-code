import { providerKindProperties } from "../../test/provider-kind-properties.ts";
import { describe, expect, it } from "vitest";
import { coordinatorModelVisionSupport } from "../../chat/composer/composer-vision.ts";
import { thinkingOptions } from "./thinking-overrides.ts";
import type { LocalRuntimeState, ModelPolicy, ProviderKindTemplate, ProviderMeta } from "../../api/types.ts";
import {
  addPoolRow,
  assignmentPatch,
  clearProviderFromModelPolicy,
  defaultModelPatch,
  hasDefaultModel,
  providerRemovalPatch,
  summarizerPatch,
  summarizerOverrideRef,
  groupProvidersByKind,
  hasReadyProvider,
  providerCatalogStatusHint,
  providerDiscoveryStatusHint,
  providerIsReady,
  modelAssignmentOptions,
  nextNumberedProviderLabel,
  modelAssignmentOptionGroups,
  modelAssignmentOptionGroupsForPicker,
  providerEndpointIsLoopback,
  providerPickerGroup,
  providerKindTemplateGroups,
  providerPlatformsSupported,
  providerDisplayName,
  providerNeedsApiKey,
  providerShowsApiKeyControls,
  providerDiscoveryFailure,
  providerObservedStatusHints,
  providerStatusLabel,
  providerToolCallSupport,
  providerContextWindowState,
  formatModelAssignmentLabel,
  modelTokenRatesLabel,
  shortModelId,
  policyHasModelAssignments,
  removePoolRow,
  setWorkerPoolEnabled,
  uniqueProviderId,
  usesWorkerPool,
  listedProviders,
  workerModelRef,
} from "./models-editor-model.ts";
import { MODELS_SETTINGS_COPY } from "./models-settings-copy.ts";
import {
  assignableModelCapabilities,
  providerModel,
} from "../../test/provider-fixtures.ts";

const providers: ProviderMeta[] = [
  {
    id: "openai",
    ...providerKindProperties["openai"],
    kind: "openai",
    label: "OpenAI",
    base_url: "https://api.openai.com/v1",
    configured: true,
    credential_present: true,
    credential_source: "stored",
    requires_api_key: true,
    ready_to_assign: true,
    features: { tool_calls: true, thinking: true, prompt_cache: "automatic_prefix" },
    models: [providerModel("gpt-4o"), providerModel("gpt-4o-mini")],
  },
  {
    id: "fireworks",
    ...providerKindProperties["fireworks"],
    kind: "fireworks",
    label: "Fireworks",
    base_url: "https://api.fireworks.ai/inference/v1",
    configured: false,
    credential_present: false,
    credential_source: "none",
    requires_api_key: true,
    ready_to_assign: false,
    features: { tool_calls: true, thinking: true, prompt_cache: "automatic_prefix" },
    models: [providerModel("accounts/fireworks/models/llama-v3p1-70b-instruct")],
  },
];

const providersWithLocal: ProviderMeta[] = [
  ...providers,
  {
    id: "ollama",
    ...providerKindProperties["ollama"],
    kind: "ollama",
    label: "Ollama",
    base_url: "http://localhost:11434/v1",
    configured: true,
    credential_present: false,
    credential_source: "none",
    requires_api_key: false,
    ready_to_assign: true,
    features: { tool_calls: true, thinking: true, prompt_cache: "automatic_prefix" },
    models: [providerModel("llama3.1")],
  },
];

const policy: ModelPolicy = {
  coordinator: { provider_id: "openai", model: "gpt-4o" },
  lite: { provider_id: "openai", model: "gpt-4o-mini" },
  agent_pool: {
    selection: "round_robin",
    models: [
      { provider_id: "openai", model: "gpt-4o" },
      { provider_id: "missing", model: "ghost" },
    ],
  },
};

describe("models-editor-model", () => {
  it("modelTokenRatesLabel formats friendly per-1M pricing when present", () => {
    expect(
      modelTokenRatesLabel(providerModel("x", {
        // Rates are stored per 1K tokens in nano USD (1e-9 USD).
        input_per_1k_nano_usd: 10_000_000,
        output_per_1k_nano_usd: 20_000_000,
      })),
    ).toBe("($10/$20 per 1M)");
    expect(
      modelTokenRatesLabel(providerModel("gpt-4o", {
        input_per_1k_nano_usd: 2_500_000,
        output_per_1k_nano_usd: 10_000_000,
      })),
    ).toBe("($2.50/$10 per 1M)");
    expect(modelTokenRatesLabel(providerModel("local"))).toBeUndefined();
  });

  it("shortModelId shortens path-style model ids", () => {
    expect(shortModelId("accounts/fireworks/models/kimi-k2p7-code")).toBe(
      "kimi-k2p7-code",
    );
  });

  it("assigns only the verified installed MLX model while admission is pending", () => {
    const selected = "gemma4-12b-paintedwolf";
    const local: ProviderMeta = {
      ...providers[0]!,
      id: "nativegen",
      ...providerKindProperties["nativegen"],
      kind: "nativegen",
      label: "Local model",
      configured: false,
      ready_to_assign: false,
      discovery_status: "ok",
      models: [providerModel(selected), providerModel("gemma4-e4b-paintedwolf")],
      local_runtime: {
        state: "insufficient_memory",
        recovery_action: "none",
        memory_kind: "system",
        selection_state: "selected",
        selected_model: selected,
      },
    };
    const available = modelAssignmentOptions(providers);
    expect(available.length).toBeGreaterThan(0);
    for (const state of ["idle", "loading", "insufficient_memory"] as const) {
      const pending = { ...local, local_runtime: { ...local.local_runtime!, state } };
      expect(modelAssignmentOptions([pending, ...providers]).map((model) => model.model))
        .toEqual([selected, ...available.map((model) => model.model)]);
    }
    for (const state of ["ready", "repair_required", "unfamiliar" as LocalRuntimeState] as const) {
      const blocked = { ...local, local_runtime: { ...local.local_runtime!, state } };
      expect(modelAssignmentOptions([blocked, ...providers])).toEqual(available);
    }
    const repair = { ...local, configured: true, local_runtime: { ...local.local_runtime!, state: "repair_required" as const } };
    const options = modelAssignmentOptions([repair]);
    expect(options.map(option => option.model)).toEqual([selected]);
    expect(options[0]?.title).toContain("Repair needed");
    expect(providerIsReady(local)).toBe(false);
    expect(modelAssignmentOptions([{ ...local, discovery_status: "error" }])).toEqual([]);
    expect(modelAssignmentOptions([{
      ...local,
      local_runtime: { ...local.local_runtime!, memory_kind: "gpu" },
    }])).toEqual([]);
  });

  it("modelAssignmentOptions carries title and rates separately", () => {
    const priced: ProviderMeta[] = [
      {
        id: "openai",
        ...providerKindProperties["openai"],
        kind: "openai",
        label: "OpenAI",
        base_url: "https://api.openai.com/v1",
        configured: true,
        credential_present: true,
        credential_source: "stored",
        requires_api_key: true,
        ready_to_assign: true,
        features: {
          tool_calls: true,
          thinking: true,
          prompt_cache: "automatic_prefix",
        },
        models: [
          providerModel("gpt-4o", { input_per_1k_nano_usd: 2_500_000, output_per_1k_nano_usd: 10_000_000 }),
        ],
      },
    ];
    expect(modelAssignmentOptions(priced)).toEqual([
      {
        provider_id: "openai",
        model: "gpt-4o",
        title: "OpenAI — gpt-4o",
        rates: "($2.50/$10 per 1M)",
        disabled: false,
        reason: undefined,
        unverified: false,
      },
    ]);
  });

  it("providerNeedsApiKey when key-based provider has no stored credential", () => {
    expect(
      providerNeedsApiKey({
        id: "fireworks",
        ...providerKindProperties["fireworks"],
        kind: "fireworks",
        configured: true,
        ready_to_assign: true,
        credential_present: false,
        credential_source: "none",
        requires_api_key: true,
        features: { tool_calls: true, thinking: true, prompt_cache: "automatic_prefix" },
        models: [providerModel("m")],
      }),
    ).toBe(true);
    expect(
      providerNeedsApiKey({
        id: "fireworks",
        ...providerKindProperties["fireworks"],
        kind: "fireworks",
        configured: true,
        ready_to_assign: true,
        credential_present: true,
        credential_source: "stored",
        requires_api_key: true,
        features: { tool_calls: true, thinking: true, prompt_cache: "automatic_prefix" },
        models: [providerModel("m")],
      }),
    ).toBe(false);
    expect(
      providerNeedsApiKey({
        id: "ollama",
        ...providerKindProperties["ollama"],
        kind: "ollama",
        configured: true,
        ready_to_assign: true,
        credential_present: false,
        credential_source: "none",
        requires_api_key: false,
        features: { tool_calls: true, thinking: true, prompt_cache: "automatic_prefix" },
        models: [providerModel("m")],
      }),
    ).toBe(false);
  });

  it("keeps credential controls reachable for required, stored or optional keys in every picker group", () => {
    for (const { picker_group } of Object.values(providerKindProperties)) {
      for (const requires_api_key of [false, true]) {
        for (const credential_present of [false, true]) {
          for (const api_key_optional of [undefined, false, true]) {
            const provider = { ...providers[0]!, picker_group, requires_api_key, credential_present, credential_source: credential_present ? "stored" as const : "none" as const };
            const kind = api_key_optional === undefined ? undefined : { api_key_optional };
            expect(providerShowsApiKeyControls(provider, kind)).toBe(
              requires_api_key || credential_present || api_key_optional === true,
            );
          }
        }
      }
    }
  });

  it("providerIsReady gates on host ready_to_assign only", () => {
    expect(providerIsReady(providers[0]!)).toBe(true);
    expect(
      providerIsReady({
        id: "ollama",
        ...providerKindProperties["ollama"],
        kind: "ollama",
        configured: true,
        credential_present: false,
        credential_source: "none",
        requires_api_key: false,
        ready_to_assign: false,
        features: { tool_calls: true, thinking: true, prompt_cache: "automatic_prefix" },
        // Readiness comes from the host projection.
        models: [providerModel("llama3.1")],
      }),
    ).toBe(false);
    expect(
      providerIsReady({
        id: "openai",
        ...providerKindProperties["openai"],
        kind: "openai",
        configured: true,
        credential_present: true,
        credential_source: "stored",
        requires_api_key: true,
        ready_to_assign: true,
        catalog_authoritative: true,
        catalog_status: "ok",
        discovery_status: "empty",
        features: { tool_calls: true, thinking: true, prompt_cache: "automatic_prefix" },
        models: [providerModel("gpt-4.1")],
      }),
    ).toBe(true);
  });

  it("hasReadyProvider requires host ready_to_assign", () => {
    expect(hasReadyProvider(providers)).toBe(true);
    expect(
      hasReadyProvider([
        {
          id: "ollama",
          ...providerKindProperties["ollama"],
          kind: "ollama",
          configured: true,
          credential_present: false,
          credential_source: "none",
          requires_api_key: false,
          ready_to_assign: false,
          features: { tool_calls: true, thinking: true, prompt_cache: "automatic_prefix" },
          models: [],
        },
        {
          id: "openai",
          ...providerKindProperties["openai"],
          kind: "openai",
          configured: false,
          credential_present: false,
          credential_source: "none",
          requires_api_key: true,
          ready_to_assign: false,
          features: { tool_calls: true, thinking: true, prompt_cache: "automatic_prefix" },
          models: [providerModel("gpt-4o")],
        },
      ]),
    ).toBe(false);
  });

  it("modelAssignmentOptions lists only host-provided model ids", () => {
    const hostEligible: ProviderMeta[] = [
      {
        id: "openai",
        ...providerKindProperties["openai"],
        kind: "openai",
        configured: true,
        credential_present: true,
        credential_source: "stored",
        requires_api_key: true,
        ready_to_assign: true,
        features: { tool_calls: true, thinking: true, prompt_cache: "automatic_prefix" },
        models: [providerModel("gpt-4.1"), providerModel("o3")],
      },
    ];
    expect(modelAssignmentOptions(hostEligible).map((o) => o.model)).toEqual([
      "gpt-4.1",
      "o3",
    ]);
  });

  it("feed status hints stay subdued and non-lecture", () => {
    expect(
      providerCatalogStatusHint({
        ...providers[0]!,
        catalog_status: "unavailable",
      }),
    ).toBe("Catalog unavailable");
    expect(
      providerDiscoveryStatusHint({
        ...providers[0]!,
        discovery_status: "empty",
      }),
    ).toBe(MODELS_SETTINGS_COPY.discoveryEmpty);
    // A failed listing is not a subdued chip — it gets a block to itself.
    expect(
      providerDiscoveryStatusHint({
        ...providers[0]!,
        discovery_status: "error",
      }),
    ).toBeNull();
    expect(providerCatalogStatusHint(providers[0]!)).toBeNull();
    expect(providerDiscoveryStatusHint(providers[0]!)).toBeNull();
  });

  it("addPoolRow and removePoolRow adjust agent pool", () => {
    const added = addPoolRow(policy);
    expect(added.agent_pool.models).toHaveLength(3);
    expect(added.agent_pool.models[2]).toEqual({ provider_id: "", model: "" });
    const removed = removePoolRow(added, 1);
    expect(removed.agent_pool.models).toHaveLength(2);
  });

  it("modelAssignmentOptions lists only ready provider models", () => {
    expect(modelAssignmentOptions(providers).map((o) => o.title)).toEqual([
      "OpenAI — gpt-4o",
      "OpenAI — gpt-4o-mini",
    ]);
  });

  it("places every declared kind independently of its instance ID, endpoint and credentials", () => {
    for (const [kind, properties] of Object.entries(providerKindProperties)) {
      for (const base_url of ["http://localhost:4000/v1", "https://remote.example/v1"]) {
        for (const requires_api_key of [false, true]) {
          const instance = { ...providers[0]!, ...properties, kind, id: "instance", base_url, requires_api_key };
          expect(providerPickerGroup(instance)).toBe(properties.picker_group);
        }
      }
    }
    expect(providerPickerGroup({})).toBe("other");
    expect(providerPickerGroup({ picker_group: "future-tier" as ProviderMeta["picker_group"] })).toBe("other");
    expect(providerPickerGroup({ picker_group: "__proto__" as ProviderMeta["picker_group"] })).toBe("other");

    const absentGroupProvider: ProviderMeta = {
      ...providers[0]!,
      id: "absent-group",
      label: "Absent group",
      picker_group: undefined,
      models: [providerModel("m-absent")],
    };
    const unknownGroupProvider: ProviderMeta = {
      ...providers[0]!,
      id: "unknown-group",
      label: "Unknown group",
      picker_group: "future-tier" as ProviderMeta["picker_group"],
      models: [providerModel("m-unknown")],
    };
    const groupedOptions = modelAssignmentOptionGroups([absentGroupProvider, unknownGroupProvider]);
    expect(groupedOptions).toHaveLength(1);
    expect(groupedOptions[0]?.group).toBe("other");
    expect(groupedOptions[0]?.options.map((o) => o.provider_id)).toEqual([
      "absent-group",
      "unknown-group",
    ]);

    const groupedTemplates = providerKindTemplateGroups([
      {
        kind: "absent-kind",
        label: "Absent kind",
        base_url: "",
        requires_api_key: false,
      },
      {
        kind: "future-kind",
        label: "Future kind",
        picker_group: "future-tier" as ProviderKindTemplate["picker_group"],
        base_url: "",
        requires_api_key: false,
      },
    ]);
    expect(groupedTemplates).toHaveLength(1);
    expect(groupedTemplates[0]?.group).toBe("other");
    expect(groupedTemplates[0]?.templates.map((t) => t.kind)).toEqual([
      "absent-kind",
      "future-kind",
    ]);
  });

  it("keeps self-hosted LiteLLM local in model pickers without conflating pricing, inference location, or endpoint trust", () => {
    const remoteLiteLLM: ProviderMeta = {
      id: "litellm-remote",
      ...providerKindProperties["litellm-proxy"],
      kind: "litellm-proxy",
      label: "LiteLLM (gateway)",
      base_url: "https://litellm.example.com/v1",
      configured: true,
      ready_to_assign: true,
      credential_present: true,
      credential_source: "stored",
      requires_api_key: true,
      features: { tool_calls: true, thinking: true, prompt_cache: "automatic_prefix" },
      models: [
        providerModel("gpt-4o", {
          input_per_1k_nano_usd: 2_500_000,
          output_per_1k_nano_usd: 10_000_000,
        }),
        providerModel("qwen3-coder"),
      ],
    };
    expect(providerPickerGroup(remoteLiteLLM)).toBe("local");
    expect(providerShowsApiKeyControls(remoteLiteLLM, providerKindProperties["litellm"])).toBe(true);
    expect(providerEndpointIsLoopback(remoteLiteLLM.base_url)).toBe(false);
    expect(providerEndpointIsLoopback("http://localhost:4000/v1")).toBe(true);
    expect(providerEndpointIsLoopback("http://127.0.0.2:4000/v1")).toBe(true);
    expect(providerEndpointIsLoopback("grpc://127.0.0.2:50051")).toBe(true);
    expect(providerEndpointIsLoopback("https://127.example.org/v1")).toBe(false);
    expect(providerEndpointIsLoopback("grpc://127.example.org:50051")).toBe(false);
    expect(remoteLiteLLM.secret_screen_trusted).toBeUndefined();

    const groups = modelAssignmentOptionGroups([remoteLiteLLM]);
    expect(groups).toEqual([
      {
        group: "local",
        label: "Run locally",
        options: [
          {
            provider_id: "litellm-remote",
            model: "gpt-4o",
            title: "LiteLLM (gateway) — gpt-4o",
            rates: "($2.50/$10 per 1M)",
            disabled: false,
            reason: undefined,
            unverified: false,
          },
          {
            provider_id: "litellm-remote",
            model: "qwen3-coder",
            title: "LiteLLM (gateway) — qwen3-coder",
            rates: undefined,
            disabled: false,
            reason: undefined,
            unverified: false,
          },
        ],
      },
    ]);

    const orphan = modelAssignmentOptionGroupsForPicker([], {
      provider_id: "litellm-proxy",
      model: "claude-sonnet-4-5",
    });
    expect(orphan.map((g) => g.group)).toEqual(["other"]);
  });

  it("modelAssignmentOptionGroups splits options into local, cloud, and custom", () => {
    const withCustom: ProviderMeta[] = [
      ...providersWithLocal,
      {
        id: "openai-compatible",
        ...providerKindProperties["openai-compatible"],
        kind: "openai-compatible",
        label: "OpenAI-compatible",
        base_url: "https://api.together.xyz/v1",
        configured: true,
        ready_to_assign: true,
        credential_present: true,
        credential_source: "stored",
        requires_api_key: true,
        features: { tool_calls: true, thinking: true, prompt_cache: "automatic_prefix" },
        models: [providerModel("meta-llama/Llama-3-70b-chat-hf")],
      },
    ];
    const groups = modelAssignmentOptionGroups(withCustom);
    expect(groups.map((g) => [g.label, g.options.map((o) => o.title)])).toEqual([
      ["Run locally", ["Ollama — llama3.1"]],
      ["Cloud / hosted", ["OpenAI — gpt-4o", "OpenAI — gpt-4o-mini"]],
      [
        "Custom",
        ["OpenAI-compatible — Llama-3-70b-chat-hf"],
      ],
    ]);
  });

  it("providerKindTemplateGroups puts OpenAI-compatible in Custom", () => {
    const kinds = [
      {
        ...providerKindProperties["openai-compatible"],
        kind: "openai-compatible",
        label: "OpenAI-compatible",
        base_url: "http://127.0.0.1:8080/v1",
        requires_api_key: false,
      },
      {
        ...providerKindProperties["openai"],
        kind: "openai",
        label: "OpenAI",
        base_url: "https://api.openai.com/v1",
        requires_api_key: true,
      },
      {
        ...providerKindProperties["fireworks"],
        kind: "fireworks",
        label: "Fireworks",
        base_url: "https://api.fireworks.ai/inference/v1",
        requires_api_key: true,
      },
    ];
    const groups = providerKindTemplateGroups(kinds);
    expect(groups.map((g) => [g.label, g.templates.map((t) => t.kind)])).toEqual([
      ["Cloud / hosted", ["fireworks", "openai"]],
      ["Custom", ["openai-compatible"]],
    ]);
  });

  it("modelAssignmentOptionGroupsForPicker preserves an unavailable assignment without inferring its group", () => {
    const value = { provider_id: "openai", model: "gpt-4o-mini" };
    const groups = modelAssignmentOptionGroupsForPicker([], value);
    expect(groups).toEqual([
      {
        group: "other",
        label: MODELS_SETTINGS_COPY.providerGroupOther,
        options: [
          {
            provider_id: "openai",
            model: "gpt-4o-mini",
            title: formatModelAssignmentLabel(value),
            disabled: true,
            reason: "This assignment is no longer available for this role.",
          },
        ],
      },
    ]);
  });

  it("role filter hides excluded ids but keeps orphan current assignment", () => {
    const gemini: ProviderMeta = {
      id: "gemini",
      ...providerKindProperties["gemini"],
      kind: "gemini",
      configured: true,
      credential_present: true,
      credential_source: "stored",
      requires_api_key: true,
      features: { tool_calls: true, thinking: false, prompt_cache: "none" },
      models: [
        providerModel("gemini-2.0-flash"),
        providerModel("gemini-2.5-flash"),
      ],
      ready_to_assign: true,
    };
    gemini.models[0]!.eligibility.coordinator = { state: "incompatible", selectable: false, code: "role_excluded", reason: "Fixture exclusion" };
    const filtered = modelAssignmentOptions([gemini], {
      slot: "coordinator",
      showAll: false,
    }).map((o) => o.model);
    expect(filtered).toEqual(["gemini-2.5-flash"]);
    const orphanGroups = modelAssignmentOptionGroupsForPicker(
      [gemini],
      { provider_id: "gemini", model: "gemini-2.0-flash" },
      { slot: "coordinator", showAll: false },
    );
    expect(
      orphanGroups.flatMap((g) => g.options.map((o) => o.model)),
    ).toEqual(["gemini-2.0-flash", "gemini-2.5-flash"]);
    const showAll = modelAssignmentOptions([gemini], {
      slot: "coordinator",
      showAll: true,
    }).map((o) => o.model);
    expect(showAll).toEqual(["gemini-2.0-flash", "gemini-2.5-flash"]);
  });

  it("does not infer eligibility from model size or context", () => {
    const provider = { ...providers[0]!, models: [providerModel("tiny-1b", { context_length: 8192 })] };
    expect(modelAssignmentOptions([provider], {slot:"coordinator"})).toEqual([expect.objectContaining({model:"tiny-1b",disabled:false})]);
  });

  it("clearProviderFromModelPolicy unsets slots for the removed provider", () => {
    const cleared = clearProviderFromModelPolicy(policy, "openai");
    expect(cleared.coordinator).toBeUndefined();
    expect(cleared.lite).toBeUndefined();
    // Pool entry for a different provider id is left alone.
    expect(cleared.agent_pool.models).toEqual([
      { provider_id: "missing", model: "ghost" },
    ]);
  });

  it("clearProviderFromModelPolicy keeps unrelated provider assignments", () => {
    const mixed: ModelPolicy = {
      coordinator: { provider_id: "openai", model: "gpt-4o" },
      lite: { provider_id: "fireworks", model: "accounts/fireworks/models/llama-v3p1-70b-instruct" },
      agent_pool: {
        selection: "round_robin",
        models: [
          { provider_id: "openai", model: "gpt-4o" },
          { provider_id: "fireworks", model: "accounts/fireworks/models/llama-v3p1-70b-instruct" },
        ],
      },
    };
    const cleared = clearProviderFromModelPolicy(mixed, "openai");
    expect(cleared.coordinator).toBeUndefined();
    expect(cleared.lite).toEqual({
      provider_id: "fireworks",
      model: "accounts/fireworks/models/llama-v3p1-70b-instruct",
    });
    expect(cleared.agent_pool.models).toEqual([
      {
        provider_id: "fireworks",
        model: "accounts/fireworks/models/llama-v3p1-70b-instruct",
      },
    ]);
  });

  it("listedProviders returns platform-supported host instances", () => {
    expect(listedProviders(providers).map((p) => p.id).sort()).toEqual(
      [...providers.map((p) => p.id)].sort(),
    );
  });

  it("providerDisplayName prefers label, falls back to id", () => {
    expect(providerDisplayName(providers[0]!)).toBe("OpenAI");
    expect(
      providerDisplayName({
        id: "ollama-gpu",
        ...providerKindProperties["ollama"],
        kind: "ollama",
        configured: true,
        ready_to_assign: true,
        credential_present: false,
        credential_source: "none",
        requires_api_key: false,
        features: { tool_calls: true, thinking: true, prompt_cache: "automatic_prefix" },
        models: [],
      }),
    ).toBe("ollama-gpu");
  });

  it("providerKindTemplateGroups splits add-provider kinds into local, cloud, and custom", () => {
    const kinds = [
      {
        ...providerKindProperties["litellm-proxy"],
        kind: "litellm-proxy",
        label: "LiteLLM",
        base_url: "https://litellm.example.com/v1",
        requires_api_key: true,
      },
      {
        ...providerKindProperties["ollama"],
        kind: "ollama",
        label: "Ollama",
        base_url: "http://localhost:11434/v1",
        requires_api_key: false,
      },
      {
        ...providerKindProperties["omlx"],
        kind: "omlx",
        label: "oMLX",
        base_url: "http://localhost:8000/v1",
        requires_api_key: false,
        platforms: ["macos" as const],
      },
      {
        ...providerKindProperties["openai-compatible"],
        kind: "openai-compatible",
        label: "OpenAI-compatible",
        base_url: "http://127.0.0.1:8080/v1",
        requires_api_key: false,
      },
      {
        ...providerKindProperties["fireworks"],
        kind: "fireworks",
        label: "Fireworks",
        base_url: "https://api.fireworks.ai/inference/v1",
        requires_api_key: true,
      },
      {
        ...providerKindProperties["openai"],
        kind: "openai",
        label: "OpenAI",
        base_url: "https://api.openai.com/v1",
        requires_api_key: true,
      },
    ];
    const groups = providerKindTemplateGroups(kinds);
    // oMLX is macos-gated; when Den platform is unknown (Vite tests) it stays
    // visible and groups under Run locally with other localhost keyless kinds.
    expect(groups.map((g) => [g.label, g.templates.map((t) => t.kind)])).toEqual([
      ["Run locally", ["litellm-proxy", "ollama", "omlx"]],
      ["Cloud / hosted", ["fireworks", "openai"]],
      ["Custom", ["openai-compatible"]],
    ]);
  });

  it("providerPlatformsSupported gates macos-only kinds", () => {
    expect(providerPlatformsSupported(undefined, "linux")).toBe(true);
    expect(providerPlatformsSupported([], "linux")).toBe(true);
    expect(providerPlatformsSupported(["macos"], "macos")).toBe(true);
    expect(providerPlatformsSupported(["macos"], "linux")).toBe(false);
    expect(providerPlatformsSupported(["macos"], null)).toBe(true);
  });

  it("groupProvidersByKind groups instances under the canonical kind label", () => {
    const withInstance: ProviderMeta[] = [
      ...providers,
      {
        id: "fireworks-work",
        ...providerKindProperties["fireworks"],
        kind: "fireworks",
        label: "Fireworks (work)",
        base_url: "https://api.fireworks.ai/inference/v1",
        configured: true,
        ready_to_assign: true,
        credential_present: true,
        credential_source: "stored",
        requires_api_key: true,
        features: { tool_calls: true, thinking: true, prompt_cache: "automatic_prefix" },
        models: [providerModel("accounts/fireworks/models/kimi-k2p6")],
      },
    ];
    const kinds = [
      {
        ...providerKindProperties["fireworks"],
        kind: "fireworks",
        label: "Fireworks",
        base_url: "https://api.fireworks.ai/inference/v1",
        requires_api_key: true,
      },
      {
        ...providerKindProperties["openai"],
        kind: "openai",
        label: "OpenAI",
        base_url: "https://api.openai.com/v1",
        requires_api_key: true,
      },
    ];
    const groups = groupProvidersByKind(withInstance, kinds);
    expect(groups.map((g) => [g.kind, g.label])).toEqual([
      ["fireworks", "Fireworks"],
      ["openai", "OpenAI"],
    ]);
    // The canonical id===kind instance sorts ahead of clones within its group.
    const fireworks = groups.find((g) => g.kind === "fireworks");
    expect(fireworks?.providers.map((p) => p.id)).toEqual([
      "fireworks",
      "fireworks-work",
    ]);
  });

  it("uniqueProviderId slugifies and avoids collisions", () => {
    expect(uniqueProviderId("GPU box", new Set())).toBe("gpu-box");
    expect(uniqueProviderId("ollama", new Set(["ollama"]))).toBe("ollama-2");
    expect(
      uniqueProviderId("ollama", new Set(["ollama", "ollama-2"])),
    ).toBe("ollama-3");
  });

  it("nextNumberedProviderLabel counts up from 1, skipping used labels", () => {
    const gemini = (label: string): ProviderMeta => ({
      id: label.toLowerCase().replace(/\s+/g, "-"),
      ...providerKindProperties["google_gemini"],
      kind: "google_gemini",
      label,
      base_url: "https://generativelanguage.googleapis.com/v1beta/openai",
      configured: true,
      ready_to_assign: true,
      credential_present: true,
      credential_source: "stored",
      requires_api_key: true,
      features: { tool_calls: true, thinking: true, prompt_cache: "automatic_prefix" },
      models: [],
    });
    // Only the unnumbered default present → first auto name is "… 1".
    expect(nextNumberedProviderLabel("Google Gemini", [gemini("Google Gemini")])).toBe(
      "Google Gemini 1",
    );
    // "1" already taken → next is "2".
    expect(
      nextNumberedProviderLabel("Google Gemini", [
        gemini("Google Gemini"),
        gemini("Google Gemini 1"),
      ]),
    ).toBe("Google Gemini 2");
    // No instances yet → still starts at 1.
    expect(nextNumberedProviderLabel("Ollama", [])).toBe("Ollama 1");
  });

  it("modelAssignmentOptions lists ready host providers only", () => {
    expect(modelAssignmentOptions(providers).map((o) => o.title)).toEqual([
      "OpenAI — gpt-4o",
      "OpenAI — gpt-4o-mini",
    ]);
  });

  it("policyHasModelAssignments detects saved refs", () => {
    expect(policyHasModelAssignments(policy)).toBe(true);
    expect(
      policyHasModelAssignments({
        ...policy,
        coordinator: { provider_id: "", model: "" },
        lite: { provider_id: "", model: "" },
        agent_pool: { selection: "round_robin", models: [] },
      }),
    ).toBe(false);
  });

  it("worker pool helpers toggle multi-model mode", () => {
    expect(usesWorkerPool(policy)).toBe(true);
    expect(workerModelRef(policy).model).toBe("gpt-4o");

    const single: ModelPolicy = {
      ...policy,
      agent_pool: {
        selection: "round_robin",
        models: [{ provider_id: "openai", model: "gpt-4o-mini" }],
      },
    };
    expect(usesWorkerPool(single)).toBe(false);
    expect(workerModelRef(single).model).toBe("gpt-4o-mini");

    const enabled = setWorkerPoolEnabled(single, true);
    expect(usesWorkerPool(enabled)).toBe(true);
    expect(enabled.agent_pool.selection).toBe("random");
    expect(enabled.agent_pool.models).toEqual([
      { provider_id: "openai", model: "gpt-4o-mini" },
      { provider_id: "", model: "" },
    ]);

    const disabled = setWorkerPoolEnabled(enabled, false);
    expect(usesWorkerPool(disabled)).toBe(false);
    expect(disabled.agent_pool.models).toHaveLength(1);
  });

  it("enabling worker pool from an empty or blank policy enters pool mode with two rows", () => {
    const empty: ModelPolicy = {
      coordinator: { provider_id: "", model: "" },
      lite: { provider_id: "", model: "" },
      agent_pool: { selection: "first", models: [] },
    };
    expect(usesWorkerPool(empty)).toBe(false);

    const enabledFromEmpty = setWorkerPoolEnabled(empty, true);
    expect(usesWorkerPool(enabledFromEmpty)).toBe(true);
    expect(enabledFromEmpty.agent_pool.selection).toBe("random");
    expect(enabledFromEmpty.agent_pool.models).toEqual([
      { provider_id: "", model: "" },
      { provider_id: "", model: "" },
    ]);

    const singleBlank: ModelPolicy = {
      ...empty,
      agent_pool: { selection: "first", models: [{ provider_id: "", model: "" }] },
    };
    const enabledFromBlank = setWorkerPoolEnabled(singleBlank, true);
    expect(usesWorkerPool(enabledFromBlank)).toBe(true);
    expect(enabledFromBlank.agent_pool.models).toHaveLength(2);

    const disabled = setWorkerPoolEnabled(enabledFromEmpty, false);
    expect(usesWorkerPool(disabled)).toBe(false);
    expect(disabled.agent_pool.models).toEqual([{ provider_id: "", model: "" }]);
  });

  it("pool row helpers preserve exact remaining models when removing the middle row and floor at one row", () => {
    const first = { provider_id: "openai", model: "gpt-4o-mini" };
    const middle = { provider_id: "anthropic", model: "claude-sonnet-4" };
    const last = { provider_id: "google", model: "gemini-2.5-pro" };
    const threeRows: ModelPolicy = {
      ...policy,
      agent_pool: {
        selection: "round_robin",
        models: [first, middle, last],
      },
    };
    const fourRows = addPoolRow(threeRows);
    expect(fourRows.agent_pool.models).toEqual([
      first,
      middle,
      last,
      { provider_id: "", model: "" },
    ]);
    expect(usesWorkerPool(fourRows)).toBe(true);

    const withoutMiddle = removePoolRow(threeRows, 1);
    expect(withoutMiddle.agent_pool.models).toEqual([first, last]);
    expect(usesWorkerPool(withoutMiddle)).toBe(true);

    const backToOne = removePoolRow(withoutMiddle, 1);
    expect(backToOne.agent_pool.models).toEqual([first]);
    expect(usesWorkerPool(backToOne)).toBe(false);

    const floored = removePoolRow(backToOne, 0);
    expect(floored.agent_pool.models).toEqual([first]);
  });
});

describe("providerToolCallSupport", () => {
  const base: ProviderMeta = {
    id: "p",
    ...providerKindProperties["p"],
    kind: "p",
    configured: true,
    ready_to_assign: true,
    credential_present: false,
    credential_source: "none",
    requires_api_key: false,
    features: {
      tool_calls: true,
      thinking: true,
      prompt_cache: "automatic_prefix",
    },
    models: [],
  };

  it("keeps tool, vision and thinking evidence independent for the selected model", () => {
    const assignment = { ...policy, coordinator: { provider_id: base.id, model: "m" } };
    for (const [tools, vision, state] of [
      ["supported", "unsupported", "unknown"],
      ["unsupported", "unknown", "supported"],
      ["unknown", "supported", "unsupported"],
    ] as const) {
      const thinking = { state, efforts: ["high"] };
      const model = providerModel("m", {
        thinking,
        capabilities: assignableModelCapabilities({ tools: { state: tools }, vision: { state: vision } }),
      });
      const provider = { ...base, models: [model] };
      expect(providerToolCallSupport(provider)).toBe(tools);
      expect(coordinatorModelVisionSupport([provider], assignment)).toBe(vision);
      expect(thinkingOptions(thinking, false).map((option) => option.value))
        .toEqual(state === "supported" ? ["effort:high"] : []);
    }
  });

  it("reads model-level tool capability evidence", () => {
    expect(
      providerToolCallSupport({ ...base, models: [providerModel("m")] }),
    ).toBe("supported");
    expect(
      providerToolCallSupport({
        ...base,
        models: [
          providerModel("m", {
            capabilities: assignableModelCapabilities({
              tools: { state: "unsupported" },
            }),
          }),
        ],
      }),
    ).toBe("unsupported");
  });

  // Empty discovery results provide no capability evidence.
  it("reports unknown when there is no model list to read", () => {
    expect(
      providerToolCallSupport({
        ...base,
        ready_to_assign: false,
        discovery_status: "error",
        models: [],
      }),
    ).toBe("unknown");
  });

  it("reports unknown when a listed model never said either way", () => {
    expect(
      providerToolCallSupport({
        ...base,
        models: [
          providerModel("silent", {
            capabilities: assignableModelCapabilities({
              tools: { state: "unknown" },
            }),
          }),
        ],
      }),
    ).toBe("unknown");
    // An unknown model prevents a definitive unsupported result.
    expect(
      providerToolCallSupport({
        ...base,
        models: [
          providerModel("no", {
            capabilities: assignableModelCapabilities({
              tools: { state: "unsupported" },
            }),
          }),
          providerModel("silent", {
            capabilities: assignableModelCapabilities({
              tools: { state: "unknown" },
            }),
          }),
        ],
      }),
    ).toBe("unknown");
  });

  it("reports whether listed models declare a context window", () => {
    expect(providerContextWindowState({ ...base, models: [] })).toBe("unknown");
    expect(
      providerContextWindowState({
        ...base,
        models: [providerModel("local-model")],
      }),
    ).toBe("unknown");
    expect(
      providerContextWindowState({
        ...base,
        models: [providerModel("local-model", { context_length: 32768 })],
      }),
    ).toBe("known");
  });
});

describe("providerStatusLabel", () => {
  const configuredNotReady: ProviderMeta = {
    id: "compat",
    ...providerKindProperties["openai-compatible"],
    kind: "openai-compatible",
    base_url: "https://gpu.example.test/v1",
    configured: true,
    ready_to_assign: false,
    credential_present: true,
    credential_source: "stored",
    requires_api_key: true,
    features: {
      tool_calls: true,
      thinking: false,
      prompt_cache: "none",
    },
    models: [],
  };

  it("never claims a connection that was only configured", () => {
    // `configured` means credentials are in place; nothing answered.
    expect(providerStatusLabel(configuredNotReady)).toBe(
      MODELS_SETTINGS_COPY.statusNotChecked,
    );
    expect(providerStatusLabel(configuredNotReady)).not.toBe("Connected");
  });

  it("reports the discovery axis when the host tried and failed", () => {
    expect(
      providerStatusLabel({ ...configuredNotReady, discovery_status: "error" }),
    ).toBe(MODELS_SETTINGS_COPY.statusCannotReach);
    expect(
      providerStatusLabel({ ...configuredNotReady, discovery_status: "empty" }),
    ).toBe(MODELS_SETTINGS_COPY.statusNoModels);
    expect(
      providerStatusLabel({
        ...configuredNotReady,
        discovery_status: "ok",
        models: [providerModel("m")],
      }),
    ).toBe(MODELS_SETTINGS_COPY.statusNoAssignableModel);
  });

  it("keeps readiness and the missing-key ask ahead of the reach question", () => {
    expect(
      providerStatusLabel({
        ...configuredNotReady,
        ready_to_assign: true,
        discovery_status: "error",
      }),
    ).toBe(MODELS_SETTINGS_COPY.statusReady);
    expect(
      providerStatusLabel({ ...configuredNotReady, credential_present: false }),
    ).toBe(MODELS_SETTINGS_COPY.statusNeedsApiKey);
    expect(
      providerStatusLabel({
        ...configuredNotReady,
        configured: false,
        requires_api_key: false,
      }),
    ).toBe(MODELS_SETTINGS_COPY.statusUnavailable);
  });

  it.each([
    ["rate_limited", "Last test rate-limited"],
    ["server_error", "Last test failed: server error"],
    ["unreachable", "Last test unreachable"],
    ["failed", "Last test failed"],
  ] as const)("shows the latest %s outcome after an earlier successful probe", (status, label) => {
    const checkedAt = "2026-09-01T12:05:00Z";
    const provider: ProviderMeta = {
      ...providers[0]!,
      credential_verified_at: "2026-09-01T12:00:00Z",
      last_connection_test: { status, checked_at: checkedAt },
    };
    const timestamp = new Date(checkedAt).toLocaleString(undefined, {
      dateStyle: "medium",
      timeStyle: "short",
    });
    expect(providerObservedStatusHints(provider)).toEqual([`${label} ${timestamp}`]);
    expect(providerIsReady(provider)).toBe(true);
  });

  it("distinguishes assignment readiness from connection test status after restart", () => {
    const openrouterAfterRestart: ProviderMeta = {
      id: "openrouter",
      ...providerKindProperties["openrouter"],
      kind: "openrouter",
      base_url: "https://openrouter.ai/api/v1",
      configured: true,
      ready_to_assign: true,
      credential_present: true,
      credential_source: "stored",
      requires_api_key: true,
      discovery_status: "ok",
      features: { tool_calls: true, thinking: true, prompt_cache: "automatic_prefix" },
      models: [providerModel("anthropic/claude-sonnet-4")],
    };
    expect(providerStatusLabel(openrouterAfterRestart)).toBe(MODELS_SETTINGS_COPY.statusReady);
    expect(providerObservedStatusHints(openrouterAfterRestart)).toEqual([
      MODELS_SETTINGS_COPY.observedConnectionNotTested,
    ]);

    const verified = {
      ...openrouterAfterRestart,
      credential_verified_at: "2026-09-01T12:00:00Z",
      last_connection_test: {
        status: "passed" as const,
        checked_at: "2026-09-01T12:00:00Z",
      },
    };
    expect(providerObservedStatusHints(verified)[0]).toContain("Credentials verified");

    const rejected = {
      ...openrouterAfterRestart,
      last_connection_test: {
        status: "credential_rejected" as const,
        code: "provider_credential_rejected" as const,
        message: "The provider rejected the API key.",
        checked_at: "2026-09-01T12:05:00Z",
      },
    };
    expect(providerIsReady(rejected)).toBe(true);
    expect(providerStatusLabel(rejected)).toBe(MODELS_SETTINGS_COPY.statusKeyRejected);
    expect(providerObservedStatusHints(rejected)[0]).toContain("Last test failed: API key rejected");
    expect(providerObservedStatusHints(rejected)).not.toContain(
      MODELS_SETTINGS_COPY.observedConnectionNotTested,
    );

    const keylessOllama: ProviderMeta = {
      id: "ollama",
      ...providerKindProperties["ollama"],
      kind: "ollama",
      base_url: "http://localhost:11434/v1",
      configured: true,
      ready_to_assign: true,
      credential_present: false,
      credential_source: "none",
      requires_api_key: false,
      discovery_status: "ok",
      features: { tool_calls: true, thinking: false, prompt_cache: "none" },
      models: [providerModel("llama3.1")],
      last_connection_test: {
        status: "passed",
        checked_at: "2026-09-01T12:10:00Z",
      },
    };
    expect(providerObservedStatusHints(keylessOllama)[0]).toContain("Connection verified");
    expect(providerObservedStatusHints(keylessOllama)[0]).not.toContain("Credentials");

    const missingKey = {
      ...openrouterAfterRestart,
      configured: false,
      ready_to_assign: false,
      credential_present: false,
      credential_source: "none" as const,
    };
    expect(providerStatusLabel(missingKey)).toBe(MODELS_SETTINGS_COPY.statusNeedsApiKey);
    expect(providerObservedStatusHints(missingKey)).toEqual([]);
  });
});

describe("providerDiscoveryFailure", () => {
  const failing: ProviderMeta = {
    id: "compat",
    ...providerKindProperties["openai-compatible"],
    kind: "openai-compatible",
    base_url: "https://gpu.example.test/v1",
    configured: true,
    ready_to_assign: false,
    credential_present: true,
    credential_source: "stored",
    requires_api_key: true,
    discovery_status: "error",
    features: {
      tool_calls: true,
      thinking: false,
      prompt_cache: "none",
    },
    models: [],
  };

  it("is null unless the host reported a failed listing", () => {
    expect(
      providerDiscoveryFailure({ ...failing, discovery_status: "ok" }),
    ).toBeNull();
  });

  it("names the endpoint, says what is unknown, and gives a next step", () => {
    const failure = providerDiscoveryFailure(failing);
    expect(failure?.title).toBe(MODELS_SETTINGS_COPY.discoveryFailed);
    expect(failure?.detail).toContain("gpu.example.test");
    expect(failure?.detail).toContain("unknown");
    expect(failure?.nextStep).toBe(
      MODELS_SETTINGS_COPY.discoveryFailedNextStep,
    );
    expect(failure?.nextStep).toContain(MODELS_SETTINGS_COPY.testConnection);
  });

  it("uses the host's observed status axes for the next step", () => {
    expect(
      providerDiscoveryFailure({
        ...failing,
        requires_api_key: true,
        credential_present: false,
        credential_source: "none",
      })?.nextStep,
    ).toBe(MODELS_SETTINGS_COPY.discoveryFailedNextStepKeyMissing);
    expect(
      providerDiscoveryFailure({
        ...failing,
        configured: false,
      })?.nextStep,
    ).toBe(MODELS_SETTINGS_COPY.discoveryFailedNextStepEndpoint);
  });
});

describe("default model patches", () => {
  const ref = { provider_id: "openai", model: "gpt-4o-mini" };
  const summarizer = { provider_id: "ollama", model: "llama3.1" };

  it("defaultModelPatch writes coordinator and pool", () => {
    const patch = defaultModelPatch(ref);
    expect(patch.coordinator).toEqual(ref);
    expect(patch.agent_pool?.models).toEqual([ref]);
    expect(patch.lite).toBeUndefined();
  });

  it("summarizerPatch writes lite", () => {
    expect(summarizerPatch(summarizer)).toEqual({ lite: summarizer });
    expect(summarizerPatch({ provider_id: "", model: "" })).toEqual({ lite: null });
  });

  it("assignmentPatch clears unassigned slots", () => {
    const patch = assignmentPatch({
      coordinator: ref,
      lite: { provider_id: "", model: "" },
      agent_pool: { selection: "first", models: [ref] },
    });
    expect(patch).toEqual({
      coordinator: ref,
      lite: null,
      agent_pool: { selection: "first", models: [ref] },
    });
    expect(assignmentPatch({ agent_pool: { selection: "first", models: [] } }).coordinator).toBeNull();
  });

  it("providerRemovalPatch omits unchanged slots", () => {
    const mixed: ModelPolicy = {
      coordinator: { provider_id: "openai", model: "gpt-4o-mini" },
      lite: { provider_id: "ollama", model: "llama3.1" },
      agent_pool: {
        selection: "round_robin",
        models: [{ provider_id: "openai", model: "gpt-4o-mini" }],
      },
    };
    const patch = providerRemovalPatch(mixed, "openai");
    expect(patch?.coordinator).toBeNull();
    expect(patch?.agent_pool?.models).toEqual([]);
    expect(patch?.lite).toBeUndefined();
  });

  it("clears coordinator and pool when the default is unset", () => {
    const patch = defaultModelPatch({ provider_id: "", model: "" });
    expect(patch.coordinator).toBeNull();
    expect(patch.agent_pool?.models).toEqual([]);
    expect(patch.lite).toBeUndefined();
  });

  it("detects an unset default", () => {
    expect(hasDefaultModel(policy)).toBe(true);
    expect(hasDefaultModel(undefined)).toBe(false);
    expect(
      hasDefaultModel({ ...policy, coordinator: { provider_id: "", model: "" } }),
    ).toBe(false);
  });
});

describe("summarizer model (settings)", () => {
  it("reads the lite slot", () => {
    expect(summarizerOverrideRef(policy)).toEqual(policy.lite);
  });
});

describe("--- inherit / unset slots", () => {
  const emptyPolicy: ModelPolicy = {
    agent_pool: { selection: "first", models: [] },
  };

  it("labels empty refs as ---", () => {
    expect(formatModelAssignmentLabel({ provider_id: "", model: "" })).toBe(
      MODELS_SETTINGS_COPY.unsetModel,
    );
    expect(MODELS_SETTINGS_COPY.unsetModel).toBe("---");
  });

  it("copy describes automatic summarizer selection", () => {
    expect(MODELS_SETTINGS_COPY.summarizerModelHintTail).toContain("local model when available");
    expect(MODELS_SETTINGS_COPY.summarizerModelHintTail).toContain("otherwise your default model");
  });

  it("empty project-style policy has no assignments", () => {
    expect(policyHasModelAssignments(emptyPolicy)).toBe(false);
    expect(hasDefaultModel(emptyPolicy)).toBe(false);
    expect(summarizerOverrideRef(emptyPolicy)).toEqual({
      provider_id: "",
      model: "",
    });
  });

  it("addPoolRow appends an empty row", () => {
    const withDefault: ModelPolicy = {
      coordinator: { provider_id: "openai", model: "gpt-4o" },
      lite: { provider_id: "", model: "" },
      agent_pool: {
        selection: "first",
        models: [{ provider_id: "openai", model: "gpt-4o" }],
      },
    };
    const pooled = addPoolRow(withDefault);
    const models = pooled.agent_pool.models;
    expect(models[models.length - 1]).toEqual({
      provider_id: "",
      model: "",
    });
  });
});
