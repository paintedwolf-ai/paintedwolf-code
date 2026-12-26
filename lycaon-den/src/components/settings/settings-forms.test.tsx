import { fireEvent, render, screen } from "@solidjs/testing-library";
import { flush } from "solid-js";
import type { JSX } from "@solidjs/web";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { LycaonClient } from "../../api/client.ts";
import type { ContentReviewRule, ModelPolicy, ModelPolicyPatch, SettingsLimitsPatch, SettingsLimitsResponse, UpdateReviewSettingsRequest } from "../../api/types.ts";
import { createProjectSettingsStore, createSettingsStore, type ProjectSettingsStore } from "../../store/settings-store.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { ModelsEditor } from "../model/ModelsEditor.tsx";
import { EditReviewSettingsPanel } from "./appearance/EditReviewSettingsPanel.tsx";
import { BudgetsEditor } from "./budgets/BudgetsEditor.tsx";

type Panel = {
  view: (client: LycaonClient, store: ProjectSettingsStore) => JSX.Element;
  /** Makes the choice as a person does; false while the panel does not accept it. */
  choose: (choice: "new" | "original") => boolean;
  held: (host: ReturnType<typeof panelHost>) => unknown;
  values: { new: unknown; original: unknown };
};

const limits: SettingsLimitsResponse = {
  scope: "global", max_iterations: 500, overlay_promote_max_iterations: 150, max_tool_result_bytes: 131072,
  llm_turn_timeout_ms: 1000, coordinator_host_turn_timeout_ms: 1000, coordinator_max_sleep_ms: 1000,
  await_parent_workers_timeout_ms: 1000, spend_soft_stop: true, merged_from: [],
};
const worker = { provider_id: "local", model: "one" };
const policy: ModelPolicy = { coordinator: worker, agent_pool: { selection: "round_robin", models: [worker] } };

function type(testId: string, value: string): boolean {
  const input = screen.getByTestId(testId) as HTMLInputElement;
  if (input.disabled || input.closest("fieldset")?.disabled) return false;
  flush(() => fireEvent.input(input, { target: { value } }));
  return true;
}

const PANELS: Record<string, Panel> = {
  "edit review": {
    view: (client, settingsStore) => <EditReviewSettingsPanel client={client} settingsStore={settingsStore} />,
    choose: (choice) => type("edit-review-path-0", choice),
    held: (host) => host.held.review_paths[0]?.path,
    values: { new: "new", original: "original" },
  },
  budgets: {
    view: (client, settingsStore) => <BudgetsEditor client={client} settingsStore={settingsStore} />,
    choose: (choice) => type("max-iterations", choice === "new" ? "600" : "500"),
    held: (host) => host.held.limits.max_iterations,
    values: { new: 600, original: 500 },
  },
  models: {
    view: (client, settingsStore) => <ModelsEditor client={client} settingsStore={settingsStore} />,
    choose: (choice) => {
      const toggle = screen.getByTestId("project-override-toggle") as HTMLInputElement;
      if (choice === "original" || toggle.disabled) return false;
      flush(() => fireEvent.click(screen.getByTestId("models-worker-pool-toggle")));
      return true;
    },
    held: (host) => host.held.policy.agent_pool.selection,
    values: { new: "random", original: "round_robin" },
  },
};

function panelHost() {
  const held: { review_paths: ContentReviewRule[]; limits: SettingsLimitsResponse; policy: ModelPolicy } = {
    review_paths: [{ path: "original" }],
    limits,
    policy,
  };
  let answer: (() => void) | undefined;
  const hold = <T,>(apply: () => T) => new Promise<T>((resolve) => {
    const result = apply();
    answer = () => { answer = undefined; resolve(result); };
  });
  const review = () => ({ scope: "project" as const, review_paths: held.review_paths, merged_from: [] });
  const client = stubClient({
    getModelPolicySettings: vi.fn(async () => held.policy),
    updateReviewSettings: vi.fn((request: UpdateReviewSettingsRequest) => hold(() => {
      held.review_paths = (request.review_paths ?? held.review_paths)
        .filter((rule) => rule.path.trim() !== "")
        .map((rule) => (rule.tool?.trim() ? { path: rule.path.trim(), tool: rule.tool.trim() } : { path: rule.path.trim() }));
      return review();
    })),
    updateLimitsSettings: vi.fn((patch: SettingsLimitsPatch) => hold(() => {
      held.limits = { ...held.limits, ...patch } as SettingsLimitsResponse;
      return held.limits;
    })),
    updateModelPolicySettings: vi.fn((patch: ModelPolicyPatch) => hold(() => {
      held.policy = {
        ...held.policy,
        ...patch,
        coordinator: patch.coordinator === undefined ? held.policy.coordinator : patch.coordinator ?? undefined,
        lite: patch.lite === undefined ? held.policy.lite : patch.lite ?? undefined,
      } as ModelPolicy;
      return held.policy;
    })),
  });
  const initial = { providers: [], limits, review: review(), modelPolicy: policy };
  const store = createProjectSettingsStore("project-a", createSettingsStore(initial), initial);
  return { held, client, store, answer: async () => { answer?.(); await vi.advanceTimersByTimeAsync(0); flush(); } };
}

const wait = async () => { await vi.advanceTimersByTimeAsync(400); flush(); };

describe("a settings panel", () => {
  beforeEach(() => { vi.useFakeTimers(); });
  afterEach(() => { vi.useRealTimers(); });

  const steps = ["choose", "wait", "put back", "answer", "stay"] as const;
  const cases = Object.keys(PANELS).flatMap((name) => steps.slice(1).map((leaveBefore) => ({ name, leaveBefore })));

  it.each(cases)("saves the last choice made in $name when the page is left before: $leaveBefore", async ({ name, leaveBefore }) => {
    const panel = PANELS[name]!;
    const host = panelHost();
    const page = render(() => panel.view(host.client, host.store));
    await vi.advanceTimersByTimeAsync(0);
    flush();
    let last: "new" | "original" = "original";
    let open = true;
    for (const step of steps) {
      if (step === leaveBefore) { page.unmount(); open = false; }
      if (open && step === "choose" && panel.choose("new")) last = "new";
      if (open && step === "put back" && panel.choose("original")) last = "original";
      if (step === "wait") await wait();
      if (step === "answer") await host.answer();
    }
    for (let i = 0; i < 3; i++) { await wait(); await host.answer(); }
    expect(panel.held(host)).toEqual(panel.values[last]);
  });

  it("keeps a review rule that is still being filled in when an answer arrives", async () => {
    const host = panelHost();
    render(() => PANELS["edit review"]!.view(host.client, host.store));
    flush(() => fireEvent.click(screen.getByTestId("edit-review-add-rule")));
    type("edit-review-path-0", "new");
    await wait();
    await host.answer();
    expect((screen.getByTestId("edit-review-path-1") as HTMLInputElement).value).toBe("");
    type("edit-review-path-1", "second");
    await wait();
    await host.answer();
    expect(host.held.review_paths.map((rule) => rule.path)).toEqual(["new", "second"]);
  });

  it("keeps a worker row without a model when an answer arrives", async () => {
    const host = panelHost();
    render(() => PANELS.models!.view(host.client, host.store));
    await vi.advanceTimersByTimeAsync(0);
    flush();
    PANELS.models!.choose("new");
    await wait();
    await host.answer();
    expect(host.held.policy.agent_pool.models).toEqual([worker]);
    expect(screen.getByTestId("pool-model-1")).toBeTruthy();
    await wait();
    expect(host.client.updateModelPolicySettings).toHaveBeenCalledTimes(1);
  });

  it("follows host updates after saving a review rule with a blank tool", async () => {
    const host = panelHost();
    render(() => PANELS["edit review"]!.view(host.client, host.store));
    flush(() => fireEvent.click(screen.getByTestId("edit-review-add-rule")));
    type("edit-review-path-1", "second");
    await wait();
    await host.answer();
    expect(host.held.review_paths).toEqual([{ path: "original" }, { path: "second" }]);
    flush(() => host.store.actions.setReview({ scope: "project", review_paths: [{ path: "from-host" }], merged_from: [] }));
    expect((screen.getByTestId("edit-review-path-0") as HTMLInputElement).value).toBe("from-host");
  });

  it("follows host updates after unsetting coordinator and single worker slots", async () => {
    const host = panelHost();
    render(() => PANELS.models!.view(host.client, host.store));
    await vi.advanceTimersByTimeAsync(0);
    flush();
    flush(() => fireEvent.click(screen.getByTestId("coordinator-model-picker")));
    flush(() => fireEvent.click(screen.getByTestId("coordinator-model-picker-unset")));
    flush(() => fireEvent.click(screen.getByTestId("worker-model-picker")));
    flush(() => fireEvent.click(screen.getByTestId("worker-model-picker-unset")));
    await wait();
    await host.answer();
    expect(host.held.policy.coordinator).toBeUndefined();
    expect(host.held.policy.agent_pool.models).toEqual([]);
    const nextWorker = { provider_id: "local", model: "two" };
    flush(() => host.store.actions.setModelPolicy({
      coordinator: nextWorker,
      agent_pool: { selection: "round_robin", models: [nextWorker] },
    }));
    expect(screen.getByTestId("coordinator-model-picker").textContent).toContain("two");
    expect(screen.getByTestId("worker-model-picker").textContent).toContain("two");
  });
});
