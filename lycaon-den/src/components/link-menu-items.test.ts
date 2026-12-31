import { describe, expect, it, vi } from "vitest";
import { createNoticeStore, registerNoticePublisher } from "../notices/notice-store.ts";
import { linkMenuItems } from "./link-menu-items.ts";
const confirm = vi.hoisted(() => vi.fn(async () => true));
vi.mock("../platform/desktop/external-link.ts", async (original) => ({ ...await original<typeof import("../platform/desktop/external-link.ts")>(), confirmAndOpenExternalLink: confirm }));
describe("web link destinations", () => {
  it("retains the external URL confirmation boundary", () => {
    const items = linkMenuItems("https://example.com/report");
    items[0]?.submenu?.[0]?.onSelect?.();
    expect(confirm).toHaveBeenCalledWith("https://example.com/report");
    expect(items[1]?.testId).toBe("link-menu-copy");
  });
  it("does not promote local paths or arbitrary schemes to browser actions", () => {
    for (const url of ["file:///repo/a.html", "javascript:alert(1)", "/repo/a.html"]) expect(linkMenuItems(url)).toEqual([]);
  });
  it("publishes a notice when Copy link is refused by the clipboard", async () => {
    const store = createNoticeStore();
    registerNoticePublisher(store);
    const writeText = vi.fn(async () => {
      throw new Error("clipboard refused");
    });
    vi.stubGlobal("navigator", { clipboard: { writeText } });
    try {
      const items = linkMenuItems("https://example.com/report");
      items[1]?.onSelect?.();
      await vi.waitFor(() => {
        expect(writeText).toHaveBeenCalledWith("https://example.com/report");
        const notices = [...store.index().values()].flat();
        expect(notices).toHaveLength(1);
        expect(notices[0]?.title).toBe("Copy failed");
        expect(notices[0]?.message).toContain("link");
      });
    } finally {
      registerNoticePublisher(null);
      vi.unstubAllGlobals();
    }
  });
});
