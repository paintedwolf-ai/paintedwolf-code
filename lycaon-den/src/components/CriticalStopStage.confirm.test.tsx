// @vitest-environment jsdom
import { beforeEach, describe, expect, it, vi } from "vitest";
import { findByTestId, fireEvent, render, waitFor } from "@solidjs/testing-library";
import { ConfirmDestructiveHost } from "./ConfirmDestructiveDialog.tsx";
import { createAppStore } from "../store/app-state.ts";
import { APP_SCOPE } from "../notices/notice-scope.ts";
import { createNoticeStore } from "../notices/notice-store.ts";

const mocks = vi.hoisted(() => ({
  connectAppBackend: vi.fn(async (_store?: unknown, _opts?: { reportFailure?: boolean }) => undefined),
  resetCredentialVault: vi.fn(async () => undefined),
  restartAppBackend: vi.fn(async () => undefined),
  quitDesktopForRestart: vi.fn(async () => undefined),
  startFailure: null as string | null,
}));

vi.mock("../platform/connection/app-connection.ts", () => ({
  connectAppBackend: (store?: unknown, opts?: { reportFailure?: boolean }) => mocks.connectAppBackend(store, opts),
  getLycaonClient: () => null,
  incompatibleHost: () => null,
  lastSeenHealth: () => null,
  lastStartFailure: () => mocks.startFailure,
  restartAppBackend: () => mocks.restartAppBackend(),
}));

vi.mock("../platform/connection/backend.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../platform/connection/backend.ts")>()),
  lastSidecarStartFailure: () => mocks.startFailure,
  lastSidecarStartDetail: () => null,
  quitDesktopForRestart: () => mocks.quitDesktopForRestart(),
  resetCredentialVault: () => mocks.resetCredentialVault(),
}));

import { createCriticalStop } from "./CriticalStopStage.tsx";

describe("CriticalStopStage mounted confirmation and notice routing", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mocks.startFailure = null;
    document.querySelector(".den-dialog-backdrop")?.remove();
  });

  it("skips resetCredentialVault on dialog cancel and invokes it once on confirm", async () => {
    mocks.startFailure = "credential_vault_corrupt";
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("disconnected");

    const view = render(() => {
      const stop = createCriticalStop(appStore);
      return (
        <>
          <ConfirmDestructiveHost />
          {stop.view()}
        </>
      );
    });

    fireEvent.click(await findByTestId(view.baseElement, "critical-stop-primary"));
    fireEvent.click(await findByTestId(document.body, "confirm-destructive-cancel"));
    await Promise.resolve();
    expect(mocks.resetCredentialVault).not.toHaveBeenCalled();
    expect(mocks.connectAppBackend).not.toHaveBeenCalled();

    fireEvent.click(await findByTestId(view.baseElement, "critical-stop-primary"));
    fireEvent.click(await findByTestId(document.body, "confirm-destructive-ok"));
    await waitFor(() => expect(mocks.resetCredentialVault).toHaveBeenCalledOnce());
  });

  it("routes offline reconnect through reportFailure without pushing offline TypeError into the notice store", async () => {
    const notices = createNoticeStore();
    mocks.connectAppBackend.mockImplementationOnce(async (_store: unknown, opts?: { reportFailure?: boolean }) => {
      const err = new TypeError("Load failed");
      if (opts?.reportFailure) notices.reporterFor(APP_SCOPE).reportError(err);
      throw err;
    });
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("disconnected");

    const view = render(() => {
      const stop = createCriticalStop(appStore);
      return <>{stop.view()}</>;
    });

    fireEvent.click(await findByTestId(view.baseElement, "critical-stop-primary"));
    await waitFor(() =>
      expect(mocks.connectAppBackend).toHaveBeenCalledWith(appStore, { reportFailure: true }),
    );
    expect([...notices.index().values()].flat()).toHaveLength(0);
  });
});
