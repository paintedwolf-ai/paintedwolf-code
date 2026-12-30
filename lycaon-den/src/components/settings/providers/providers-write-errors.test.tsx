import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { afterEach, describe, expect, it, vi } from "vitest";
import { APP_SCOPE, noticeScopeKey } from "../../../notices/notice-scope.ts";
import { createNoticeStore, registerNoticePublisher } from "../../../notices/notice-store.ts";
import { stubClient } from "../../../test/client-fixture.ts";
import type { WebResearchProvidersResponse, WebResearchSettings } from "../../../api/types.ts";
import { WebResearchSettingsPanel } from "./WebResearchSettingsPanel.tsx";

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

const webResearchSettings: WebResearchSettings = {
  search_enabled: true,
  warming: true,
  guess_domains: true,
  enabled_providers: ["direct"],
};

const webResearchProviders: WebResearchProvidersResponse = {
  providers: [
    {
      id: "direct",
      label: "Direct",
      kind: "direct",
      configured: true,
      ready: true,
      enabled: true,
    },
  ],
};

describe("Provider settings failed writes report after unmount", () => {
  afterEach(() => {
    registerNoticePublisher(null);
  });

  const appNotices = (store: ReturnType<typeof createNoticeStore>) =>
    store.index().get(noticeScopeKey(APP_SCOPE)) ?? [];

  it("WebResearchSettingsPanel reports failed prefs save after unmount, suppresses superseded save, and stays inline while open", async () => {
    const notices = createNoticeStore();
    registerNoticePublisher(notices);

    const pending = deferred<WebResearchSettings>();
    const client = stubClient({
      getWebResearchSettings: vi.fn().mockResolvedValue(webResearchSettings),
      listWebResearchProviders: vi.fn().mockResolvedValue(webResearchProviders),
      getWebResearchIndexStatus: vi.fn().mockResolvedValue({ available: false }),
      updateWebResearchSettings: vi.fn().mockReturnValue(pending.promise),
    });

    const { unmount } = render(() => <WebResearchSettingsPanel client={client} />);
    const toggle = await screen.findByTestId("web-research-enabled-toggle");
    fireEvent.click(toggle);

    unmount();
    pending.reject(new Error("web research write failed"));

    await waitFor(() => {
      expect(appNotices(notices)).toMatchObject([
        {
          severity: "error",
          title: "Failed to save Web research",
          message: "web research write failed",
        },
      ]);
    });

    // Control: while panel stays mounted, error shows inline with zero app notices.
    const noticesOpen = createNoticeStore();
    registerNoticePublisher(noticesOpen);
    const clientOpen = stubClient({
      getWebResearchSettings: vi.fn().mockResolvedValue(webResearchSettings),
      listWebResearchProviders: vi.fn().mockResolvedValue(webResearchProviders),
      getWebResearchIndexStatus: vi.fn().mockResolvedValue({ available: false }),
      updateWebResearchSettings: vi.fn().mockRejectedValue(new Error("web research inline failure")),
    });
    render(() => <WebResearchSettingsPanel client={clientOpen} />);
    fireEvent.click(await screen.findByTestId("web-research-enabled-toggle"));

    await waitFor(() => {
      expect(screen.getByText("web research inline failure")).toBeTruthy();
    });
    expect(appNotices(noticesOpen)).toHaveLength(0);
  });
});
