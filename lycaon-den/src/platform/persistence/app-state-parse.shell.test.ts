import { describe, expect, it, vi } from "vitest";
import { parseAppState } from "./app-state-parse.ts";
import { cachedToProject } from "../../store/boot-cache-model.ts";
import { createProjectsStore } from "../../store/projects-store.ts";
import { isLoaded } from "../../store/load-state.ts";
import { promotionStatusView } from "../../components/nav/project-promotion.ts";
import { stubClient } from "../../test/client-fixture.ts";
import {
  LIST_PANE_HEIGHT_MIN_PX,
  LIST_PANE_WIDTH_MAX_PX,
  NAV_WIDTH_DEFAULT_PX,
} from "../../../shared/app-state-types.ts";

describe("parseAppState layout", () => {
  it("preserves clamped nav width", () => {
    const state = parseAppState({
      version: 1,
      recents: [],
      layout: { navWidthPx: 320 },
    });
    expect(state.layout?.navWidthPx).toBe(320);
  });

  it("drops invalid nav width", () => {
    const state = parseAppState({
      version: 1,
      recents: [],
      layout: { navWidthPx: "wide" },
    });
    expect(state.layout).toBeUndefined();
  });

  it("clamps out-of-range nav width on load", () => {
    const state = parseAppState({
      version: 1,
      recents: [],
      layout: { navWidthPx: 9999 },
    });
    expect(state.layout?.navWidthPx).toBe(480);
  });

  it("preserves nav collapsed flag", () => {
    const state = parseAppState({
      version: 1,
      recents: [],
      layout: { navCollapsed: true },
    });
    expect(state.layout?.navCollapsed).toBe(true);
  });

  it("preserves the hidden-conversation flag and drops a malformed one", () => {
    expect(
      parseAppState({ version: 1, recents: [], layout: { hiddenSplitPane: "conversation" } })
        .layout?.hiddenSplitPane,
    ).toBe("conversation");
    expect(
      parseAppState({ version: 1, recents: [], layout: { hiddenSplitPane: "yes" } })
        .layout?.hiddenSplitPane,
    ).toBeUndefined();
  });

  it("preserves nav width and collapsed together", () => {
    const state = parseAppState({
      version: 1,
      recents: [],
      layout: { navWidthPx: 320, navCollapsed: true },
    });
    expect(state.layout?.navWidthPx).toBe(320);
    expect(state.layout?.navCollapsed).toBe(true);
  });

  it("defaults missing layout", () => {
    const state = parseAppState({ version: 1, recents: [] });
    expect(state.layout).toBeUndefined();
    expect(NAV_WIDTH_DEFAULT_PX).toBe(280);
  });

  it("preserves cached project summaries", () => {
    const state = parseAppState({
      version: 1,
      recents: [],
      cachedProjects: [
        {
          id: "p1",
          name: "Demo",
          roots: [
            {
              id: "r1",
              path: "/tmp/p",
              label: "p",
              is_primary: true,
              added_at: "2025-01-01T00:00:00Z",
              kind: "attached",
            },
          ],
          outside_root_id: "0e5f1c2a-6b7d-4e8f-9a0b-1c2d3e4f5a6b",
          roots_generation: 0,
          session_count: 1,
          starred: false,
          is_draft: false,
          promotion: null,
          last_opened_at: "2025-01-01T00:00:00Z",
          created_at: "2025-01-01T00:00:00Z",
        },
      ],
    });
    expect(state.cachedProjects?.[0]?.id).toBe("p1");
    expect(state.cachedProjects?.[0]?.name).toBe("Demo");
  });

  it("normalizes non-string cached project names to null so callers can trim safely", () => {
    const baseRoot = {
      id: "r1",
      path: "/tmp/p",
      label: "p",
      is_primary: true,
      added_at: "2025-01-01T00:00:00Z",
      kind: "attached",
    };
    const state = parseAppState({
      version: 1,
      recents: [],
      cachedProjects: [
        {
          id: "p-num",
          name: 42,
          roots: [baseRoot],
          outside_root_id: "0e5f1c2a-6b7d-4e8f-9a0b-1c2d3e4f5a6b",
          roots_generation: 0,
          session_count: 1,
          starred: false,
          is_draft: false,
          promotion: null,
          last_opened_at: "2025-01-01T00:00:00Z",
          created_at: "2025-01-01T00:00:00Z",
        },
        {
          id: "p-obj",
          name: { label: "bad" },
          roots: [baseRoot],
          outside_root_id: "0e5f1c2a-6b7d-4e8f-9a0b-1c2d3e4f5a6b",
          roots_generation: 0,
          session_count: 1,
          starred: false,
          is_draft: false,
          promotion: null,
          last_opened_at: "2025-01-01T00:00:00Z",
          created_at: "2025-01-01T00:00:00Z",
        },
      ],
    });
    expect(state.cachedProjects?.map((p) => [p.id, p.name])).toEqual([
      ["p-num", null],
      ["p-obj", null],
    ]);
    for (const p of state.cachedProjects ?? []) {
      expect(p.name?.trim() ?? "").toBe("");
    }
  });

  it("rejects incomplete cached project summaries", () => {
    const state = parseAppState({
      version: 1,
      recents: [],
      cachedProjects: [
        {
          id: "p1",
          roots: [
            {
              id: "r1",
              path: "/tmp/p",
              label: "p",
              is_primary: true,
              added_at: "2025-01-01T00:00:00Z",
              kind: "attached",
            },
          ],
          outside_root_id: "0e5f1c2a-6b7d-4e8f-9a0b-1c2d3e4f5a6b",
          roots_generation: 0,
          starred: false,
          is_draft: false,
          promotion: null,
          last_opened_at: "2025-01-01T00:00:00Z",
          created_at: "2025-01-01T00:00:00Z",
        },
      ],
    });
    expect(state.cachedProjects).toBeUndefined();
  });

  it("rejects cached roots without their host label", () => {
    const state = parseAppState({
      version: 1,
      recents: [],
      cachedProjects: [
        {
          id: "p1",
          name: "Demo",
          roots: [
            {
              id: "r1",
              path: "/tmp/p",
              is_primary: true,
              added_at: "2025-01-01T00:00:00Z",
              kind: "attached",
            },
          ],
          outside_root_id: "0e5f1c2a-6b7d-4e8f-9a0b-1c2d3e4f5a6b",
          roots_generation: 0,
          session_count: 1,
          starred: false,
          is_draft: false,
          promotion: null,
          last_opened_at: "2025-01-01T00:00:00Z",
          created_at: "2025-01-01T00:00:00Z",
        },
      ],
    });
    expect(state.cachedProjects).toBeUndefined();
  });

  it("preserves a saved project after its last folder is detached", () => {
    const state = parseAppState({
      version: 1,
      recents: [],
      cachedProjects: [
        {
          id: "p1",
          name: "Notes",
          roots: [],
          outside_root_id: "0e5f1c2a-6b7d-4e8f-9a0b-1c2d3e4f5a6b",
          roots_generation: 2,
          session_count: 1,
          starred: false,
          is_draft: false,
          promotion: null,
          last_opened_at: "2025-01-01T00:00:00Z",
          created_at: "2025-01-01T00:00:00Z",
        },
      ],
    });
    expect(state.cachedProjects?.[0]?.roots).toEqual([]);
  });

  it("validates optional cached promotion recovery_code and waiting_for strings across parser, presentation, and failed list refresh", async () => {
    const baseRow = (id: string, promotion: unknown) => ({
      id,
      name: id,
      roots: [
        {
          id: `${id}-r1`,
          path: `/tmp/${id}`,
          label: id,
          kind: "draft",
          is_primary: true,
          added_at: "2025-01-01T00:00:00Z",
        },
      ],
      outside_root_id: "0e5f1c2a-6b7d-4e8f-9a0b-1c2d3e4f5a6b",
      roots_generation: 1,
      session_count: 1,
      starred: false,
      is_draft: true,
      promotion,
      last_opened_at: "2025-01-01T00:00:00Z",
      created_at: "2025-01-01T00:00:00Z",
    });

    const nonCoercible = Object.create(null) as Record<string, unknown>;
    const raw = {
      version: 1,
      recents: [],
      cachedProjects: [
        baseRow("valid-stop", {
          destination_path: "/dest/stop",
          init_git: false,
          phase: "staged",
          recovery_code: "step_failed",
          updated_at: "2025-01-01T00:00:00Z",
        }),
        baseRow("valid-wait", {
          destination_path: "/dest/wait",
          init_git: true,
          phase: "queued",
          waiting_for: "chat",
          updated_at: "2025-01-01T00:00:00Z",
        }),
        baseRow("valid-omitted", {
          destination_path: "/dest/omitted",
          init_git: false,
          phase: "installed",
          updated_at: "2025-01-01T00:00:00Z",
        }),
        baseRow("array-recovery", {
          destination_path: "/dest/arr-r",
          init_git: false,
          phase: "staged",
          recovery_code: ["step_failed"],
          updated_at: "2025-01-01T00:00:00Z",
        }),
        baseRow("array-wait", {
          destination_path: "/dest/arr-w",
          init_git: false,
          phase: "queued",
          waiting_for: ["chat"],
          updated_at: "2025-01-01T00:00:00Z",
        }),
        baseRow("noncoercible-recovery", {
          destination_path: "/dest/obj-r",
          init_git: false,
          phase: "staged",
          recovery_code: nonCoercible,
          updated_at: "2025-01-01T00:00:00Z",
        }),
        baseRow("noncoercible-wait", {
          destination_path: "/dest/obj-w",
          init_git: false,
          phase: "queued",
          waiting_for: nonCoercible,
          updated_at: "2025-01-01T00:00:00Z",
        }),
      ],
    };

    const parsed = parseAppState(raw);
    const byId = new Map((parsed.cachedProjects ?? []).map((p) => [p.id, p]));
    expect(byId.size).toBe(7);

    // Valid controls and omitted optional fields pass through parser and presentation.
    expect(promotionStatusView(cachedToProject(byId.get("valid-stop")!).promotion)).toMatchObject({
      kind: "stopped",
      canCancel: true,
    });
    expect(promotionStatusView(cachedToProject(byId.get("valid-wait")!).promotion)).toMatchObject({
      kind: "waiting",
      canCancel: true,
    });
    expect(promotionStatusView(cachedToProject(byId.get("valid-omitted")!).promotion)).toMatchObject({
      kind: "saving",
    });

    // Array coercion and noncoercible object cases are nulled without throwing or dropping usable projects.
    for (const badId of ["array-recovery", "array-wait", "noncoercible-recovery", "noncoercible-wait"]) {
      expect(byId.get(badId)?.promotion).toBeNull();
      expect(promotionStatusView(cachedToProject(byId.get(badId)!).promotion)).toBeNull();
    }

    // Seeding a store and failing list refresh keeps registry unsettled and prevents stale malformed action eligibility.
    const listProjects = vi.fn(async () => {
      throw new Error("host unreachable");
    });
    const client = stubClient({ listProjects });
    const store = createProjectsStore(() => client, { onProjectEvent: () => () => {} });
    store.seedFromSnapshot(parsed.cachedProjects ?? []);
    await expect(store.refresh(client)).rejects.toThrow("host unreachable");
    expect(isLoaded(store.state.registry)).toBe(false);
    expect(store.byId("array-recovery")?.promotion).toBeNull();
    expect(promotionStatusView(store.byId("array-recovery")?.promotion)).toBeNull();
    expect(promotionStatusView(store.byId("valid-wait")?.promotion)).toMatchObject({
      kind: "waiting",
      canCancel: true,
    });
  });

  it("preserves transcript row height sessions", () => {
    const state = parseAppState({
      version: 1,
      recents: [],
      transcriptRowHeights: [
        {
          projectId: "p1",
          sessionId: "s1",
          touchedAt: 100,
          rows: { "tool-1": { revision: "r1", heights: { collapsed: 240, '["tool-1"]': 420 } } },
        },
      ],
    });
    expect(state.transcriptRowHeights?.[0]?.rows["tool-1"]).toEqual({
      revision: "r1",
      heights: { collapsed: 240, '["tool-1"]': 420 },
    });
  });

  it("preserves composer drafts keyed by session id", () => {
    const state = parseAppState({
      version: 1,
      recents: [],
      composerDrafts: {
        "sess-a": "half typed",
        "sess-b": "",
        "": "ignored",
      },
    });
    expect(state.composerDrafts).toEqual({ "sess-a": "half typed" });
  });

  it("preserves dismissed draft save offers per project", () => {
    const state = parseAppState({
      version: 1,
      recents: [],
      draftPromoteDismissed: ["proj-a", " proj-a ", "", 7, "proj-b"],
    });
    expect(state.draftPromoteDismissed).toEqual(["proj-a", "proj-b"]);
  });

  it("preserves dismissed no-folder banners per project", () => {
    const state = parseAppState({
      version: 1,
      recents: [],
      nofolderDismissed: ["proj-a", " proj-a ", "", 7, "proj-b"],
    });
    expect(state.nofolderDismissed).toEqual(["proj-a", "proj-b"]);
  });

  it("preserves per-surface list pane layout", () => {
    const state = parseAppState({
      version: 1,
      recents: [],
      layout: {
        listPanes: {
          security: {
            widthPx: 400,
            heightPx: 300,
            collapsed: true,
            columnWidths: { severity: 90, location: 170 },
            sortKey: "severity",
            sortDir: "desc",
          },
        },
      },
    });
    const pane = state.layout?.listPanes?.security;
    expect(pane?.widthPx).toBe(400);
    expect(pane?.heightPx).toBe(300);
    expect("collapsed" in (pane ?? {})).toBe(false);
    expect(pane?.columnWidths?.location).toBe(170);
    expect(pane?.sortKey).toBe("severity");
    expect(pane?.sortDir).toBe("desc");
  });

  it("clamps out-of-range pane sizes and drops an invalid sort direction", () => {
    const state = parseAppState({
      version: 1,
      recents: [],
      layout: {
        listPanes: {
          search: { widthPx: 9000, heightPx: 4, sortKey: "title", sortDir: "sideways" },
          "": { widthPx: 400 },
        },
      },
    });
    const pane = state.layout?.listPanes?.search;
    expect(pane?.widthPx).toBe(LIST_PANE_WIDTH_MAX_PX);
    expect(pane?.heightPx).toBe(LIST_PANE_HEIGHT_MIN_PX);
    expect(pane?.sortKey).toBeUndefined();
    expect(pane?.sortDir).toBeUndefined();
    expect(state.layout?.listPanes?.[""]).toBeUndefined();
  });
});
