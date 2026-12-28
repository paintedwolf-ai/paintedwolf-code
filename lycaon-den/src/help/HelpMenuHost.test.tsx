import { cleanup, render, waitFor } from "@solidjs/testing-library";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { WEBSITE_URL } from "../../shared/brand.ts";
import { APP_SCOPE } from "../notices/notice-scope.ts";
import { invokeCommand, resetDispatcherForTests } from "../shortcuts/dispatcher.ts";

const mocks = vi.hoisted(() => ({
  reportedErrors: [] as Array<{ scope: unknown; err: unknown }>,
  openAppLink: vi.fn(),
  healthVersion: "0.9.0" as string | undefined,
  notesText: "Synthetic release notes" as string,
}));

vi.mock("../platform/connection/app-connection.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../platform/connection/app-connection.ts")>()),
  getRegisteredNoticeStore: () => ({
    reporterFor: (scope: unknown) => ({
      reportError: (err: unknown) => {
        mocks.reportedErrors.push({ scope, err });
      },
      publish: vi.fn(),
    }),
  }),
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

beforeEach(() => {
  resetDispatcherForTests();
  mocks.reportedErrors = [];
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

  it("opens the website via the synthetic opener with no error notice on success", async () => {
    mocks.openAppLink.mockResolvedValueOnce(true);

    render(() => <HelpMenuHost />);
    expect(invokeCommand("help.website")).toBe("ran");

    await waitFor(() => expect(mocks.openAppLink).toHaveBeenCalledWith(WEBSITE_URL));
    expect(mocks.reportedErrors).toEqual([]);
  });

  it("reports a rejected website open to APP_SCOPE without leaking an unhandled rejection", async () => {
    const openerErr = new Error("desktop opener refused");
    mocks.openAppLink.mockRejectedValueOnce(openerErr);

    render(() => <HelpMenuHost />);
    expect(invokeCommand("help.website")).toBe("ran");

    await waitFor(() => expect(mocks.reportedErrors).toHaveLength(1));
    expect(mocks.openAppLink).toHaveBeenCalledWith(WEBSITE_URL);
    expect(mocks.reportedErrors[0]).toEqual({ scope: APP_SCOPE, err: openerErr });
  });
});
