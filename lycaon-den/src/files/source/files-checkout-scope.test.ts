import { createEffect, createRoot, flush } from "solid-js";
import { afterEach, describe, expect, it } from "vitest";
import { createWorktreeChoiceScope, resetWorktreeInventoryForTests } from "../../components/git/worktree-inventory.ts";
import { createAppStore } from "../../store/app-state.ts";
import { catalogSession } from "../../test/worktree-catalog.ts";
import { activeProjectWorktreeIds } from "./files-checkout-scope.ts";

describe("picked worktree ids for requests", () => {
  afterEach(() => resetWorktreeInventoryForTests());

  it("publishes each project's picks for the window's chat and notifies only that project's observers", () => {
    const appStore = createAppStore();
    const scope = createWorktreeChoiceScope({ appStore, client: () => null, activeProjectId: () => null, loadRepos: async () => [] });
    const observed: Record<string, Array<readonly string[] | undefined>> = { "proj-a": [], "proj-b": [] };
    const dispose = createRoot((d) => {
      for (const pid of Object.keys(observed)) {
        createEffect(() => activeProjectWorktreeIds(pid), (ids) => { observed[pid]?.push(ids); });
      }
      return d;
    });
    try {
      appStore.actions.setCurrentSession(catalogSession("chat-a", "proj-a"));
      appStore.actions.setGitWorktreeTarget("proj-a", "chat-a", "repo-1", "wt-a1");
      appStore.actions.setGitWorktreeTarget("proj-a", "chat-b", "repo-1", "wt-other-chat");
      appStore.actions.setGitWorktreeTarget("proj-b", "", "repo-2", "wt-b1");
      flush();
      expect(activeProjectWorktreeIds("proj-a")).toEqual(["wt-a1"]);
      // The window's chat belongs to another project, so proj-b reads its picks without a chat.
      expect(activeProjectWorktreeIds("proj-b")).toEqual(["wt-b1"]);
      const bEmissions = observed["proj-b"]?.length;

      appStore.actions.setGitWorktreeTarget("proj-a", "chat-a", "repo-1", null);
      flush();
      expect(observed["proj-a"]?.at(-1)).toBeUndefined();
      expect(observed["proj-b"]?.length).toBe(bEmissions);

      appStore.actions.setCurrentSession(catalogSession("chat-b", "proj-a"));
      flush();
      expect(observed["proj-a"]?.at(-1)).toEqual(["wt-other-chat"]);
    } finally {
      dispose();
      scope.dispose();
    }
  });
});
