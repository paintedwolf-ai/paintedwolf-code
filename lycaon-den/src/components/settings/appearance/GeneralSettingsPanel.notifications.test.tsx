import { stubClient } from "../../../test/client-fixture.ts";
import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { GeneralSettingsPanel } from "./GeneralSettingsPanel.tsx";
import {
  recordNotificationDelivery,
  recordNotificationPermission,
  syncNotificationPrefsFromSnapshot,
} from "../../../settings/chat/notification-prefs.ts";
import { syncFirstTimeTipsFromSnapshot } from "../../../settings/system/first-time-tips-prefs.ts";
import { EMPTY_APP_STATE_V1 } from "../../../../shared/app-state-types.ts";
import {
  getAppStateSnapshot,
  resetAppStateSnapshotForTests,
} from "../../../store/app-state-snapshot.ts";
import { resetFileSummariesSetting } from "../../../settings/editor/file-summary-settings.ts";

const { ensurePermission, sendTest } = vi.hoisted(() => ({
  ensurePermission: vi.fn<() => Promise<"granted" | "denied" | "unavailable">>(),
  sendTest: vi.fn<() => Promise<"delivered" | "inhibited" | "skipped">>(),
}));

vi.mock("../../../platform/desktop/notifications.ts", () => ({
  ensureNotificationPermission: ensurePermission,
  sendNotification: sendTest,
}));

vi.mock("../../../store/app-state-snapshot.ts", async (importOriginal) => {
  const actual =
    await importOriginal<typeof import("../../../store/app-state-snapshot.ts")>();
  return {
    ...actual,
    loadSharedAppState: async () => actual.getAppStateSnapshot(),
  };
});

describe("GeneralSettingsPanel notifications tab", () => {
  afterEach(() => {
    cleanup();
    recordNotificationPermission(null);
    recordNotificationDelivery(null);
    ensurePermission.mockReset();
    sendTest.mockReset();
    resetAppStateSnapshotForTests({ ...EMPTY_APP_STATE_V1 });
    syncNotificationPrefsFromSnapshot();
    syncFirstTimeTipsFromSnapshot();
    resetFileSummariesSetting();
  });

  it("renders toggles, test button, and denied-permission message", async () => {
    recordNotificationPermission("denied");
    render(() => (
      <GeneralSettingsPanel
        initialTab="notifications"
        version="0.0.0-test"
      />
    ));

    expect(
      await screen.findByTestId("general-panel-notifications"),
    ).toBeTruthy();
    expect(screen.getByTestId("notifications-enabled")).toBeTruthy();
    expect(screen.getByTestId("notifications-finished")).toBeTruthy();
    expect(screen.getByTestId("notifications-needs-you")).toBeTruthy();
    expect(screen.getByTestId("notifications-needs-approval")).toBeTruthy();
    expect(screen.getByTestId("notifications-send-test")).toBeTruthy();
    const denied = screen.getByTestId("notifications-approval-denied");
    expect(denied.textContent?.toLowerCase()).not.toContain("lycaon");
  });

  it("replaces permission feedback with the latest native outcome", async () => {
    render(() => <GeneralSettingsPanel initialTab="notifications" version="0.0.0-test" />);
    const button = await screen.findByTestId("notifications-send-test");
    await waitFor(() => expect((button as HTMLButtonElement).disabled).toBe(false));
    sendTest.mockResolvedValue("delivered");
    for (const result of ["unavailable", "denied", "granted"] as const) {
      ensurePermission.mockResolvedValueOnce(result);
      fireEvent.click(button);
      await waitFor(() => {
        expect(screen.queryByTestId("notifications-shell-unavailable") != null).toBe(result === "unavailable");
        expect(screen.queryByTestId("notifications-approval-denied") != null).toBe(result === "denied");
      });
    }
    expect(sendTest).toHaveBeenCalledOnce();
  });

  it("explains a test notification the desktop is withholding", async () => {
    render(() => <GeneralSettingsPanel initialTab="notifications" version="0.0.0-test" />);
    const button = await screen.findByTestId("notifications-send-test");
    await waitFor(() => expect((button as HTMLButtonElement).disabled).toBe(false));
    ensurePermission.mockResolvedValue("granted");
    sendTest.mockResolvedValueOnce("inhibited");
    fireEvent.click(button);
    await screen.findByTestId("notifications-inhibited");
    sendTest.mockResolvedValueOnce("delivered");
    fireEvent.click(button);
    await waitFor(() => expect(screen.queryByTestId("notifications-inhibited")).toBeNull());
    ensurePermission.mockResolvedValueOnce("unavailable");
    sendTest.mockResolvedValueOnce("inhibited");
    fireEvent.click(button);
    await waitFor(() => expect(screen.queryByTestId("notifications-shell-unavailable")).not.toBeNull());
    expect(screen.queryByTestId("notifications-inhibited")).toBeNull();
  });

  it("locks the notification kinds under the main switch", async () => {
    render(() => (
      <GeneralSettingsPanel
        initialTab="notifications"
        version="0.0.0-test"
      />
    ));

    const main = (await screen.findByTestId(
      "notifications-enabled",
    )) as HTMLInputElement;
    const group = () =>
      screen.getByTestId("notifications-finished").closest("fieldset");
    await waitFor(() => expect(main.disabled).toBe(false));
    expect(group()?.disabled).toBe(!main.checked);
    fireEvent.click(main);
    await waitFor(() => expect(group()?.disabled).toBe(!main.checked));
    expect(group()?.contains(screen.getByTestId("notifications-needs-approval"))).toBe(
      true,
    );
  });

  it("persists the first-time tips main switch from Display", async () => {
    render(() => (
      <GeneralSettingsPanel
        initialTab="display"
        version="0.0.0-test"
      />
    ));

    const toggle = await screen.findByTestId("display-first-time-tips");
    expect((toggle as HTMLInputElement).checked).toBe(true);
    fireEvent.click(toggle);
    await waitFor(() =>
      expect(getAppStateSnapshot().firstTimeTips?.enabled).toBe(false),
    );
  });

  it("updates the shared File summaries backend switch from Display", async () => {
    const updateFileSummariesSettings = vi.fn().mockResolvedValue({ enabled: false });
    const client = stubClient({
      getFileSummariesSettings: vi.fn().mockResolvedValue({ enabled: true }),
      updateFileSummariesSettings,
    });
    render(() => (
      <GeneralSettingsPanel
        initialTab="display"
        version="0.0.0-test"
        client={client}
      />
    ));

    const toggle = await screen.findByTestId("display-file-summaries");
    await waitFor(() => expect((toggle as HTMLInputElement).disabled).toBe(false));
    fireEvent.click(toggle);
    await waitFor(() =>
      expect(updateFileSummariesSettings).toHaveBeenCalledWith({ enabled: false }),
    );
  });

  it("ignores a late test notification outcome superseded by a newer click", async () => {
    render(() => (
      <GeneralSettingsPanel initialTab="notifications" version="0.0.0-test" />
    ));
    const button = await screen.findByTestId("notifications-send-test");
    await waitFor(() => expect((button as HTMLButtonElement).disabled).toBe(false));

    let resolveFirst!: (outcome: "delivered" | "inhibited" | "skipped") => void;
    ensurePermission.mockResolvedValue("granted");
    sendTest
      .mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            resolveFirst = resolve;
          }),
      )
      .mockResolvedValueOnce("delivered");

    fireEvent.click(button);
    await waitFor(() => expect(sendTest).toHaveBeenCalledTimes(1));
    fireEvent.click(button);
    await waitFor(() => expect(sendTest).toHaveBeenCalledTimes(2));

    resolveFirst("inhibited");
    await Promise.resolve();
    await Promise.resolve();

    expect(screen.queryByTestId("notifications-inhibited")).toBeNull();
  });

  it("ignores a test notification outcome that arrives after the panel was closed and used again", async () => {
    const outcomes: Array<(outcome: "delivered" | "inhibited" | "skipped") => void> = [];
    ensurePermission.mockResolvedValue("granted");
    sendTest.mockImplementation(() => new Promise((resolve) => { outcomes.push(resolve); }));
    const open = async () => {
      const view = render(() => (
        <GeneralSettingsPanel initialTab="notifications" version="0.0.0-test" />
      ));
      const button = await screen.findByTestId("notifications-send-test");
      await waitFor(() => expect((button as HTMLButtonElement).disabled).toBe(false));
      const sent = outcomes.length;
      fireEvent.click(button);
      await waitFor(() => expect(outcomes).toHaveLength(sent + 1));
      return view;
    };
    (await open()).unmount();
    await open();

    outcomes[1]!("inhibited");
    await screen.findByTestId("notifications-inhibited");
    outcomes[0]!("delivered");
    await new Promise((resolve) => setTimeout(resolve, 0));
    flush();
    expect(screen.getByTestId("notifications-inhibited")).toBeTruthy();
  });
});
