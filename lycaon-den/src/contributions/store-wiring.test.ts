// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { stubClient } from "../test/client-fixture.ts";
import { createConnectionServicesFixture } from "../test/connection-services-fixture.ts";
import type { ContributionFrameResponse } from "../api/types.ts";
import { createNoticeStore } from "../notices/notice-store.ts";
import { bindAppConnection, setLycaonClientForTest } from "../platform/connection/app-connection.ts";
import { bootstrapContributionStore } from "./contribution-bootstrap.ts";
import {
  contributionFrame,
  contributionFrameState,
  ensureContributionFrame,
  initContributionStore,
  resetContributionStoreForTest,
  setContributionRetrySleepForTest,
} from "./contribution-store.ts";

function wiringFrame(): ContributionFrameResponse {
  return {
    frame_revision: "wiring",
    commands: [],
    menus: [],
    keybindings: [],
    binding_defaults: [],
    editor_actions: [],
    configuration: [],
    requirements: [],
    search_sources: [],
    operations: [],
    themes: [],
    notes: [],
  };
}

describe("contribution store wiring", () => {
  beforeEach(() => {
    resetContributionStoreForTest();
    setLycaonClientForTest(null);
  });

  afterEach(() => {
    setLycaonClientForTest(null);
    setContributionRetrySleepForTest((ms) => new Promise((r) => setTimeout(r, ms)));
    resetContributionStoreForTest();
  });

  it("delivers unavailable-frame errors through the production bootstrap seam to a lazily registered notice store", async () => {
    setContributionRetrySleepForTest(() => Promise.resolve());
    // Bootstrap BEFORE binding connection services (same startup order as index.tsx -> App.tsx).
    bootstrapContributionStore();

    const notices = createNoticeStore();
    const binding = bindAppConnection(createConnectionServicesFixture({ notices }));
    try {
      setLycaonClientForTest(
        stubClient({
          getContributions: vi.fn(async () => {
            throw new Error("host unreachable");
          }),
        }),
      );

      await ensureContributionFrame();

      expect(contributionFrameState()).toEqual({ phase: "unavailable", frame: null });
      const published = [...notices.index().values()].flat();
      expect(published.length).toBeGreaterThanOrEqual(1);
    } finally {
      binding.dispose();
    }
  });

  it("hydrates nothing at all without the thunk", async () => {
    await ensureContributionFrame();
    expect(contributionFrame()).toBeNull();
  });

  it("hydrates the frame once the thunk is wired", async () => {
    const frame = wiringFrame();
    const client = stubClient({
      getContributions: async () => frame,
    });
    initContributionStore(() => client);
    await ensureContributionFrame();
    expect(contributionFrame()?.frame_revision).toBe("wiring");
  });
});
