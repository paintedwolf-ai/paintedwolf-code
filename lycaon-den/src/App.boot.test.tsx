import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { describe, expect, it, vi } from "vitest";
import App from "./App.tsx";
import { connectAppBackend, disconnectAppBackend, getRegisteredNoticeStore } from "./platform/connection/app-connection.ts";

vi.mock("./platform/runtime.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("./platform/runtime.ts")>()),
  isTauriRuntime: () => false,
  usesCustomWindowChrome: () => false,
  tauriDragRegionProps: () => ({}),
  tauriPlatform: () => null,
}));

vi.mock("./platform/windows/window-chrome.ts", () => ({
  tagTauriPlatformClasses: () => undefined,
  setupWindowChrome: async () => undefined,
  windowFocused: () => true,
  setWindowFocused: () => undefined,
  windowGeometryClaimPending: () => false,
  widenWindowBy: async () => "claimed",
  focusAppWindow: async () => undefined,
  revealWindow: async () => undefined,
}));

vi.mock("./platform/connection/app-connection.ts", async (importOriginal) => {
  const actual = await importOriginal<typeof import("./platform/connection/app-connection.ts")>();
  return {
    ...actual,
    connectAppBackend: vi.fn().mockRejectedValue(new Error("offline")),
    disconnectAppBackend: vi.fn(actual.disconnectAppBackend),
  };
});

vi.mock("./settings/system/onboarding-prefs.ts", () => ({
  localModelPromptHandled: () => true, firstRunSetupCompletedPref: () => true,
  onboardingPrefsReady: () => true,
  syncOnboardingPrefsFromSnapshot: () => undefined,
  completeFirstRunSetup: async () => undefined,
}));

describe("App boot", () => {
  it("does not disconnect a replacement binding when an earlier root unmounts", () => {
    const first = render(() => <App />);
    const second = render(() => <App />);
    vi.mocked(disconnectAppBackend).mockClear();
    const notices = getRegisteredNoticeStore();
    expect(notices).not.toBeNull();
    first.unmount();
    expect(disconnectAppBackend).not.toHaveBeenCalled();
    expect(getRegisteredNoticeStore()).toBe(notices);
    second.unmount();
    expect(getRegisteredNoticeStore()).toBeNull();
  });

  it("shows the critical stop screen with a retry action when the initial backend connection fails", async () => {
    let rejectConnect!: (error: Error) => void;
    const connectAttempt = new Promise<never>((_resolve, reject) => {
      rejectConnect = reject;
    });
    vi.mocked(connectAppBackend).mockClear();
    vi.mocked(connectAppBackend).mockReturnValueOnce(connectAttempt);

    const view = render(() => <App />);
    try {
      await waitFor(() => expect(connectAppBackend).toHaveBeenCalledTimes(1));
      rejectConnect(new Error("offline"));
      await connectAttempt.catch(() => undefined);

      expect(await screen.findByTestId("critical-stop")).toBeTruthy();
      const retry = screen.getByTestId("critical-stop-primary");
      expect(retry).toBeTruthy();
      fireEvent.click(retry);
      await waitFor(() => expect(connectAppBackend).toHaveBeenCalledTimes(2));
    } finally {
      view.unmount();
    }
  });
});
