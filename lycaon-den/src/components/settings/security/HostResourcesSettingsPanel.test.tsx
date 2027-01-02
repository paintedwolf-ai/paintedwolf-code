import { flush } from "solid-js";
import { stubClient } from "../../../test/client-fixture.ts";
import { assertNamedControl } from "../../../test/controls.ts";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { describe, expect, it, vi } from "vitest";
import type { LycaonClient } from "../../../api/client.ts";
import type { HostResourcesResponse } from "../../../api/types.ts";
import { HostResourcesSettingsPanel } from "./HostResourcesSettingsPanel.tsx";

const confirmAndOpenExternalLink = vi.hoisted(() => vi.fn().mockResolvedValue(true));
vi.mock("../../../platform/desktop/external-link.ts", () => ({ confirmAndOpenExternalLink }));

const initial: HostResourcesResponse = {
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
      description: "Docker CLI with a reachable local daemon socket.",
      docs_url: "https://docs.docker.com/reference/cli/docker/",
      origin: "built-in",
      status: "available",
      host_support: "supported",
      access: "allow",
      access_setting: "inherit",
      prompt: "omit",
      surfaces: ["process_exec"],
      checked_at: "2026-08-04T12:00:00Z",
      connections: [
        { mode: "local_service", transport: "unix_socket", target: "/var/run/docker.sock" },
      ],
    },
    {
      id: "aws-cli",
      family: "cloud",
      label: "AWS CLI",
      category: "Cloud",
      description: "AWS command-line client.",
      origin: "built-in",
      status: "unavailable",
      host_support: "supported",
      access: "deny",
      access_setting: "ask",
      prompt: "avoid",
      reason: "executable_not_found",
      surfaces: ["process_exec"],
      checked_at: "2026-08-04T12:00:00Z",
      connections: [],
    },
  ],
};

function client(refresh = initial, neverAsk = false): LycaonClient {
  return stubClient({
    getApprovalsSettings: vi.fn().mockResolvedValue({ never_ask: neverAsk }),
    getHostResources: vi.fn().mockResolvedValue(initial),
    refreshHostResources: vi.fn().mockResolvedValue(refresh),
    updateHostResource: vi.fn().mockImplementation(async (id: string, body: { access: HostResourcesResponse["resources"][number]["access_setting"] }) => ({
      ...initial,
      resources: initial.resources.map((item) =>
        item.id === id
          ? {
              ...item,
              access: body.access === "inherit" ? "allow" : body.access,
              access_setting: body.access,
            }
          : item,
      ),
    })),
  });
}

describe("HostResourcesSettingsPanel", () => {
  it("groups live host resources and exposes their connection details", async () => {
    render(() => <HostResourcesSettingsPanel client={client()} />);

    expect(await screen.findByText("1 of 2 available")).toBeTruthy();
    expect(screen.getByText("Containers")).toBeTruthy();
    expect(screen.getByText("Cloud")).toBeTruthy();
    expect(screen.getByText("~/.config/paintedwolf/host-resources.yaml")).toBeTruthy();

    fireEvent.click(screen.getByTestId("resource-row-docker"));
    expect(await screen.findByTestId("host-resources-detail")).toBeTruthy();
    expect(screen.getAllByText("Unix socket")).toHaveLength(3);
    expect(screen.getByText("/var/run/docker.sock")).toBeTruthy();
    expect(screen.getByText("docker")).toBeTruthy();
    expect(screen.getByText("containers.local")).toBeTruthy();
    fireEvent.click(screen.getByTestId("open-documentation"));
    expect(confirmAndOpenExternalLink).toHaveBeenCalledWith(
      "https://docs.docker.com/reference/cli/docker/",
    );
  });

  it("shows an ask as it holds while approvals are off", async () => {
    const asking = { ...initial, resources: initial.resources.map((item) => ({ ...item, access: "ask" as const, access_setting: "ask" as const })) };
    const open = async (neverAsk: boolean) => {
      const mock = client(initial, neverAsk);
      vi.mocked(mock.getHostResources).mockResolvedValue(asking);
      const view = render(() => <HostResourcesSettingsPanel client={mock} />);
      fireEvent.click(await screen.findByTestId("resource-row-docker"));
      return { view, select: await screen.findByTestId("resource-access-docker") };
    };
    const asks = await open(false);
    const whileOn = asks.select.textContent;
    asks.view.unmount();
    const off = await open(true);
    await waitFor(() => expect(off.select.textContent).not.toBe(whileOn));
  });

  it("surfaces approval settings load failures instead of showing ask as verified", async () => {
    const asking = { ...initial, resources: initial.resources.map((item) => ({ ...item, access: "ask" as const, access_setting: "ask" as const })) };
    const mock = client(initial, false);
    vi.mocked(mock.getHostResources).mockResolvedValue(asking);
    vi.mocked(mock.getApprovalsSettings).mockRejectedValue(new Error("approvals unavailable"));
    render(() => <HostResourcesSettingsPanel client={mock} />);
    fireEvent.click(await screen.findByTestId("resource-row-docker"));
    const select = await screen.findByTestId("resource-access-docker");
    await waitFor(() => {
      expect(screen.getByText(/approvals unavailable|Approval settings could not be loaded/)).toBeTruthy();
      expect(select.textContent).toContain("approval status unknown");
    });
  });

  it("changes access through the lossless resource policy endpoint", async () => {
    const mock = stubClient({
      getHostResources: vi.fn().mockResolvedValue(initial),
      refreshHostResources: vi.fn().mockResolvedValue(initial),
      updateHostResource: vi.fn().mockImplementation(async (id: string, body: { access: HostResourcesResponse["resources"][number]["access_setting"] }) => ({
        ...initial,
        resources: initial.resources.map((item) =>
          item.id === id
            ? {
                ...item,
                access: "deny" as const,
                access_setting: body.access,
              }
            : item,
        ),
      })),
    });
    render(() => <HostResourcesSettingsPanel client={mock} />);
    await screen.findByText("1 of 2 available");
    fireEvent.click(screen.getByTestId("resource-row-docker"));
    const select = await screen.findByTestId("resource-access-docker");
    fireEvent.click(select);
    flush();
    fireEvent.click(
      assertNamedControl(document.querySelector('[role="option"][data-value="ask"]')! as HTMLElement, "option"),
    );
    await waitFor(() =>
      expect(mock.updateHostResource).toHaveBeenCalledWith("docker", { access: "ask" }),
    );
    await waitFor(() => {
      expect(screen.getByTestId("resource-access-docker").textContent).toContain("Ask before use");
      expect(screen.getByTestId("host-resources-detail").textContent).toContain("Blocked");
    });
  });

  it("shows an exact ask even when broader effective policy blocks the resource", async () => {
    render(() => <HostResourcesSettingsPanel client={client()} />);
    await screen.findByText("1 of 2 available");
    fireEvent.click(screen.getByTestId("resource-row-aws-cli"));

    const select = (await screen.findByTestId(
      "resource-access-aws-cli",
    )) as HTMLButtonElement;
    expect(select.textContent).toContain("Ask before use");
  });

  it("refreshes discovery without remounting the panel", async () => {
    const refreshed: HostResourcesResponse = {
      ...initial,
      checked_at: "2026-08-04T12:01:00Z",
      resources: initial.resources.map((item) => ({
        ...item,
        status: "available" as const,
      })),
    };
    const mock = client(refreshed);
    render(() => <HostResourcesSettingsPanel client={mock} />);

    expect(await screen.findByText("1 of 2 available")).toBeTruthy();
    fireEvent.click(screen.getByTestId("host-resources-refresh"));
    await waitFor(() => expect(screen.getByText("2 of 2 available")).toBeTruthy());
    expect(mock.refreshHostResources).toHaveBeenCalledOnce();
  });
});
