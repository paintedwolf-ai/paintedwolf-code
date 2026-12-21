import { describe, expect, it, vi } from "vitest";
import { setConfirmDestructivePresenter } from "../interaction/confirm-dialog.ts";
import { navigateFromActivity, navigateSessionFromActivity, ownActivityDraft } from "./activity-navigation.ts";

describe("Activity session handoff", () => {
  it("settles superseded sessions and awaits only the admitted hydration", async () => {
    const discard = vi.fn();
    const draft = ownActivityDraft("current", () => true, discard);
    const hydrate = vi.fn(async () => {});
    const ignored = vi.fn(async () => {});
    const opening = vi.fn();
    try {
      draft.submitting();
      const displaced = navigateSessionFromActivity(ignored);
      navigateFromActivity(opening);
      await displaced;
      expect(ignored).not.toHaveBeenCalled();
      await navigateSessionFromActivity(hydrate, "current");
      expect(hydrate).toHaveBeenCalledOnce();
      expect(discard).not.toHaveBeenCalled();

      let finish!: () => void;
      const hydrated = new Promise<void>(resolve => { finish = resolve; });
      const completed = vi.fn();
      const visit = navigateSessionFromActivity(() => hydrated).then(completed);
      draft.saved(vi.fn());
      expect(discard).toHaveBeenCalledOnce();
      expect(opening).not.toHaveBeenCalled();
      await new Promise<void>(resolve => setImmediate(resolve));
      expect(completed).not.toHaveBeenCalled();
      finish();
      await visit;
      expect(completed).toHaveBeenCalledOnce();
    } finally {
      draft.retire();
    }
  });

  it("fails closed on a lost confirmation and propagates an admitted switch failure", async () => {
    const discard = vi.fn();
    const draft = ownActivityDraft("current", () => true, discard);
    const restore = setConfirmDestructivePresenter(vi.fn()
      .mockRejectedValueOnce(new Error("dialog closed"))
      .mockResolvedValueOnce(true));
    try {
      const open = vi.fn(async () => {});
      await navigateSessionFromActivity(open);
      expect(open).not.toHaveBeenCalled();
      expect(discard).not.toHaveBeenCalled();
      const failure = new Error("hydration failed");
      await expect(navigateSessionFromActivity(() => { throw failure; })).rejects.toBe(failure);
      expect(discard).toHaveBeenCalledOnce();
    } finally {
      restore();
      draft.retire();
    }
  });
});
