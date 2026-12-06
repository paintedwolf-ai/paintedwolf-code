import { afterEach, describe, expect, it, vi } from "vitest";
import { bindContextAction, contextAction } from "./context-actions.ts";
import { seedStockFrame } from "../contributions/stock-frame-test.ts";
import { resetContributionStoreForTest } from "../contributions/contribution-store.ts";
import { APP_SCOPE, noticeScopeKey } from "../notices/notice-scope.ts";
import { createNoticeStore, registerNoticePublisher } from "../notices/notice-store.ts";

afterEach(() => {
  registerNoticePublisher(null);
  resetContributionStoreForTest();
});

describe("context action dispatch", () => {
  it("disables native commands until the host frame exists", () => {
    resetContributionStoreForTest();
    const run = vi.fn();
    const item = contextAction("findInFile", { onSelect: run });
    expect(item.disabled).toBe(true);
    item.onSelect();
    expect(run).not.toHaveBeenCalled();
  });
  it("rechecks native command availability against current shell facts", () => {
    seedStockFrame();
    const run = vi.fn();
    const item = contextAction("inlineEdit", { onSelect: run });
    item.onSelect();
    expect(run).toHaveBeenCalledOnce();
    seedStockFrame({ filesStageActive: false });
    item.onSelect();
    expect(run).toHaveBeenCalledOnce();
  });
  it("does not execute disabled actions even when invoked directly", () => {
    const run = vi.fn();
    contextAction("copyPath", { disabled: true, onSelect: run }).onSelect();
    expect(run).not.toHaveBeenCalled();
  });
  it("binds the supplied target and keeps destructive semantics in the catalog", () => {
    const run = vi.fn();
    const item = contextAction("moveToTrash", { onSelect: () => run("root-a", "file.txt") });
    expect(item.danger).toBe(true);
    item.onSelect();
    expect(run).toHaveBeenCalledWith("root-a", "file.txt");
  });
  it("rechecks current command availability before dispatch", () => {
    let available = true;
    const run = vi.fn();
    const item = bindContextAction({ label: "Contributed action", onSelect: run }, () => available);
    available = false;
    item.onSelect();
    expect(run).not.toHaveBeenCalled();
  });
  it("reports synchronous action failures once", () => {
    const notices = createNoticeStore();
    registerNoticePublisher(notices);
    const error = new Error("The item is unavailable.");
    const item = contextAction("open", {
      onSelect: () => { throw error; },
    });
    item.onSelect();
    const published = notices.index().get(noticeScopeKey(APP_SCOPE)) ?? [];
    expect(published).toHaveLength(1);
    expect(published[0]).toMatchObject({
      severity: "error",
      title: `Could not complete “${item.label}”`,
      message: error.message,
    });
  });
  it("reports async action failures once", async () => {
    const notices = createNoticeStore();
    registerNoticePublisher(notices);
    const error = new Error("The item is unavailable.");
    let rejectAction!: (reason: unknown) => void;
    const pending = new Promise<void>((_, reject) => { rejectAction = reject; });
    const item = contextAction("open", { onSelect: () => pending });
    item.onSelect();
    rejectAction(error);
    await pending.catch(() => undefined);
    const published = notices.index().get(noticeScopeKey(APP_SCOPE)) ?? [];
    expect(published).toHaveLength(1);
    expect(published[0]).toMatchObject({
      severity: "error",
      title: `Could not complete “${item.label}”`,
      message: error.message,
    });
  });
});
