import { cleanup, render, waitFor } from "@solidjs/testing-library";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { WEBSITE_URL } from "../../shared/brand.ts";
import { APP_SCOPE, noticeScopeKey } from "../notices/notice-scope.ts";
import { createNoticeStore, type NoticeStore } from "../notices/notice-store.ts";
import { invokeCommand, resetDispatcherForTests } from "../shortcuts/dispatcher.ts";

const mocks = vi.hoisted(() => ({
  noticeStore: null as NoticeStore | null,
  openAppLink: vi.fn(),
  healthVersion: "0.9.0" as string | undefined,
  notesText: "Synthetic release notes" as string,
}));

vi.mock("../platform/connection/app-connection.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../platform/connection/app-connection.ts")>()),
  getRegisteredNoticeStore: () => mocks.noticeStore,
}));

vi.mock("../platform/desktop/external-link.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../platform/desktop/external-link.ts")>()),
  openAppLink: (...args: unknown[]) => mocks.openAppLink(...args),
}));

vi.mock("../platform/connection/health.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../platform/connection/health.ts")>()),
  lastSeenHealth: () => (mocks.healthVersion ? { version: mocks.healthVersion } : null),
}));

vi.mock("../whats-new/changelog.ts", () => ({
  notesForVersion: () => mocks.notesText,
}));

import { HelpMenuHost } from "./HelpMenuHost.tsx";

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function appNotices() {
  return mocks.noticeStore?.index().get(noticeScopeKey(APP_SCOPE)) ?? [];
}

beforeEach(() => {
  resetDispatcherForTests();
  mocks.noticeStore = createNoticeStore();
  mocks.openAppLink.mockReset();
  mocks.healthVersion = "0.9.0";
  mocks.notesText = "Synthetic release notes";
});

afterEach(() => {
  cleanup();
  resetDispatcherForTests();
  vi.restoreAllMocks();
});

describe("HelpMenuHost", () => {
  it("declines help.whatsNew when no notes are available and disposes handlers on unmount", () => {
    mocks.notesText = "";
    const view = render(() => <HelpMenuHost />);
    expect(invokeCommand("help.whatsNew")).toBe("declined");
    view.unmount();
    expect(invokeCommand("help.website")).toBe("missing");
    expect(invokeCommand("help.whatsNew")).toBe("missing");
  });

  it("opens the website via the synthetic opener with no error notice after settling", async () => {
    const pending = deferred<boolean>();
    mocks.openAppLink.mockReturnValueOnce(pending.promise);

    render(() => <HelpMenuHost />);
    expect(invokeCommand("help.website")).toBe("ran");
    expect(mocks.openAppLink).toHaveBeenCalledWith(WEBSITE_URL);

    pending.resolve(true);
    await pending.promise;
    await Promise.resolve();
    expect(appNotices()).toEqual([]);
    expect(mocks.noticeStore?.index().size).toBe(0);
  });

  it("reports a rejected website open to APP_SCOPE without leaking an unhandled rejection", async () => {
    for (const tc of [
      {
        label: "native string refusal",
        reason: "desktop opener refused: /private/secret-token",
        rawFragment: "/private/secret-token",
        expectNotice: true,
      },
      {
        label: "Error refusal",
        reason: new Error("desktop opener refused: internal-detail"),
        rawFragment: "internal-detail",
        expectNotice: true,
      },
      {
        label: "policy-suppressed TypeError",
        reason: new TypeError("unexpected null opener"),
        rawFragment: "unexpected null opener",
        expectNotice: false,
      },
    ]) {
      mocks.noticeStore = createNoticeStore();
      mocks.openAppLink.mockReset();
      const pending = deferred<boolean>();
      mocks.openAppLink.mockReturnValueOnce(pending.promise);

      const view = render(() => <HelpMenuHost />);
      expect(invokeCommand("help.website"), tc.label).toBe("ran");
      expect(mocks.openAppLink, tc.label).toHaveBeenCalledWith(WEBSITE_URL);

      pending.reject(tc.reason);
      await pending.promise.catch(() => undefined);

      if (tc.expectNotice) {
        await waitFor(() => expect(appNotices(), tc.label).toHaveLength(1));
        const [notice] = appNotices();
        expect(notice?.scope, tc.label).toEqual(APP_SCOPE);
        expect(mocks.noticeStore.index().size, tc.label).toBe(1);
        expect(notice?.message, tc.label).not.toContain(tc.rawFragment);
        expect(notice?.title ?? "", tc.label).not.toContain(tc.rawFragment);
      } else {
        await Promise.resolve();
        await Promise.resolve();
        expect(appNotices(), tc.label).toEqual([]);
        expect(mocks.noticeStore.index().size, tc.label).toBe(0);
      }
      view.unmount();
    }
  });
});
