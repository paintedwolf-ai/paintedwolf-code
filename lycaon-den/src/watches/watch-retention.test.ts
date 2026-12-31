import { afterEach, describe, expect, it, vi } from "vitest";
import type {
  AgentWatch,
  KeepWatchRequest,
  StandingWatch,
  UpdateStandingWatchRequest,
  WatchCondition,
  KeepWatchResponse,
} from "../api/types.ts";
import { stubClient } from "../test/client-fixture.ts";
import { draftFromSeed, normalizeDraft } from "./watch-draft.ts";
import {
  buildEditorSeedFromAgentWatch,
  seedFromExistingStandingWatch,
} from "./watch-schedule-preview.ts";
import { saveStandingDraft } from "./watch-submission.ts";
import { keepSessionWatchAction } from "./watches-actions.ts";
import {
  sessionWatchesFor,
  upsertAgentWatchInStore,
} from "./watches-store.ts";

function makeStandingWatch(overrides: Partial<StandingWatch> = {}): StandingWatch {
  return {
    watch_id: "sw-1",
    project_id: "proj-1",
    owner_person_id: "person-1",
    name: "Deploy check",
    prompt: "Check deployment health",
    conditions: [{ kind: "timer", at: "2026-12-28T12:02:00Z" }],
    condition_summary: "Once",
    min_gap_minutes: 15,
    target: { kind: "new_chat" },
    workflow_id: "default",
    model_id: "",
    run_spend_limit_nano_usd: 1_000_000_000,
    allow_unpriced: false,
    daily_run_cap: 10,
    time_zone: "UTC",
    state: "enabled",
    revision: 1,
    created_at: "2026-12-28T12:00:00Z",
    updated_at: "2026-12-28T12:00:00Z",
    ...overrides,
  };
}

function makeOneShotDelayWatch(overrides: Partial<AgentWatch> = {}): AgentWatch {
  return {
    handle: "w-oneshot",
    session_id: "sess-oneshot",
    project_id: "proj-1",
    state: "live",
    repeat: false,
    delivery: "wake",
    revision: 1,
    created_at: "2026-12-28T12:00:50Z",
    expires_at: "2026-12-28T12:05:00Z",
    conditions: [{ kind: "timer", delay_ms: 60_000 }],
    standing_draft: {
      name: "One-shot check",
      prompt: "Check build status",
    },
    ...overrides,
  } as AgentWatch;
}

/**
 * Simulates host Keep persistence: explicit conditions are accepted verbatim;
 * omitted conditions recompute ceilMinute(max(created+delay, now+60s)).
 */
function acceptKeepConditions(
  source: AgentWatch,
  req: KeepWatchRequest,
  hostNowMs: number,
): WatchCondition[] {
  if (req.conditions && req.conditions.length > 0) return req.conditions;
  const createdMs = Date.parse(source.created_at);
  return source.conditions.map((c) => {
    if (c.kind === "timer" && c.delay_ms != null && c.delay_ms > 0) {
      const dueMs = Math.max(createdMs + c.delay_ms, hostNowMs + 60_000);
      const at = new Date(Math.ceil(dueMs / 60_000) * 60_000).toISOString().replace(".000Z", "Z");
      return { kind: "timer", at };
    }
    return c;
  });
}

afterEach(() => {
  vi.restoreAllMocks();
});

describe("watch retention submission and terminal revision authority", () => {
  it("pins reviewed firing instant across a minute boundary when keeping a live one-shot delay", async () => {
    const source = makeOneShotDelayWatch();
    const tReview = Date.parse("2026-12-28T12:00:50Z");
    const tKeep = Date.parse("2026-12-28T12:01:05Z");

    const seed = buildEditorSeedFromAgentWatch(source, undefined, tReview);
    expect(seed.conditions).toEqual([{ kind: "timer", at: "2026-12-28T12:02:00Z" }]);
    expect(seed.convertedRelativeDelay).toBe(true);

    const draft = draftFromSeed(seed);
    draft.prompt = "Check build status after release";
    const normalized = normalizeDraft(draft, [], ["default"], true, tKeep);
    expect("field" in normalized).toBe(false);
    if ("field" in normalized) return;

    let capturedReq: KeepWatchRequest | undefined;
    let persistedConditions: WatchCondition[] = [];
    const client = stubClient({
      keepWatch: vi.fn(async (_sid: string, _handle: string, req: KeepWatchRequest) => {
        capturedReq = req;
        persistedConditions = acceptKeepConditions(source, req, tKeep);
        const receipt: KeepWatchResponse["receipt"] = {
          handle: source.handle,
          state: "terminal",
          terminal_outcome: "kept",
          recorded_at: "2026-12-28T12:01:05Z",
        };
        return {
          standing_watch: makeStandingWatch({
            name: req.name ?? seed.name,
            prompt: req.prompt ?? seed.prompt,
            conditions: persistedConditions,
          }),
          receipt,
        };
      }),
    });

    await saveStandingDraft(client, "proj-1", seed, normalized, false);

    expect(capturedReq?.conditions).toEqual([{ kind: "timer", at: "2026-12-28T12:02:00Z" }]);
    expect(persistedConditions).toEqual([{ kind: "timer", at: "2026-12-28T12:02:00Z" }]);
  });

  it("omits unchanged conditions when editing an existing absolute standing watch", async () => {
    const existing = makeStandingWatch({
      conditions: [{ kind: "timer", at: "2026-12-28T14:30:00Z" }],
      revision: 4,
    });
    const seed = seedFromExistingStandingWatch(existing);
    expect(seed.convertedRelativeDelay).toBeUndefined();

    const draft = draftFromSeed(seed);
    draft.prompt = "Updated prompt only";
    const normalized = normalizeDraft(draft, [], ["default"], true, Date.parse("2026-12-28T12:05:00Z"));
    expect("field" in normalized).toBe(false);
    if ("field" in normalized) return;

    let capturedPatch: UpdateStandingWatchRequest | undefined;
    const updateStandingWatch = vi.fn(
      async (_projectId: string, _watchId: string, patch: UpdateStandingWatchRequest) => {
        capturedPatch = patch;
        return { ...existing, prompt: draft.prompt, revision: 5 };
      },
    );
    const client = stubClient({ updateStandingWatch });

    await saveStandingDraft(client, "proj-1", seed, normalized, false);

    expect(updateStandingWatch).toHaveBeenCalledTimes(1);
    expect(capturedPatch?.conditions).toBeUndefined();
    expect(capturedPatch?.prompt).toBe("Updated prompt only");
    expect(capturedPatch?.revision).toBe(4);
  });

  it("preserves authoritative terminal revision on keep response without fabricating revision + 1", async () => {
    const initial = makeOneShotDelayWatch({
      session_id: "sess-rev-auth",
      handle: "w-rev",
      state: "live",
      revision: 1,
    });
    upsertAgentWatchInStore(initial);

    let resolveKeep!: (res: { standing_watch: StandingWatch; receipt: KeepWatchResponse["receipt"] }) => void;
    const keepPromise = new Promise<{ standing_watch: StandingWatch; receipt: KeepWatchResponse["receipt"] }>((resolve) => {
      resolveKeep = resolve;
    });
    const client = stubClient({
      keepWatch: vi.fn(() => keepPromise),
    });

    const actionPromise = keepSessionWatchAction(client, "sess-rev-auth", "w-rev", { prompt: "Updated" });

    // Authoritative SSE terminal event arrives before HTTP keep response resolves
    // with a revision beyond initial.revision + 1.
    upsertAgentWatchInStore({
      ...initial,
      state: "terminal",
      terminal_outcome: "kept",
      revision: 5,
    });

    const receipt: KeepWatchResponse["receipt"] = {
      handle: "w-rev",
      state: "terminal",
      terminal_outcome: "kept",
      recorded_at: "2026-12-28T12:01:05Z",
    };
    resolveKeep({ standing_watch: makeStandingWatch(), receipt });
    await actionPromise;

    const afterKeep = sessionWatchesFor("sess-rev-auth").byHandle.get("w-rev");
    expect(afterKeep?.state).toBe("terminal");
    expect(afterKeep?.revision).toBe(5);

    // A subsequent authoritative revision 5 update carrying enriched receipt metadata must not be dropped as stale.
    upsertAgentWatchInStore({
      ...afterKeep!,
      revision: 5,
      terminal_outcome: "kept",
      final_receipt: { ...receipt, recorded_at: "2026-12-28T12:01:06Z" },
    });
    expect(sessionWatchesFor("sess-rev-auth").byHandle.get("w-rev")?.final_receipt?.recorded_at).toBe(
      "2026-12-28T12:01:06Z",
    );
  });

  it("advances revision when transitioning a live watch to terminal on keep response", async () => {
    const live = makeOneShotDelayWatch({
      session_id: "sess-live-to-term",
      handle: "w-live",
      state: "live",
      revision: 1,
    });
    upsertAgentWatchInStore(live);

    const client = stubClient({
      keepWatch: vi.fn(async () => ({
        standing_watch: makeStandingWatch(),
        receipt: {
          handle: "w-live",
          state: "terminal" as const,
          terminal_outcome: "kept" as const,
          recorded_at: "2026-12-28T12:01:05Z",
        },
      })),
    });

    await keepSessionWatchAction(client, "sess-live-to-term", "w-live", { prompt: "Updated" });
    const settled = sessionWatchesFor("sess-live-to-term").byHandle.get("w-live");
    expect(settled?.state).toBe("terminal");
    expect(settled?.revision).toBe(2);
  });
});
