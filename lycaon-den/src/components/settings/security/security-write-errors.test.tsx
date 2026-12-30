import { flush } from "solid-js";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { afterEach, describe, expect, it, vi } from "vitest";
import { assertNamedControl } from "../../../test/controls.ts";
import { APP_SCOPE, noticeScopeKey } from "../../../notices/notice-scope.ts";
import { createNoticeStore, registerNoticePublisher } from "../../../notices/notice-store.ts";
import { stubClient } from "../../../test/client-fixture.ts";
import type { HostResourcesResponse, TrustSettingsResponse } from "../../../api/types.ts";
import { createSettingsStore } from "../../../store/settings-store.ts";
import { HostResourcesSettingsPanel } from "./HostResourcesSettingsPanel.tsx";
import { DeviceTrustPanel } from "./DeviceTrustPanel.tsx";
import { ApprovalsPanel } from "./ApprovalsPanel.tsx";

const hostResourcesFixture: HostResourcesResponse = {
  version: 1,
  checked_at: "2026-08-04T12:00:00Z",
  diagnostics: [],
  fingerprint: "initial",
  user_catalog_path: "~/.config/paintedwolf/host-resources.yaml",
  resources: [
    {
      id: "docker",
      family: "containers.local",
      label: "Docker",
      category: "Containers",
      description: "Docker CLI.",
      origin: "built-in",
      status: "available",
      host_support: "supported",
      access: "allow",
      access_setting: "inherit",
      prompt: "omit",
      surfaces: ["process_exec"],
      checked_at: "2026-08-04T12:00:00Z",
      connections: [],
    },
  ],
};

const trustFixture: TrustSettingsResponse = {
  surfaces: [
    {
      id: "git_hooks",
      label: "Git hooks",
      description: "Allow repository git hooks.",
      enabled: false,
      default_enabled: false,
    },
  ],
};

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

describe("Security settings failed writes report after unmount", () => {
  afterEach(() => {
    registerNoticePublisher(null);
  });

  const appNotices = (store: ReturnType<typeof createNoticeStore>) =>
    store.index().get(noticeScopeKey(APP_SCOPE)) ?? [];

  it("HostResourcesSettingsPanel reports failed access save to app notices after unmount and inline only while open", async () => {
    const notices = createNoticeStore();
    registerNoticePublisher(notices);

    const pending = deferred<HostResourcesResponse>();
    const client = stubClient({
      getHostResources: vi.fn().mockResolvedValue(hostResourcesFixture),
      updateHostResource: vi.fn().mockReturnValue(pending.promise),
    });

    const { unmount } = render(() => <HostResourcesSettingsPanel client={client} />);
    fireEvent.click(await screen.findByTestId("resource-row-docker"));
    const select = await screen.findByTestId("resource-access-docker");
    fireEvent.click(select);
    flush();
    fireEvent.click(
      assertNamedControl(document.querySelector('[role="option"][data-value="deny"]')! as HTMLElement, "option"),
    );

    unmount();
    pending.reject(new Error("disk read-only"));

    await waitFor(() => {
      expect(appNotices(notices)).toMatchObject([
        {
          severity: "error",
          title: "Failed to save Host resource access",
          message: "disk read-only",
        },
      ]);
    });

    // Control: while panel stays mounted, error shows inline with no app notice.
    const noticesOpen = createNoticeStore();
    registerNoticePublisher(noticesOpen);
    const clientOpen = stubClient({
      getHostResources: vi.fn().mockResolvedValue(hostResourcesFixture),
      updateHostResource: vi.fn().mockRejectedValue(new Error("still mounted failure")),
    });
    render(() => <HostResourcesSettingsPanel client={clientOpen} />);
    fireEvent.click(await screen.findByTestId("resource-row-docker"));
    fireEvent.click(await screen.findByTestId("resource-access-docker"));
    flush();
    fireEvent.click(
      assertNamedControl(document.querySelector('[role="option"][data-value="deny"]')! as HTMLElement, "option"),
    );

    await waitFor(() => {
      expect(screen.getByTestId("host-resources-error")).toBeTruthy();
    });
    expect(appNotices(noticesOpen)).toHaveLength(0);
  });

  it("DeviceTrustPanel reports failed toggle to app notices after unmount and inline only while open", async () => {
    const notices = createNoticeStore();
    registerNoticePublisher(notices);

    const pending = deferred<TrustSettingsResponse>();
    const client = stubClient({
      getTrustSettings: vi.fn().mockResolvedValue(trustFixture),
      updateTrustSettings: vi.fn().mockReturnValue(pending.promise),
    });

    const { unmount } = render(() => <DeviceTrustPanel client={client} />);
    const checkbox = await screen.findByRole("checkbox");
    fireEvent.click(checkbox);

    unmount();
    pending.reject(new Error("trust write failed"));

    await waitFor(() => {
      expect(appNotices(notices)).toMatchObject([
        {
          severity: "error",
          title: "Failed to save Device trust",
          message: "trust write failed",
        },
      ]);
    });

    // Control: open panel shows inline notice and zero app notices.
    const noticesOpen = createNoticeStore();
    registerNoticePublisher(noticesOpen);
    const clientOpen = stubClient({
      getTrustSettings: vi.fn().mockResolvedValue(trustFixture),
      updateTrustSettings: vi.fn().mockRejectedValue(new Error("trust inline failure")),
    });
    render(() => <DeviceTrustPanel client={clientOpen} />);
    fireEvent.click(await screen.findByRole("checkbox"));
    await waitFor(() => {
      expect(screen.getByTestId("device-trust-error")).toBeTruthy();
    });
    expect(appNotices(noticesOpen)).toHaveLength(0);
  });

  it("ApprovalsPanel reports failed policy save to app notices after unmount", async () => {
    const notices = createNoticeStore();
    registerNoticePublisher(notices);

    const pending = deferred<never>();
    const settingsStore = createSettingsStore();
    settingsStore.actions.setApprovals({
      posture: "ask",
      never_ask: false,
      rules: [],
    });
    const client = stubClient({
      updateApprovalsSettings: vi.fn().mockReturnValue(pending.promise),
    });

    const { unmount } = render(() => (
      <ApprovalsPanel client={client} settingsStore={settingsStore} />
    ));
    const radios = await screen.findAllByRole("radio");
    fireEvent.click(radios[radios.length - 1]);

    unmount();
    pending.reject(new Error("policy write failed"));

    await waitFor(() => {
      expect(appNotices(notices)).toMatchObject([
        {
          severity: "error",
          title: "Failed to save Approvals policy",
          message: "policy write failed",
        },
      ]);
    });
  });
});
