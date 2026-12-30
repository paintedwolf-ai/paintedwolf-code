import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { afterEach, describe, expect, it, vi } from "vitest";
import { APP_SCOPE, noticeScopeKey } from "../../../notices/notice-scope.ts";
import { createNoticeStore, registerNoticePublisher } from "../../../notices/notice-store.ts";
import type { SettingsPricingResponse } from "../../../api/types.ts";
import { stubClient } from "../../../test/client-fixture.ts";
import { createSettingsStore } from "../../../store/settings-store.ts";
import { resetSurfaceQueriesForTests } from "../../../ui/surface-query.ts";
import { PowerSettingsPanel } from "./PowerSettingsPanel.tsx";
import { CostSourcesPanel } from "../budgets/CostSourcesPanel.tsx";

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

const powerFixture = {
  keep_awake_while_working: false,
  supported: true,
  inhibiting: false,
};

const pricingFixture: SettingsPricingResponse = {
  cost_tracking_enabled: true,
  sources: [{ id: "models_dev", enabled: true }],
  available_sources: [
    {
      id: "models_dev",
      label: "models.dev",
      kind: "bundled",
      enabled: true,
      status: "ok",
    },
  ],
};

describe("Remaining settings areas report failed writes after unmount", () => {
  afterEach(() => {
    registerNoticePublisher(null);
    resetSurfaceQueriesForTests();
  });

  const appNotices = (store: ReturnType<typeof createNoticeStore>) =>
    store.index().get(noticeScopeKey(APP_SCOPE)) ?? [];

  it("PowerSettingsPanel reports failed keep-awake save to app notices after unmount and inline only while open", async () => {
    const notices = createNoticeStore();
    registerNoticePublisher(notices);

    const pending = deferred<typeof powerFixture>();
    const client = stubClient({
      getPowerSettings: vi.fn().mockResolvedValue(powerFixture),
      updatePowerSettings: vi.fn().mockReturnValue(pending.promise),
    });

    const { unmount } = render(() => <PowerSettingsPanel client={client} />);
    const checkbox = await screen.findByTestId<HTMLInputElement>("power-keep-awake");
    await waitFor(() => {
      expect(checkbox.disabled).toBe(false);
    });
    fireEvent.click(checkbox);

    unmount();
    pending.reject(new Error("power write failed"));

    await waitFor(() => {
      expect(appNotices(notices)).toMatchObject([
        {
          severity: "error",
          title: "Failed to save Power settings",
          message: "power write failed",
        },
      ]);
    });

    // Control: while panel stays open, error shows inline with zero app notices.
    const noticesOpen = createNoticeStore();
    registerNoticePublisher(noticesOpen);
    const clientOpen = stubClient({
      getPowerSettings: vi.fn().mockResolvedValue(powerFixture),
      updatePowerSettings: vi.fn().mockRejectedValue(new Error("power inline failure")),
    });
    render(() => <PowerSettingsPanel client={clientOpen} />);
    const openCheckbox = await screen.findByTestId<HTMLInputElement>("power-keep-awake");
    await waitFor(() => {
      expect(openCheckbox.disabled).toBe(false);
    });
    fireEvent.click(openCheckbox);

    await waitFor(() => {
      expect(screen.getByText("power inline failure")).toBeTruthy();
    });
    expect(appNotices(noticesOpen)).toHaveLength(0);
  });

  it("CostSourcesPanel reports failed pricing save to app notices after unmount", async () => {
    const notices = createNoticeStore();
    registerNoticePublisher(notices);

    const pending = deferred<SettingsPricingResponse>();
    const settingsStore = createSettingsStore();
    settingsStore.actions.setPricing(pricingFixture);
    const client = stubClient({
      updatePricingSettings: vi.fn().mockReturnValue(pending.promise),
    });

    const { unmount } = render(() => (
      <CostSourcesPanel client={client} settingsStore={settingsStore} />
    ));
    const checkbox = await screen.findByRole("checkbox");
    fireEvent.click(checkbox);

    unmount();
    pending.reject(new Error("pricing write failed"));

    await waitFor(() => {
      expect(appNotices(notices)).toMatchObject([
        {
          severity: "error",
          title: "Failed to save Pricing source",
          message: "pricing write failed",
        },
      ]);
    });
  });
});
