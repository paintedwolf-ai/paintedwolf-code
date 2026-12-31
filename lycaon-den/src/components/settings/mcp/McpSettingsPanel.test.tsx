import { createSignal, flush } from "solid-js";
import { assertNamedControl } from "../../../test/controls.ts";
import { describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { McpSettingsPanel } from "./McpSettingsPanel.tsx";
import type { McpCheckRow, McpProvider } from "../../../api/types.ts";
import { LycaonApiError } from "../../../api/http.ts";
import { MCP_SETTINGS_COPY } from "../../../settings/mcp/mcp-settings-copy.ts";

const confirmAndOpenExternalLink = vi.hoisted(() =>
  vi.fn().mockResolvedValue(true),
);
vi.mock("../../../platform/desktop/external-link.ts", () => ({
  confirmAndOpenExternalLink,
}));

const confirmDestructive = vi.hoisted(() => vi.fn(async () => true));
vi.mock("../../../platform/interaction/confirm-dialog.ts", () => ({ confirmDestructive }));

const servers: McpProvider[] = [
  { id: "opengrep", enabled: false, class: "local", tool_loading: "auto" },
  {
    id: "fetch",
    enabled: true,
    class: "web",
    tool_loading: "auto",
    last_error: "mcp_provider_unreachable",
  },
];

const connectionRows: McpCheckRow[] = [
  { provider_id: "opengrep", status: "healthy" },
  { provider_id: "fetch", status: "error", code: "mcp_provider_unreachable",
    notice: { title: "Provider unreachable", message: "The provider did not answer." } },
];

function mockClient(overrides: Record<string, unknown> = {}) {
  return {
    listMcpProviders: vi.fn().mockResolvedValue(servers),
    listMcpRecipes: vi.fn().mockResolvedValue({ recipes: [] }),
    createMcpProvider: vi.fn(),
    updateMcpProvider: vi.fn(),
    deleteMcpProvider: vi.fn(),
    listMcpProviderTools: vi.fn().mockResolvedValue([]),
    refreshMcpProvider: vi.fn(),
    startMcpOAuth: vi.fn(),
    cancelMcpOAuth: vi.fn().mockResolvedValue(undefined),
    completeMcpOAuth: vi.fn(),
    revokeMcpOAuth: vi.fn(),
    checkMcpProviders: vi.fn(),
    ...overrides,
  };
}

/** Lets every answer that is already on its way reach the panel. */
async function settled() {
  await new Promise((resolve) => setTimeout(resolve, 0));
  flush();
}

async function openCustomAdd(kind: "local" | "web" = "local") {
  fireEvent.click(screen.getByTestId("mcp-add-provider"));
  flush();
  await waitFor(() => {
    expect(
      screen.getByTestId(
        kind === "web" ? "mcp-recipe-custom-web" : "mcp-recipe-custom-local",
      ),
    ).toBeTruthy();
  });
  fireEvent.click(
    screen.getByTestId(
      kind === "web" ? "mcp-recipe-custom-web" : "mcp-recipe-custom-local",
    ),
  );
  flush();
  await waitFor(() => {
    expect(screen.getByTestId("mcp-editor-id")).toBeTruthy();
  });
}

describe("McpSettingsPanel", () => {
  it("always shows class threat ledes and access explainer", async () => {
    const client = mockClient({ listMcpProviders: vi.fn().mockResolvedValue([]) });

    const { getByTestId } = render(() => (
      <McpSettingsPanel client={client as never} />
    ));

    await waitFor(() => {
      expect(getByTestId("mcp-threat-local")).toBeTruthy();
    });
    expect(getByTestId("mcp-threat-web")).toBeTruthy();
    expect(getByTestId("mcp-threat-banner")).toBeTruthy();
    expect(getByTestId("mcp-access-explainer")).toBeTruthy();
    expect(getByTestId("mcp-path-hints")).toBeTruthy();
  });

  it("shows empty list copy when no servers", async () => {
    const client = mockClient({ listMcpProviders: vi.fn().mockResolvedValue([]) });

    const { getByTestId } = render(() => (
      <McpSettingsPanel client={client as never} />
    ));

    await waitFor(() => {
      expect(getByTestId("mcp-empty-providers")).toBeTruthy();
    });
  });

  it("test connection renders ok and error rows", async () => {
    const client = mockClient({
      checkMcpProviders: vi.fn().mockResolvedValue(connectionRows),
    });

    const { getByTestId } = render(() => (
      <McpSettingsPanel client={client as never} />
    ));

    await waitFor(() => {
      expect(getByTestId("mcp-provider-opengrep")).toBeTruthy();
    });

    fireEvent.click(getByTestId("mcp-test-connection"));
    flush();

    await waitFor(() => {
      expect(client.checkMcpProviders).toHaveBeenCalledTimes(1);
      expect(getByTestId("mcp-connection-results")).toBeTruthy();
    });

    const okRow = getByTestId("mcp-connection-row-opengrep");
    expect(okRow.querySelector(".den-settings-provider-status")?.getAttribute("data-status")).toBe("ok");
    const errRow = getByTestId("mcp-connection-row-fetch");
    expect(errRow.querySelector(".den-settings-provider-status")?.getAttribute("data-status")).toBe("error");
    expect(errRow.textContent).toContain("did not answer");
  });

  it("enable toggle calls updateMcpProvider", async () => {
    const client = mockClient({
      updateMcpProvider: vi
        .fn()
        .mockResolvedValue({
          id: "opengrep",
          enabled: true,
        }),
    });

    const { getByTestId } = render(() => (
      <McpSettingsPanel client={client as never} />
    ));

    await waitFor(() => {
      expect(getByTestId("mcp-provider-opengrep")).toBeTruthy();
    });
    fireEvent.click(getByTestId("mcp-provider-opengrep"));
    flush();

    await waitFor(() => {
      expect(getByTestId("mcp-enable-opengrep")).toBeTruthy();
    });

    fireEvent.click(getByTestId("mcp-enable-opengrep"));
    flush();

    await waitFor(() => {
      expect(client.updateMcpProvider).toHaveBeenCalledWith(
        "opengrep",
        { enabled: true },
        undefined,
      );
    });
  });

  it("always-load toggle updates the provider loading mode", async () => {
    const client = mockClient({
      updateMcpProvider: vi.fn().mockResolvedValue({
        id: "opengrep",
        enabled: false,
        class: "local",
        tool_loading: "always",
      }),
    });
    const { getByTestId } = render(() => (
      <McpSettingsPanel client={client as never} />
    ));
    await waitFor(() => expect(getByTestId("mcp-provider-opengrep")).toBeTruthy());
    fireEvent.click(getByTestId("mcp-provider-opengrep"));
    flush();
    await waitFor(() => expect(getByTestId("mcp-always-load-opengrep")).toBeTruthy());
    fireEvent.click(getByTestId("mcp-always-load-opengrep"));
    flush();
    await waitFor(() => {
      expect(client.updateMcpProvider).toHaveBeenCalledWith(
        "opengrep",
        { tool_loading: "always" },
        undefined,
      );
    });
  });

  it("navigates into server detail and back in the same card", async () => {
    const client = mockClient();
    const { getByTestId, queryByTestId } = render(() => (
      <McpSettingsPanel client={client as never} />
    ));

    await waitFor(() => {
      expect(getByTestId("mcp-provider-list")).toBeTruthy();
    });
    expect(queryByTestId("mcp-provider-detail-opengrep")).toBeNull();

    fireEvent.click(getByTestId("mcp-provider-opengrep"));
    flush();
    await waitFor(() => {
      expect(getByTestId("mcp-provider-detail-opengrep")).toBeTruthy();
      expect(getByTestId("mcp-back")).toBeTruthy();
      expect(queryByTestId("mcp-provider-list")).toBeNull();
    });

    fireEvent.click(getByTestId("mcp-back"));
    flush();
    await waitFor(() => {
      expect(queryByTestId("mcp-provider-detail-opengrep")).toBeNull();
      expect(getByTestId("mcp-provider-list")).toBeTruthy();
    });
  });

  it("renders rejected rows separately", async () => {
    const client = mockClient({
      listMcpProviders: vi.fn().mockResolvedValue([
        ...servers,
        {
          id: "evil",
          enabled: false,
          class: "local",
          status: "rejected",
          last_error: "project_stdio_forbidden",
          connection_source: "project",
          notice: {
            title: "This project cannot run a local MCP program",
            message:
              "A project overlay may not start a stdio MCP provider. Local programs are a device setting.",
            suggested_action:
              "Add the provider under Settings → MCP providers.",
          },
        },
      ]),
    });

    const { getByTestId } = render(() => (
      <McpSettingsPanel client={client as never} />
    ));

    await waitFor(() => {
      expect(getByTestId("mcp-provider-group-local")).toBeTruthy();
      expect(getByTestId("mcp-rejected-row")).toBeTruthy();
    });
    fireEvent.click(getByTestId("mcp-rejected-row"));
    flush();
    await waitFor(() => {
      expect(getByTestId("mcp-rejected-notice").textContent).toContain(
        "cannot run a local MCP program",
      );
    });
  });

  it("add provider dialog posts create disabled by default", async () => {
    const client = mockClient({
      createMcpProvider: vi.fn().mockResolvedValue({
        id: "local-http",
        enabled: false,
        transport: "http",
      }),
    });

    const { getByTestId } = render(() => (
      <McpSettingsPanel client={client as never} />
    ));

    await waitFor(() => {
      expect(getByTestId("mcp-add-provider")).toBeTruthy();
    });
    await openCustomAdd();

    fireEvent.input(screen.getByTestId("mcp-editor-id"), {
      target: { value: "local-http" },
    });
    flush();
    fireEvent.input(screen.getByTestId("mcp-editor-url"), {
      target: { value: "127.0.0.1:8765/mcp" },
    });
    flush();
    expect(screen.getByTestId("mcp-editor-url").getAttribute("placeholder")).toBe(
      MCP_SETTINGS_COPY.urlPlaceholder,
    );
    expect(
      screen.getByTestId("mcp-editor-url").closest(".den-field")?.querySelector(".den-field-hint")?.textContent,
    ).toContain(
      "http://127.0.0.1:8765/mcp",
    );
    expect(screen.queryByTestId("mcp-editor-allow-remote")).toBeNull();
    fireEvent.click(screen.getByTestId("mcp-editor-save"));
    flush();

    await waitFor(() => {
      expect(client.createMcpProvider).toHaveBeenCalledWith(
        {
          source: "custom",
          id: "local-http",
          enabled: false,
          url: "http://127.0.0.1:8765/mcp",
        },
        undefined,
      );
    });
  });

  it("refuses remote HTTP on the URL field without posting", async () => {
    const client = mockClient({
      createMcpProvider: vi.fn().mockResolvedValue({ id: "x", enabled: false }),
    });

    render(() => <McpSettingsPanel client={client as never} />);
    await waitFor(() => {
      expect(screen.getByTestId("mcp-add-provider")).toBeTruthy();
    });
    await openCustomAdd("web");
    fireEvent.input(screen.getByTestId("mcp-editor-id"), {
      target: { value: "coropa" },
    });
    flush();
    fireEvent.input(screen.getByTestId("mcp-editor-url"), {
      target: { value: "http://172.17.0.2:8080/mcp" },
    });
    flush();
    expect(
      screen.getByTestId("mcp-editor-url").closest(".den-field")?.querySelector(".den-field-error"),
    ).toBeTruthy();
    fireEvent.click(screen.getByTestId("mcp-editor-save"));
    flush();
    expect(client.createMcpProvider).not.toHaveBeenCalled();
  });

  it("add provider dialog renders host notice copy on refusal", async () => {
    const client = mockClient({
      createMcpProvider: vi.fn().mockRejectedValue(
        new LycaonApiError(
          "A provider with this id is already in the catalog.",
          409,
          "duplicate_id",
          {
            title: "That provider id is already in use",
            suggestedAction: "Choose a different id, or edit the existing provider.",
          },
        ),
      ),
    });

    render(() => <McpSettingsPanel client={client as never} />);
    await waitFor(() => {
      expect(screen.getByTestId("mcp-add-provider")).toBeTruthy();
    });
    await openCustomAdd();
    fireEvent.input(screen.getByTestId("mcp-editor-id"), {
      target: { value: "coropa" },
    });
    flush();
    fireEvent.input(screen.getByTestId("mcp-editor-url"), {
      target: { value: "http://127.0.0.1:8765/mcp" },
    });
    flush();
    fireEvent.click(screen.getByTestId("mcp-editor-save"));
    flush();

    await waitFor(() => {
      const el = screen.getByTestId("mcp-editor-error");
      expect(el.getAttribute("data-code")).toBe("duplicate_id");
      expect(el.textContent).toContain("already in use");
    });
  });

  it("keeps focus in Name while typing in the add dialog", async () => {
    const client = mockClient();

    const { getByTestId } = render(() => (
      <McpSettingsPanel client={client as never} />
    ));

    await waitFor(() => {
      expect(getByTestId("mcp-add-provider")).toBeTruthy();
    });
    await openCustomAdd();

    const idInput = screen.getByTestId("mcp-editor-id") as HTMLInputElement;
    idInput.focus();
    expect(document.activeElement).toBe(idInput);

    fireEvent.input(idInput, { target: { value: "a" } });
    flush();
    expect(document.activeElement).toBe(idInput);
    expect(idInput.value).toBe("a");

    fireEvent.input(idInput, { target: { value: "ab" } });
    flush();
    expect(document.activeElement).toBe(idInput);
    expect(idInput.value).toBe("ab");
  });

  it("opens custom add as a stacked form, not the picker sheet", async () => {
    render(() => <McpSettingsPanel client={mockClient() as never} />);
    await waitFor(() => {
      expect(screen.getByTestId("mcp-add-provider")).toBeTruthy();
    });
    await openCustomAdd("web");

    const dialog = screen.getByRole("dialog");
    expect(dialog.className.split(/\s+/)).not.toContain("den-dialog--sheet");
    expect(screen.getByTestId("mcp-editor-form")).toBeTruthy();
    expect(screen.getByTestId("mcp-editor-url")).toBeTruthy();
    expect(screen.getByTestId("mcp-editor-token")).toBeTruthy();
    expect(screen.getByTestId("mcp-editor-credential-wire")).toBeTruthy();
  });

  it("locks project Custom local to loopback HTTP", async () => {
    const client = mockClient({
      listMcpProviders: vi.fn().mockResolvedValue([
        {
          id: "loopback",
          enabled: false,
          class: "local",
          transport: "http",
          url: "http://127.0.0.1:8765/mcp",
          source: "override",
        },
      ]),
    });
    render(() => (
      <McpSettingsPanel
        client={client as never}
        alwaysProjectScope
        projectId="proj-1"
      />
    ));
    await waitFor(() => {
      expect(screen.getByTestId("mcp-add-provider")).toBeTruthy();
    });
    await openCustomAdd("local");

    const transport = screen.getByTestId(
      "mcp-editor-transport",
    ) as HTMLInputElement;
    expect(transport.value).toBe(MCP_SETTINGS_COPY.transportHttp);
    expect(transport.disabled).toBe(true);
    expect(screen.queryByTestId("mcp-editor-command")).toBeNull();
    expect(screen.queryByTestId("mcp-editor-token")).toBeNull();
  });

  it("tools browser loads discovered tools", async () => {
    const client = mockClient({
      listMcpProviderTools: vi.fn().mockResolvedValue([
        { name: "mcp_fetch_get", description: "GET" },
      ]),
    });

    const { getByTestId } = render(() => (
      <McpSettingsPanel client={client as never} />
    ));

    await waitFor(() => {
      expect(getByTestId("mcp-provider-fetch")).toBeTruthy();
    });
    fireEvent.click(getByTestId("mcp-provider-fetch"));
    flush();
    fireEvent.click(getByTestId("mcp-tools-fetch"));
    flush();

    await waitFor(() => {
      expect(client.listMcpProviderTools).toHaveBeenCalledWith("fetch", undefined);
      expect(getByTestId("mcp-tool-fetch-mcp_fetch_get")).toBeTruthy();
    });
  });

  it("resync shows the provider's new state and tools, and says when it failed", async () => {
    const client = mockClient({
      refreshMcpProvider: vi.fn()
        .mockResolvedValueOnce({ ...servers[1]!, last_error: undefined, status: "ready" })
        .mockRejectedValueOnce(new Error("provider offline")),
      listMcpProviderTools: vi.fn()
        .mockResolvedValueOnce([{ name: "old_tool" }])
        .mockResolvedValueOnce([{ name: "new_tool" }]),
    });
    render(() => <McpSettingsPanel client={client as never} />);
    fireEvent.click(await screen.findByTestId("mcp-provider-fetch"));
    flush();
    fireEvent.click(screen.getByTestId("mcp-tools-fetch"));
    flush();
    await screen.findByTestId("mcp-tool-fetch-old_tool");

    fireEvent.click(screen.getByTestId("mcp-resync-fetch"));
    flush();
    expect(screen.getByTestId("mcp-resync-fetch")).toHaveProperty("disabled", true);
    await screen.findByTestId("mcp-tool-fetch-new_tool");
    expect(client.refreshMcpProvider).toHaveBeenCalledExactlyOnceWith("fetch", undefined);
    expect(screen.queryByTestId("mcp-tool-fetch-old_tool")).toBeNull();
    expect(screen.getByTestId("mcp-provider-detail-fetch").querySelector("[data-status]")?.getAttribute("data-status")).toBe("ready");

    fireEvent.click(screen.getByTestId("mcp-resync-fetch"));
    flush();
    await waitFor(() => expect(screen.getByRole("alert").textContent).toContain("Could not complete request"));
    expect(screen.getByTestId("mcp-resync-fetch")).toHaveProperty("disabled", false);
  });

  it("a failed tool listing never renders the no-tools-discovered answer", async () => {
    // "No tools discovered" is a listing result; a failed listing is not one.
    const client = mockClient({
      listMcpProviderTools: vi.fn().mockRejectedValue(new Error("provider offline")),
    });

    const { getByTestId } = render(() => (
      <McpSettingsPanel client={client as never} />
    ));

    await waitFor(() => {
      expect(getByTestId("mcp-provider-fetch")).toBeTruthy();
    });
    fireEvent.click(getByTestId("mcp-provider-fetch"));
    flush();
    fireEvent.click(getByTestId("mcp-tools-fetch"));
    flush();

    await screen.findByTestId("mcp-tools-unavailable-fetch");
    expect(screen.queryByTestId("mcp-tools-empty-fetch")).toBeNull();
  });

  it("replaces discovered tools when a changed connection fails and recovers", async () => {
    const provider: McpProvider = {
      id: "fetch", enabled: true, class: "local", tool_loading: "auto",
      transport: "http", url: "http://127.0.0.1:52353/mcp", status: "ready",
    };
    const client = mockClient({
      listMcpProviders: vi.fn().mockResolvedValue([provider]),
      updateMcpProvider: vi.fn().mockImplementation(async (_id, body) => ({
        ...provider, ...body, status: body.url === provider.url ? "ready" : "error",
      })),
      listMcpProviderTools: vi.fn()
        .mockResolvedValueOnce([{ name: "old_tool" }])
        .mockRejectedValueOnce(new Error("connection refused"))
        .mockResolvedValueOnce([{ name: "recovered_tool" }]),
    });
    render(() => <McpSettingsPanel client={client as never} />);
    fireEvent.click(await screen.findByTestId("mcp-provider-fetch"));
    flush();
    fireEvent.click(screen.getByTestId("mcp-tools-fetch"));
    flush();
    await screen.findByTestId("mcp-tool-fetch-old_tool");
    fireEvent.input(screen.getByTestId("mcp-editor-url"), {
      target: { value: "http://127.0.0.1:55616/mcp" },
    });
    flush();
    fireEvent.click(screen.getByTestId("mcp-save-connection-fetch"));
    flush();
    await screen.findByTestId("mcp-tools-unavailable-fetch");
    expect(screen.queryByTestId("mcp-tool-fetch-old_tool")).toBeNull();
    expect(screen.queryByTestId("mcp-tools-empty-fetch")).toBeNull();
    fireEvent.input(screen.getByTestId("mcp-editor-url"), {
      target: { value: provider.url },
    });
    flush();
    fireEvent.click(screen.getByTestId("mcp-save-connection-fetch"));
    flush();
    await screen.findByTestId("mcp-tool-fetch-recovered_tool");
    expect(screen.queryByTestId("mcp-tools-unavailable-fetch")).toBeNull();
    expect(client.listMcpProviderTools).toHaveBeenCalledTimes(3);
  });

  it.each(["loaded", "late success", "late failure"])("disabling discovery handles %s without reporting a connection failure", async (outcome) => {
    let resolveOld!: (value: { name: string }[]) => void;
    let rejectOld!: (error: Error) => void;
    const oldListing = new Promise<{ name: string }[]>((resolve, reject) => {
      resolveOld = resolve;
      rejectOld = reject;
    });
    const provider: McpProvider = {
      id: "fetch", enabled: true, class: "local", tool_loading: "auto", status: "ready",
    };
    const client = mockClient({
      listMcpProviders: vi.fn().mockResolvedValue([provider]),
      updateMcpProvider: vi.fn().mockImplementation(async (_id, body) => ({
        ...provider, ...body, status: body.enabled ? "ready" : "disabled",
      })),
      listMcpProviderTools: vi.fn().mockReturnValueOnce(oldListing)
        .mockResolvedValueOnce([{ name: "current_tool" }]),
    });
    render(() => <McpSettingsPanel client={client as never} />);
    fireEvent.click(await screen.findByTestId("mcp-provider-fetch"));
    flush();
    fireEvent.click(screen.getByTestId("mcp-tools-fetch"));
    flush();
    await waitFor(() => expect(client.listMcpProviderTools).toHaveBeenCalledTimes(1));
    if (outcome === "loaded") {
      resolveOld([{ name: "old_tool" }]);
      await screen.findByTestId("mcp-tool-fetch-old_tool");
    }
    fireEvent.click(screen.getByTestId("mcp-enable-fetch"));
    flush();
    await screen.findByTestId("mcp-tools-disabled-fetch");
    if (outcome === "late success") resolveOld([{ name: "old_tool" }]);
    if (outcome === "late failure") rejectOld(new Error("old connection failed"));
    await oldListing.catch(() => undefined);
    expect(client.listMcpProviderTools).toHaveBeenCalledTimes(1);
    expect(screen.queryByTestId("mcp-tool-fetch-old_tool")).toBeNull();
    expect(screen.queryByTestId("mcp-tools-unavailable-fetch")).toBeNull();
    expect(screen.queryByRole("alert")).toBeNull();
    fireEvent.click(screen.getByTestId("mcp-enable-fetch"));
    flush();
    await screen.findByTestId("mcp-tool-fetch-current_tool");
    expect(screen.queryByTestId("mcp-tools-disabled-fetch")).toBeNull();
    expect(client.listMcpProviderTools).toHaveBeenCalledTimes(2);
  });

  it.each(["success", "failure"])("ignores a superseded connection's late %s", async (outcome) => {
    let resolveOld!: (value: { name: string }[]) => void;
    let rejectOld!: (error: Error) => void;
    const oldListing = new Promise<{ name: string }[]>((resolve, reject) => {
      resolveOld = resolve;
      rejectOld = reject;
    });
    const provider: McpProvider = {
      id: "fetch", enabled: true, class: "local", tool_loading: "auto",
      transport: "http", url: "http://127.0.0.1:52353/mcp", status: "ready",
    };
    const client = mockClient({
      listMcpProviders: vi.fn().mockResolvedValue([provider]),
      updateMcpProvider: vi.fn().mockImplementation(async (_id, body) => ({ ...provider, ...body })),
      listMcpProviderTools: vi.fn().mockReturnValueOnce(oldListing)
        .mockResolvedValueOnce([{ name: "current_tool" }]),
    });
    render(() => <McpSettingsPanel client={client as never} />);
    fireEvent.click(await screen.findByTestId("mcp-provider-fetch"));
    flush();
    fireEvent.click(screen.getByTestId("mcp-tools-fetch"));
    flush();
    await waitFor(() => expect(client.listMcpProviderTools).toHaveBeenCalledTimes(1));
    fireEvent.input(screen.getByTestId("mcp-editor-url"), {
      target: { value: "http://127.0.0.1:52354/mcp" },
    });
    flush();
    fireEvent.click(screen.getByTestId("mcp-save-connection-fetch"));
    flush();
    await screen.findByTestId("mcp-tool-fetch-current_tool");
    if (outcome === "success") resolveOld([{ name: "stale_tool" }]);
    else rejectOld(new Error("old connection failed"));
    await oldListing.catch(() => undefined);
    expect(screen.getByTestId("mcp-tool-fetch-current_tool")).toBeTruthy();
    expect(screen.queryByTestId("mcp-tool-fetch-stale_tool")).toBeNull();
    expect(screen.queryByTestId("mcp-tools-unavailable-fetch")).toBeNull();
  });

  it("a listing that ran and found nothing still says so", async () => {
    const client = mockClient({
      listMcpProviderTools: vi.fn().mockResolvedValue([]),
    });

    const { getByTestId } = render(() => (
      <McpSettingsPanel client={client as never} />
    ));

    await waitFor(() => {
      expect(getByTestId("mcp-provider-fetch")).toBeTruthy();
    });
    fireEvent.click(getByTestId("mcp-provider-fetch"));
    flush();
    fireEvent.click(getByTestId("mcp-tools-fetch"));
    flush();

    await waitFor(() => {
      expect(getByTestId("mcp-tools-empty-fetch")).toBeTruthy();
    });
  });

  it("project scope uses a main override and hides web providers while following Settings", async () => {
    const projectServers: McpProvider[] = [
      {
        id: "opengrep",
        enabled: false,
        class: "local",
        tool_loading: "auto",
        source: "default",
      },
      {
        id: "fetch",
        enabled: true,
        class: "web",
        tool_loading: "auto",
        source: "default",
      },
    ];
    let listed = projectServers;
    const client = mockClient({
      listMcpProviders: vi.fn().mockImplementation(async () => listed),
      updateMcpProvider: vi.fn().mockImplementation(async (id: string, body) => {
        const next = listed.map((s) =>
          s.id === id
            ? {
                ...s,
                enabled: body.inherit ? false : Boolean(body.enabled),
                source: body.inherit
                  ? ("default" as const)
                  : ("override" as const),
              }
            : s,
        );
        listed = next;
        return next.find((s) => s.id === id)!;
      }),
    });

    const { getByTestId, queryByTestId } = render(() => (
      <McpSettingsPanel
        client={client as never}
        alwaysProjectScope
        projectId="proj-1"
      />
    ));

    await waitFor(() => {
      expect(getByTestId("project-settings-override")).toBeTruthy();
    });

    expect(getByTestId("settings-scope-badge")).toBeTruthy();
    expect(getByTestId("settings-scope-lede").getAttribute("data-scope")).toBe(
      "project",
    );
    expect(getByTestId("mcp-threat-banner")).toBeTruthy();
    expect(getByTestId("mcp-threat-local")).toBeTruthy();
    expect(queryByTestId("mcp-threat-web")).toBeNull();
    expect(queryByTestId("mcp-test-connection")).toBeNull();
    expect(queryByTestId("mcp-provider-list")).toBeNull();
    expect(getByTestId("project-override-summary").textContent).toMatch(
      /0 of 1 enabled/,
    );

    fireEvent.click(getByTestId("project-override-toggle"));
    flush();

    await waitFor(() => {
      expect(client.updateMcpProvider).toHaveBeenCalledWith(
        "opengrep",
        { enabled: false },
        "proj-1",
      );
      expect(client.updateMcpProvider).not.toHaveBeenCalledWith(
        "fetch",
        expect.anything(),
        "proj-1",
      );
      expect(
        getByTestId("project-settings-override").getAttribute("data-enabled"),
      ).toBe("true");
      expect(getByTestId("mcp-provider-list")).toBeTruthy();
    });
  });

  it("opens an empty project override so a local provider can be added", async () => {
    const client = mockClient({
      listMcpProviders: vi.fn().mockResolvedValue([]),
      updateMcpProvider: vi.fn(),
    });

    const { getByTestId, queryByTestId } = render(() => (
      <McpSettingsPanel
        client={client as never}
        alwaysProjectScope
        projectId="proj-1"
      />
    ));

    await waitFor(() => {
      expect(getByTestId("project-override-toggle")).toBeTruthy();
    });
    expect(queryByTestId("mcp-add-provider")).toBeNull();

    fireEvent.click(getByTestId("project-override-toggle"));
    flush();

    await waitFor(() => {
      expect(getByTestId("mcp-add-provider")).toBeTruthy();
      expect(
        getByTestId("project-settings-override").getAttribute("data-enabled"),
      ).toBe("true");
    });
    expect(client.updateMcpProvider).not.toHaveBeenCalled();
  });

  it("keeps device-managed stdio providers read-only in project Settings", async () => {
    const client = mockClient({
      listMcpProviders: vi.fn().mockResolvedValue([
        {
          id: "playwright",
          enabled: false,
          class: "local",
          transport: "stdio",
          command: "npx",
          source: "override",
        },
      ]),
    });

    const { getByTestId, queryByTestId } = render(() => (
      <McpSettingsPanel
        client={client as never}
        alwaysProjectScope
        projectId="proj-1"
      />
    ));

    await waitFor(() => {
      expect(getByTestId("mcp-provider-playwright")).toBeTruthy();
    });
    fireEvent.click(getByTestId("mcp-provider-playwright"));
    flush();

    expect(
      (getByTestId("mcp-enable-playwright") as HTMLInputElement).disabled,
    ).toBe(true);
    expect(getByTestId("mcp-project-device-managed-playwright")).toBeTruthy();
    expect(queryByTestId("mcp-editor-form")).toBeNull();
  });

  it.each([false, true])("keeps project loopback authentication device-managed (signed in: %s)", async (signedIn) => {
    const client = mockClient({
      listMcpProviders: vi.fn().mockResolvedValue([{
        id: "loopback", enabled: false, class: "local", transport: "http",
        tool_loading: "auto", url: "http://127.0.0.1:8765/mcp",
        source: "override", signed_in: signedIn,
      }]),
    });
    const view = render(() => (
      <McpSettingsPanel client={client as never} alwaysProjectScope projectId="proj-1" />
    ));
    await waitFor(() => expect(view.getByTestId("mcp-provider-loopback")).toBeTruthy());
    fireEvent.click(view.getByTestId("mcp-provider-loopback"));
    flush();
    expect(view.getByTestId("mcp-tools-loopback")).toBeTruthy();
    expect(view.queryByTestId("mcp-oauth-signin-loopback")).toBeNull();
    expect(view.queryByTestId("mcp-oauth-signout-loopback")).toBeNull();
    expect(client.startMcpOAuth).not.toHaveBeenCalled();
    expect(client.revokeMcpOAuth).not.toHaveBeenCalled();
  });

  it("shows OAuth sign-in in detail when an HTTP provider needs_auth", async () => {
    const list = vi
      .fn()
      .mockResolvedValueOnce([
        {
          id: "remote",
          enabled: true,
          class: "web",
          transport: "http",
          url: "https://example.test/mcp",
          status: "needs_auth",
          signed_in: false,
        },
      ])
      .mockResolvedValue([
        {
          id: "remote",
          enabled: true,
          class: "web",
          transport: "http",
          url: "https://example.test/mcp",
          status: "ready",
          signed_in: true,
        },
      ]);
    const startMcpOAuth = vi.fn().mockResolvedValue({
      authorize_url: "https://auth.example/authorize",
      state: "st-1",
    });
    const completeMcpOAuth = vi.fn().mockResolvedValue({
      id: "remote",
      enabled: true,
      class: "web",
      transport: "http",
      status: "ready",
      signed_in: true,
    });
    const openSpy = vi.spyOn(window, "open").mockImplementation(() => null);
    const client = mockClient({
      listMcpProviders: list,
      startMcpOAuth,
      completeMcpOAuth,
    });

    const { getByTestId } = render(() => (
      <McpSettingsPanel client={client as never} />
    ));

    await waitFor(() => {
      expect(getByTestId("mcp-provider-remote")).toBeTruthy();
    });
    fireEvent.click(getByTestId("mcp-provider-remote"));
    flush();
    await waitFor(() => {
      expect(getByTestId("mcp-oauth-signin-remote")).toBeTruthy();
    });
    expect(getByTestId("mcp-auth-flags-remote")).toBeTruthy();

    fireEvent.click(getByTestId("mcp-oauth-signin-remote"));
    flush();

    await waitFor(() => {
      expect(startMcpOAuth).toHaveBeenCalledWith("remote");
      expect(screen.getByTestId("mcp-oauth-complete-dialog")).toBeTruthy();
    });
    expect(openSpy).toHaveBeenCalled();

    // Loopback exchange: wait, no code field.
    expect(screen.getByTestId("mcp-oauth-waiting")).toBeTruthy();
    expect(screen.queryByTestId("mcp-oauth-code")).toBeNull();

    // Manual code entry stays available.
    fireEvent.click(screen.getByTestId("mcp-oauth-manual"));
    flush();
    await waitFor(() => {
      expect(screen.getByTestId("mcp-oauth-code")).toBeTruthy();
    });
    fireEvent.input(screen.getByTestId("mcp-oauth-code"), {
      target: { value: "auth-code" },
    });
    flush();
    fireEvent.click(screen.getByTestId("mcp-oauth-complete-remote"));
    flush();

    await waitFor(() => {
      expect(completeMcpOAuth).toHaveBeenCalledWith("remote", {
        code: "auth-code",
        state: "st-1",
      });
      expect(getByTestId("mcp-oauth-signout-remote")).toBeTruthy();
    });
    openSpy.mockRestore();
  });

  it.each(["button", "escape", "backdrop"])("retires the exact sign-in on %s dismissal", async (dismiss) => {
    const cancelMcpOAuth = vi.fn().mockResolvedValue(undefined);
    const client = mockClient({
      listMcpProviders: vi.fn().mockResolvedValue([
        { id: "remote", enabled: false, class: "web", transport: "http", status: "needs_auth", signed_in: false },
      ]),
      startMcpOAuth: vi.fn().mockResolvedValue({ authorize_url: "", state: "attempt-1" }),
      cancelMcpOAuth,
    });
    render(() => <McpSettingsPanel client={client as never} />);
    fireEvent.click(await screen.findByTestId("mcp-provider-remote"));
    flush();
    fireEvent.click(await screen.findByTestId("mcp-oauth-signin-remote"));
    flush();
    const backdrop = await screen.findByTestId("mcp-oauth-complete-dialog");
    if (dismiss === "button") fireEvent.click(assertNamedControl(screen.getByTestId("cancel"), "button"));
    flush();
    if (dismiss === "escape") fireEvent.keyDown(screen.getByTestId("mcp-oauth-complete-dialog").querySelector('[role="dialog"]') as HTMLElement, { key: "Escape" });
    if (dismiss === "backdrop") fireEvent.click(backdrop);
    flush();
    await waitFor(() => expect(cancelMcpOAuth).toHaveBeenCalledWith("remote", { state: "attempt-1" }));
    await waitFor(() => expect(screen.queryByTestId("mcp-oauth-complete-dialog")).toBeNull());
    expect(client.revokeMcpOAuth).not.toHaveBeenCalled();
  });

  it("keeps failed cancellation visible and retries the same attempt", async () => {
    const cancelMcpOAuth = vi.fn().mockRejectedValueOnce(new Error("connection unavailable")).mockResolvedValue(undefined);
    const client = mockClient({
      listMcpProviders: vi.fn().mockResolvedValue([
        { id: "remote", enabled: false, class: "web", transport: "http", status: "needs_auth", signed_in: false },
      ]),
      startMcpOAuth: vi.fn().mockResolvedValue({ authorize_url: "", state: "attempt-retry" }),
      cancelMcpOAuth,
    });
    render(() => <McpSettingsPanel client={client as never} />);
    fireEvent.click(await screen.findByTestId("mcp-provider-remote"));
    flush();
    fireEvent.click(await screen.findByTestId("mcp-oauth-signin-remote"));
    flush();
    await screen.findByTestId("mcp-oauth-complete-dialog");
    fireEvent.click(assertNamedControl(screen.getByTestId("cancel"), "button"));
    flush();
    await waitFor(() => expect(screen.getByTestId("mcp-oauth-error")).toBeTruthy());
    expect(screen.getByTestId("mcp-oauth-complete-dialog")).toBeTruthy();
    fireEvent.click(assertNamedControl(screen.getByTestId("cancel"), "button"));
    flush();
    await waitFor(() => expect(screen.queryByTestId("mcp-oauth-complete-dialog")).toBeNull());
    expect(cancelMcpOAuth.mock.calls).toEqual([
      ["remote", { state: "attempt-retry" }], ["remote", { state: "attempt-retry" }],
    ]);
  });

  it("adds a known recipe from the picker", async () => {
    const createMcpProvider = vi.fn().mockResolvedValue({
      id: "github-local",
      enabled: false,
      class: "local",
      transport: "stdio",
      recipe: "github-local",
      auth: "none",
    });
    const client = mockClient({
      listMcpRecipes: vi.fn().mockResolvedValue({
        recipes: [
          {
            id: "github-local",
            label: "GitHub (local)",
            hint: "Run the official container locally",
            docs_url: "https://github.com/github/github-mcp-server",
            auth: "none",
            class: "local",
            added: false,
            project_ok: false,
            env_keys: [
              { key: "GITHUB_HOST", label: "GitHub Enterprise host" },
            ],
          },
        ],
      }),
      createMcpProvider,
      listMcpProviders: vi
        .fn()
        .mockResolvedValueOnce(servers)
        .mockResolvedValue([
          {
            id: "github-local",
            enabled: false,
            class: "local",
            transport: "stdio",
            recipe: "github-local",
            auth: "none",
          },
        ]),
    });

    render(() => <McpSettingsPanel client={client as never} />);
    await waitFor(() => {
      expect(screen.getByTestId("mcp-add-provider")).toBeTruthy();
    });
    fireEvent.click(screen.getByTestId("mcp-add-provider"));
    flush();
    await waitFor(() => {
      expect(screen.getByTestId("mcp-recipe-github-local")).toBeTruthy();
    });
    expect(screen.getByTestId("mcp-recipe-env-github-local").textContent).toContain(
      "GitHub Enterprise host",
    );
    fireEvent.click(screen.getByTestId("mcp-recipe-docs-github-local"));
    flush();
    expect(confirmAndOpenExternalLink).toHaveBeenCalledWith(
      "https://github.com/github/github-mcp-server",
    );
    fireEvent.click(screen.getByTestId("mcp-recipe-github-local"));
    flush();
    await waitFor(() => {
      expect(createMcpProvider).toHaveBeenCalledWith({ source: "recipe", recipe_id: "github-local" }, undefined);
      expect(screen.getByTestId("mcp-provider-github-local")).toBeTruthy();
    });
  });

  it("hides Sign in for a static-token recipe", async () => {
    const client = mockClient({
      listMcpProviders: vi.fn().mockResolvedValue([
        {
          id: "github",
          enabled: true,
          class: "web",
          transport: "http",
          url: "https://api.githubcopilot.com/mcp",
          recipe: "github",
          auth: "static_token",
          credential_label: "Personal access token",
          status: "needs_auth",
          signed_in: false,
        },
      ]),
    });

    const { getByTestId, queryByTestId } = render(() => (
      <McpSettingsPanel client={client as never} />
    ));
    await waitFor(() => {
      expect(getByTestId("mcp-provider-github")).toBeTruthy();
    });
    fireEvent.click(getByTestId("mcp-provider-github"));
    flush();
    await waitFor(() => {
      expect(getByTestId("mcp-save-connection-github")).toBeTruthy();
    });
    expect(queryByTestId("mcp-oauth-signin-github")).toBeNull();
    expect(getByTestId("mcp-editor-token")).toBeTruthy();
    expect(screen.getByText("Personal access token")).toBeTruthy();
    expect(queryByTestId("mcp-editor-credential-wire")).toBeNull();
  });

  it("lets Custom choose Token token= placement", async () => {
    const client = mockClient({
      createMcpProvider: vi.fn().mockResolvedValue({
        id: "pd-eu",
        enabled: false,
        transport: "http",
      }),
    });

    render(() => <McpSettingsPanel client={client as never} />);
    await waitFor(() => {
      expect(screen.getByTestId("mcp-add-provider")).toBeTruthy();
    });
    await openCustomAdd("web");

    fireEvent.input(screen.getByTestId("mcp-editor-id"), {
      target: { value: "pd-eu" },
    });
    flush();
    fireEvent.input(screen.getByTestId("mcp-editor-url"), {
      target: { value: "https://mcp.eu.pagerduty.com/mcp" },
    });
    flush();
    fireEvent.click(screen.getByTestId("mcp-editor-credential-wire"));
    flush();
    const tokenWire = screen
      .getAllByRole("option")
      .find((option) => option.getAttribute("data-value") === "token_token");
    if (!tokenWire) throw new Error("Missing token wire option");
    fireEvent.click(tokenWire);
    flush();
    fireEvent.input(screen.getByTestId("mcp-editor-token"), {
      target: { value: "u+secret" },
    });
    flush();
    fireEvent.click(screen.getByTestId("mcp-editor-save"));
    flush();

    await waitFor(() => {
      expect(client.createMcpProvider).toHaveBeenCalledWith(
        {
          source: "custom",
          id: "pd-eu",
          enabled: false,
          url: "https://mcp.eu.pagerduty.com/mcp",
          token: "u+secret",
          credential_wire: "token_token",
        },
        undefined,
      );
    });
  });

  it("preserves exact stdio argument arrays through untouched and edited saves without shell interpretation", async () => {
    const initialArgs = ["--dir", "/tmp/my folder", "", 'hello "world"', "$LITERAL"];
    let stored: McpProvider = {
      id: "local-stdio",
      enabled: true,
      class: "local",
      tool_loading: "auto",
      transport: "stdio",
      command: "mcp-server",
      args: [...initialArgs],
    };
    const updateMcpProvider = vi.fn(async (_id: string, body: { command?: string; args?: string[] }) => {
      stored = {
        ...stored,
        command: body.command ?? stored.command,
        args: body.args ? [...body.args] : stored.args,
      };
      return stored;
    });
    const client = mockClient({
      listMcpProviders: vi.fn(async () => [stored]),
      updateMcpProvider,
    });

    render(() => <McpSettingsPanel client={client as never} />);
    fireEvent.click(await screen.findByTestId("mcp-provider-local-stdio"));
    flush();

    // Untouched args save: editing command alone keeps every argument byte-for-byte.
    const cmdInput = (await screen.findByTestId("mcp-editor-command")) as HTMLInputElement;
    cmdInput.value = "mcp-server-v2";
    fireEvent.input(cmdInput);
    flush();
    fireEvent.click(screen.getByTestId("mcp-save-connection-local-stdio"));
    flush();

    await waitFor(() => expect(updateMcpProvider).toHaveBeenCalledTimes(1));
    expect(updateMcpProvider.mock.calls[0]?.[1]).toMatchObject({
      command: "mcp-server-v2",
      args: initialArgs,
    });

    // Edited args save: add an argument with spaces/quotes, remove index 2 (""), edit index 1.
    fireEvent.click(screen.getByTestId("mcp-editor-arg-add"));
    flush();
    const addedInput = screen.getByTestId("mcp-editor-arg-5") as HTMLInputElement;
    addedInput.value = "arg with 'single' & spaces";
    fireEvent.input(addedInput);
    flush();
    fireEvent.click(screen.getByTestId("mcp-editor-arg-remove-2"));
    flush();
    const arg1Input = screen.getByTestId("mcp-editor-arg-1") as HTMLInputElement;
    arg1Input.value = "/var/data/two words";
    fireEvent.input(arg1Input);
    flush();

    fireEvent.click(screen.getByTestId("mcp-save-connection-local-stdio"));
    flush();

    await waitFor(() => expect(updateMcpProvider).toHaveBeenCalledTimes(2));
    expect(updateMcpProvider.mock.calls[1]?.[1]).toMatchObject({
      command: "mcp-server-v2",
      args: [
        "--dir",
        "/var/data/two words",
        'hello "world"',
        "$LITERAL",
        "arg with 'single' & spaces",
      ],
    });
  });

  it("ignores stale connection save settlements across A-to-B and A-B-A provider switches", async () => {
    let resolveFirstSave!: (value: McpProvider) => void;
    const firstSave = new Promise<McpProvider>((resolve) => {
      resolveFirstSave = resolve;
    });
    const provA: McpProvider = {
      id: "prov-a",
      enabled: true,
      class: "web",
      tool_loading: "auto",
      transport: "http",
      url: "https://a-initial.example/mcp",
    };
    const provB: McpProvider = {
      id: "prov-b",
      enabled: true,
      class: "web",
      tool_loading: "auto",
      transport: "http",
      url: "https://b-initial.example/mcp",
    };
    const updateMcpProvider = vi.fn().mockReturnValueOnce(firstSave);
    const client = mockClient({
      listMcpProviders: vi.fn().mockResolvedValue([provA, provB]),
      updateMcpProvider,
    });

    render(() => <McpSettingsPanel client={client as never} />);
    fireEvent.click(await screen.findByTestId("mcp-provider-prov-a"));
    flush();

    const urlInputA = (await screen.findByTestId("mcp-editor-url")) as HTMLInputElement;
    urlInputA.value = "https://a-v1.example/mcp";
    fireEvent.input(urlInputA);
    flush();
    fireEvent.click(screen.getByTestId("mcp-save-connection-prov-a"));
    flush();
    await waitFor(() => expect(updateMcpProvider).toHaveBeenCalledTimes(1));

    // Switch A -> B and type unsaved draft on B.
    fireEvent.click(screen.getByTestId("mcp-back"));
    flush();
    fireEvent.click(await screen.findByTestId("mcp-provider-prov-b"));
    flush();
    const urlInputB = (await screen.findByTestId("mcp-editor-url")) as HTMLInputElement;
    urlInputB.value = "https://b-unsaved.example/mcp";
    fireEvent.input(urlInputB);
    flush();

    // Switch B -> A (ABA) and type a newer unsaved draft on A before firstSave settles.
    fireEvent.click(screen.getByTestId("mcp-back"));
    flush();
    fireEvent.click(await screen.findByTestId("mcp-provider-prov-a"));
    flush();
    const urlInputA2 = (await screen.findByTestId("mcp-editor-url")) as HTMLInputElement;
    urlInputA2.value = "https://a-newer-draft.example/mcp";
    fireEvent.input(urlInputA2);
    flush();

    // Now the stale firstSave settles.
    resolveFirstSave({ ...provA, url: "https://a-v1.example/mcp" });
    await Promise.resolve();
    await Promise.resolve();
    flush();

    // A's newer unsaved draft must remain intact (not overwritten by stale v1).
    expect((screen.getByTestId("mcp-editor-url") as HTMLInputElement).value).toBe(
      "https://a-newer-draft.example/mcp",
    );
  });

  it("reloads persisted state after partial project override failure and preserves primary error if reload also fails", async () => {
    const provA: McpProvider = {
      id: "prov-a",
      enabled: true,
      class: "local",
      tool_loading: "auto",
      transport: "http",
      url: "http://127.0.0.1:4101/mcp",
      source: "override",
    };
    const provB: McpProvider = {
      id: "prov-b",
      enabled: true,
      class: "local",
      tool_loading: "auto",
      transport: "http",
      url: "http://127.0.0.1:4102/mcp",
      source: "override",
    };

    // Case 1: Partial failure followed by successful reconciliation reload.
    let store: McpProvider[] = [provA, provB];
    const listMcpProviders = vi.fn(async () => store.map((p) => ({ ...p })));
    const deleteMcpProvider = vi.fn(async (id: string) => {
      if (id === "prov-a") {
        store = store.map((p) => (p.id === "prov-a" ? { ...p, source: "default" } : p));
        return;
      }
      throw new LycaonApiError("delete-b-failed", 500, "internal_error");
    });
    const client = mockClient({ listMcpProviders, deleteMcpProvider });

    const { unmount } = render(() => (
      <McpSettingsPanel client={client as never} projectId="proj-1" alwaysProjectScope />
    ));
    await screen.findByTestId("mcp-provider-prov-a");
    const overrideToggle = screen.getByTestId("project-override-toggle") as HTMLInputElement;
    fireEvent.click(overrideToggle);
    flush();

    await waitFor(() => expect(listMcpProviders).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(overrideToggle.disabled).toBe(false));
    expect(overrideToggle.checked).toBe(true);
    expect(screen.getByTestId("mcp-provider-prov-a")).toBeTruthy();
    expect(screen.getByTestId("mcp-provider-prov-b")).toBeTruthy();
    expect(screen.getByTestId("mcp-load-error").textContent).toContain("delete-b-failed");

    // Retrying the toggle only attempts to delete prov-b, proving prov-a reloaded as default.
    deleteMcpProvider.mockClear();
    fireEvent.click(overrideToggle);
    flush();
    await waitFor(() => expect(deleteMcpProvider).toHaveBeenCalledWith("prov-b", "proj-1"));
    expect(deleteMcpProvider).not.toHaveBeenCalledWith("prov-a", "proj-1");
    await waitFor(() => expect(overrideToggle.disabled).toBe(false));
    unmount();

    // Case 2: Partial failure where reconciliation reload ALSO fails.
    const listReloadFail = vi.fn()
      .mockResolvedValueOnce([provA, provB])
      .mockRejectedValueOnce(new Error("reload-also-failed"));
    const deletePartialFail = vi.fn(async (id: string) => {
      if (id === "prov-a") return;
      throw new LycaonApiError("primary-delete-failure", 500, "internal_error");
    });
    const client2 = mockClient({
      listMcpProviders: listReloadFail,
      deleteMcpProvider: deletePartialFail,
    });

    render(() => (
      <McpSettingsPanel client={client2 as never} projectId="proj-1" alwaysProjectScope />
    ));
    await screen.findByTestId("mcp-provider-prov-a");
    const toggle2 = screen.getByTestId("project-override-toggle") as HTMLInputElement;
    fireEvent.click(toggle2);
    flush();

    await waitFor(() => expect(listReloadFail).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(toggle2.disabled).toBe(false));
    expect(deletePartialFail).toHaveBeenCalledWith("prov-a", "proj-1");
    expect(deletePartialFail).toHaveBeenCalledWith("prov-b", "proj-1");
    expect(toggle2.checked).toBe(true);
    expect(screen.getByTestId("mcp-provider-prov-a")).toBeTruthy();
    expect(screen.getByTestId("mcp-provider-prov-b")).toBeTruthy();
    const errorText = screen.getByTestId("mcp-load-error").textContent ?? "";
    expect(errorText).toContain("primary-delete-failure");
    expect(errorText).not.toContain("reload-also-failed");
  });

  it("exposes authoritative rows and retains primary failure after partial project override enable failure", async () => {
    const provA: McpProvider = {
      id: "prov-a",
      enabled: true,
      class: "local",
      tool_loading: "auto",
      transport: "http",
      url: "http://127.0.0.1:4101/mcp",
      source: "default",
    };
    const provB: McpProvider = {
      id: "prov-b",
      enabled: true,
      class: "local",
      tool_loading: "auto",
      transport: "http",
      url: "http://127.0.0.1:4102/mcp",
      source: "default",
    };
    let store: McpProvider[] = [provA, provB];
    const listMcpProviders = vi.fn(async () => store.map((p) => ({ ...p })));
    const updateMcpProvider = vi.fn(async (id: string) => {
      if (id === "prov-a") {
        store = store.map((p) => (p.id === "prov-a" ? { ...p, source: "override" } : p));
        return store.find((p) => p.id === "prov-a")!;
      }
      throw new LycaonApiError("enable-b-failed", 500, "internal_error");
    });
    const client = mockClient({ listMcpProviders, updateMcpProvider });

    render(() => (
      <McpSettingsPanel client={client as never} projectId="proj-1" alwaysProjectScope />
    ));
    const toggle = (await screen.findByTestId("project-override-toggle")) as HTMLInputElement;
    await waitFor(() => expect(listMcpProviders).toHaveBeenCalledTimes(1));
    expect(toggle.checked).toBe(false);
    expect(screen.queryByTestId("mcp-provider-prov-a")).toBeNull();

    fireEvent.click(toggle);
    flush();

    await waitFor(() => expect(listMcpProviders).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(toggle.disabled).toBe(false));
    expect(toggle.checked).toBe(true);
    expect(screen.getByTestId("mcp-provider-prov-a")).toBeTruthy();
    expect(screen.getByTestId("mcp-provider-prov-b")).toBeTruthy();
    expect(screen.getByTestId("mcp-load-error").textContent).toContain("enable-b-failed");
  });

  it("stops remaining project override writes when project changes mid-await", async () => {
    const provA: McpProvider = {
      id: "prov-a",
      enabled: true,
      class: "local",
      tool_loading: "auto",
      transport: "http",
      url: "http://127.0.0.1:4101/mcp",
      source: "override",
    };
    const provB: McpProvider = {
      id: "prov-b",
      enabled: true,
      class: "local",
      tool_loading: "auto",
      transport: "http",
      url: "http://127.0.0.1:4102/mcp",
      source: "override",
    };
    let resolveFirstDelete!: () => void;
    const firstDelete = new Promise<void>((resolve) => {
      resolveFirstDelete = resolve;
    });
    const deleteMcpProvider = vi.fn().mockReturnValueOnce(firstDelete).mockResolvedValue(undefined);
    const listMcpProviders = vi.fn(async (pid?: string) =>
      pid === "proj-1" ? [provA, provB] : [{ ...provB, source: "override" as const }],
    );
    const client = mockClient({ listMcpProviders, deleteMcpProvider });

    const [activeProjectId, setActiveProjectId] = createSignal("proj-1");
    render(() => (
      <McpSettingsPanel
        client={client as never}
        projectId={activeProjectId()}
        alwaysProjectScope
      />
    ));
    await screen.findByTestId("mcp-provider-prov-a");
    fireEvent.click(screen.getByTestId("project-override-toggle"));
    flush();

    await waitFor(() =>
      expect(deleteMcpProvider).toHaveBeenCalledWith("prov-a", "proj-1"),
    );

    // Switch project mid-await before prov-a's delete settles.
    flush(() => setActiveProjectId("proj-2"));
    resolveFirstDelete();
    await Promise.resolve();
    await Promise.resolve();
    flush();

    // Remaining write for prov-b must NOT retarget proj-2 (or continue after transition).
    expect(deleteMcpProvider).toHaveBeenCalledTimes(1);
    expect(deleteMcpProvider).not.toHaveBeenCalledWith("prov-b", "proj-2");
    expect(deleteMcpProvider).not.toHaveBeenCalledWith("prov-b", "proj-1");
  });

  it("invalidates stale project override writes and busy cleanup across A-B-A return with a fresh save", async () => {
    const provA: McpProvider = {
      id: "prov-a",
      enabled: true,
      class: "local",
      tool_loading: "auto",
      transport: "http",
      url: "http://127.0.0.1:4101/mcp",
      source: "override",
    };
    const provB: McpProvider = {
      id: "prov-b",
      enabled: true,
      class: "local",
      tool_loading: "auto",
      transport: "http",
      url: "http://127.0.0.1:4102/mcp",
      source: "override",
    };
    let resolveFirstA!: () => void;
    const firstA = new Promise<void>((resolve) => {
      resolveFirstA = resolve;
    });
    let resolveSecondA!: () => void;
    const secondA = new Promise<void>((resolve) => {
      resolveSecondA = resolve;
    });
    const deleteMcpProvider = vi.fn()
      .mockReturnValueOnce(firstA)
      .mockReturnValueOnce(secondA)
      .mockResolvedValue(undefined);
    const listMcpProviders = vi.fn(async (pid?: string) =>
      pid === "proj-1" ? [provA, provB] : [{ ...provB, source: "override" as const }],
    );
    const client = mockClient({ listMcpProviders, deleteMcpProvider });

    const [activeProjectId, setActiveProjectId] = createSignal("proj-1");
    render(() => (
      <McpSettingsPanel
        client={client as never}
        projectId={activeProjectId()}
        alwaysProjectScope
      />
    ));
    await screen.findByTestId("mcp-provider-prov-a");

    // 1. Start first override operation on proj-1.
    fireEvent.click(screen.getByTestId("project-override-toggle"));
    flush();
    await waitFor(() => expect(deleteMcpProvider).toHaveBeenCalledTimes(1));

    // 2. Transition proj-1 -> proj-2 -> proj-1 (A -> B -> A).
    flush(() => setActiveProjectId("proj-2"));
    await waitFor(() => expect(listMcpProviders).toHaveBeenCalledWith("proj-2"));
    flush(() => setActiveProjectId("proj-1"));
    await screen.findByTestId("mcp-provider-prov-a");

    // 3. Start a fresh override operation on proj-1 while firstA is still pending.
    const toggle = screen.getByTestId("project-override-toggle") as HTMLInputElement;
    fireEvent.click(toggle);
    flush();
    await waitFor(() => expect(deleteMcpProvider).toHaveBeenCalledTimes(2));
    expect(toggle.disabled).toBe(true);

    // 4. Stale firstA resolves while secondA is still pending:
    //    must NOT issue a stale prov-b write or prematurely release busy.
    resolveFirstA();
    await Promise.resolve();
    await Promise.resolve();
    flush();
    expect(deleteMcpProvider).toHaveBeenCalledTimes(2);
    expect(deleteMcpProvider).not.toHaveBeenCalledWith("prov-b", "proj-1");
    expect(toggle.disabled).toBe(true);

    // 5. Now secondA resolves and completes prov-b cleanly.
    resolveSecondA();
    await waitFor(() =>
      expect(deleteMcpProvider).toHaveBeenCalledWith("prov-b", "proj-1"),
    );
    await waitFor(() => expect(toggle.disabled).toBe(false));
  });

  it("ignores a late reply from an earlier MCP connection save so the newer row is not overwritten", async () => {
    let resolveFirst!: (provider: McpProvider) => void;
    let resolveSecond!: (provider: McpProvider) => void;
    const initial: McpProvider = {
      id: "docs",
      enabled: true,
      class: "web",
      transport: "http",
      url: "https://initial.example.com/mcp",
      tool_loading: "auto",
    };
    const other: McpProvider = {
      id: "other",
      enabled: true,
      class: "web",
      transport: "http",
      url: "https://other.example.com/mcp",
      tool_loading: "auto",
    };
    let storedDocs: McpProvider = initial;
    const updateMcpProvider = vi
      .fn()
      .mockImplementationOnce(
        () => new Promise<McpProvider>((resolve) => { resolveFirst = resolve; }),
      )
      .mockImplementationOnce(
        () => new Promise<McpProvider>((resolve) => { resolveSecond = resolve; }),
      );
    const listMcpProviders = vi.fn(async () => [storedDocs, other]);
    const client = mockClient({
      listMcpProviders,
      updateMcpProvider,
    });

    render(() => <McpSettingsPanel client={client as never} />);
    fireEvent.click(await screen.findByTestId("mcp-provider-docs"));
    flush();

    const firstUrlInput = (await screen.findByTestId("mcp-editor-url")) as HTMLInputElement;
    fireEvent.input(firstUrlInput, { target: { value: "https://first.example.com/mcp" } });
    flush();
    fireEvent.click(screen.getByTestId("mcp-save-connection-docs"));
    flush();
    await waitFor(() => expect(updateMcpProvider).toHaveBeenCalledTimes(1));

    // Go back to the list and reopen the same provider so a second save can start while the first is in flight.
    fireEvent.click(screen.getByTestId("mcp-back"));
    flush();
    fireEvent.click(await screen.findByTestId("mcp-provider-docs"));
    flush();

    const secondUrlInput = (await screen.findByTestId("mcp-editor-url")) as HTMLInputElement;
    fireEvent.input(secondUrlInput, { target: { value: "https://second.example.com/mcp" } });
    flush();
    fireEvent.click(screen.getByTestId("mcp-save-connection-docs"));
    flush();
    await waitFor(() => expect(updateMcpProvider).toHaveBeenCalledTimes(2));

    // Second save finishes first with the newer URL.
    storedDocs = { ...initial, url: "https://second.example.com/mcp" };
    resolveSecond(storedDocs);
    await waitFor(() =>
      expect((screen.getByTestId("mcp-editor-url") as HTMLInputElement).value).toBe(
        "https://second.example.com/mcp",
      ),
    );

    // Late reply from the first save arrives afterward and must NOT revert the row.
    resolveFirst({ ...initial, url: "https://first.example.com/mcp" });
    await Promise.resolve();
    await Promise.resolve();
    flush();

    // Return to the list and reopen docs: the stored row must still hold the second URL.
    fireEvent.click(screen.getByTestId("mcp-back"));
    flush();
    fireEvent.click(await screen.findByTestId("mcp-provider-docs"));
    flush();
    expect(((await screen.findByTestId("mcp-editor-url")) as HTMLInputElement).value).toBe(
      "https://second.example.com/mcp",
    );
  });

  it("keeps the first save when a later overlapping save fails", async () => {
    let resolveFirst!: (provider: McpProvider) => void;
    let rejectSecond!: (err: Error) => void;
    const initial: McpProvider = {
      id: "docs",
      enabled: true,
      class: "web",
      transport: "http",
      url: "https://initial.example.com/mcp",
      tool_loading: "auto",
    };
    let storedDocs: McpProvider = initial;
    const updateMcpProvider = vi
      .fn()
      .mockImplementationOnce(
        () => new Promise<McpProvider>((resolve) => { resolveFirst = resolve; }),
      )
      .mockImplementationOnce(
        () => new Promise<McpProvider>((_, reject) => { rejectSecond = reject; }),
      );
    const listMcpProviders = vi.fn(async () => [storedDocs]);
    const client = mockClient({ listMcpProviders, updateMcpProvider });

    render(() => <McpSettingsPanel client={client as never} />);
    fireEvent.click(await screen.findByTestId("mcp-provider-docs"));
    flush();

    fireEvent.input(await screen.findByTestId("mcp-editor-url"), {
      target: { value: "https://first.example.com/mcp" },
    });
    flush();
    fireEvent.click(screen.getByTestId("mcp-save-connection-docs"));
    flush();
    await waitFor(() => expect(updateMcpProvider).toHaveBeenCalledTimes(1));

    fireEvent.click(screen.getByTestId("mcp-back"));
    flush();
    fireEvent.click(await screen.findByTestId("mcp-provider-docs"));
    flush();

    fireEvent.input(await screen.findByTestId("mcp-editor-url"), {
      target: { value: "https://second-fails.example.com/mcp" },
    });
    flush();
    fireEvent.click(screen.getByTestId("mcp-save-connection-docs"));
    flush();
    await waitFor(() => expect(updateMcpProvider).toHaveBeenCalledTimes(2));

    // Second save fails; then first save succeeds late and must be applied.
    rejectSecond(new Error("second save failed"));
    await Promise.resolve();
    await Promise.resolve();
    storedDocs = { ...initial, url: "https://first.example.com/mcp" };
    resolveFirst(storedDocs);
    await Promise.resolve();
    await Promise.resolve();
    flush();

    fireEvent.click(screen.getByTestId("mcp-back"));
    flush();
    fireEvent.click(await screen.findByTestId("mcp-provider-docs"));
    flush();
    await waitFor(() =>
      expect((screen.getByTestId("mcp-editor-url") as HTMLInputElement).value).toBe(
        "https://first.example.com/mcp",
      ),
    );
  });

  it("clears toggling state for the new project and keeps the updated row in the original project when switching projects mid-toggle", async () => {
    let resolveToggle!: (provider: McpProvider) => void;
    const proj1Row: McpProvider = {
      id: "docs",
      enabled: false,
      class: "local",
      transport: "http",
      url: "http://127.0.0.1:8765/mcp",
      tool_loading: "auto",
      source: "override",
    };
    const proj2Row: McpProvider = {
      id: "docs",
      enabled: false,
      class: "local",
      transport: "http",
      url: "http://127.0.0.1:8765/mcp",
      tool_loading: "auto",
      source: "override",
    };
    const listMcpProviders = vi
      .fn()
      .mockResolvedValueOnce([proj1Row])
      .mockResolvedValueOnce([proj2Row])
      .mockImplementationOnce(() => new Promise<McpProvider[]>(() => undefined));
    const updateMcpProvider = vi.fn(
      () => new Promise<McpProvider>((resolve) => { resolveToggle = resolve; }),
    );
    const client = mockClient({ listMcpProviders, updateMcpProvider });
    const [activeProject, setActiveProject] = createSignal("proj-1");

    render(() => (
      <McpSettingsPanel
        client={client as never}
        alwaysProjectScope
        projectId={activeProject()}
      />
    ));

    fireEvent.click(await screen.findByTestId("mcp-provider-docs"));
    flush();
    fireEvent.click(await screen.findByTestId("mcp-enable-docs"));
    flush();
    await waitFor(() => expect(updateMcpProvider).toHaveBeenCalledTimes(1));

    // Switch to proj-2 while the proj-1 toggle is still in flight.
    flush(() => setActiveProject("proj-2"));
    await waitFor(() => expect(listMcpProviders).toHaveBeenCalledWith("proj-2"));
    fireEvent.click(await screen.findByTestId("mcp-provider-docs"));
    flush();

    // Toggle finishes for proj-1: proj-2's toggle must become usable, and switching back to proj-1 must show enabled=true.
    resolveToggle({ ...proj1Row, enabled: true });
    await waitFor(() =>
      expect((screen.getByTestId("mcp-enable-docs") as HTMLInputElement).disabled).toBe(false),
    );

    flush(() => setActiveProject("proj-1"));
    await waitFor(() =>
      expect((screen.getByTestId("mcp-enable-docs") as HTMLInputElement).checked).toBe(true),
    );
  });

  it("preserves a toggle value when an earlier connection save resolves late and reconciles overlapping saves", async () => {
    let resolveSave!: (provider: McpProvider) => void;
    let resolveToggle!: (provider: McpProvider) => void;
    const initial: McpProvider = {
      id: "docs",
      enabled: false,
      class: "web",
      transport: "http",
      url: "https://initial.example.com/mcp",
      tool_loading: "auto",
    };
    let storedDocs: McpProvider = initial;
    const listMcpProviders = vi.fn(async () => [storedDocs]);
    const updateMcpProvider = vi
      .fn()
      .mockImplementationOnce(
        () => new Promise<McpProvider>((resolve) => { resolveSave = resolve; }),
      )
      .mockImplementationOnce(
        () => new Promise<McpProvider>((resolve) => { resolveToggle = resolve; }),
      );
    const client = mockClient({ listMcpProviders, updateMcpProvider });

    render(() => <McpSettingsPanel client={client as never} />);
    fireEvent.click(await screen.findByTestId("mcp-provider-docs"));
    flush();

    // Start connection save first.
    fireEvent.input(await screen.findByTestId("mcp-editor-url"), {
      target: { value: "https://updated.example.com/mcp" },
    });
    flush();
    fireEvent.click(screen.getByTestId("mcp-save-connection-docs"));
    flush();
    await waitFor(() => expect(updateMcpProvider).toHaveBeenCalledTimes(1));

    // Navigate back and reopen the provider so the enable toggle is usable while the save is still in flight.
    fireEvent.click(screen.getByTestId("mcp-back"));
    flush();
    fireEvent.click(await screen.findByTestId("mcp-provider-docs"));
    flush();
    const enableToggle = screen.getByTestId("mcp-enable-docs") as HTMLInputElement;
    expect(enableToggle.disabled).toBe(false);
    fireEvent.click(enableToggle);
    flush();
    await waitFor(() => expect(updateMcpProvider).toHaveBeenCalledTimes(2));

    // Toggle finishes first (enabled: true), then the earlier connection save returns late (enabled: false).
    storedDocs = { ...initial, url: "https://updated.example.com/mcp", enabled: true };
    resolveToggle({ ...initial, enabled: true });
    await waitFor(() =>
      expect((screen.getByTestId("mcp-enable-docs") as HTMLInputElement).checked).toBe(true),
    );

    resolveSave({ ...initial, url: "https://updated.example.com/mcp", enabled: false });
    await waitFor(() => expect(listMcpProviders).toHaveBeenCalledTimes(2));

    expect((screen.getByTestId("mcp-enable-docs") as HTMLInputElement).checked).toBe(true);
  });

  it("disables the enable checkbox while saving and restores it with the error after a failed save", async () => {
    let rejectSave!: (err: Error) => void;
    const initial: McpProvider = {
      id: "docs",
      enabled: false,
      class: "web",
      transport: "http",
      url: "https://initial.example.com/mcp",
      tool_loading: "auto",
    };
    const listMcpProviders = vi.fn(async () => [initial]);
    const updateMcpProvider = vi
      .fn()
      .mockImplementationOnce(
        () => new Promise<McpProvider>((_, reject) => { rejectSave = reject; }),
      )
      .mockResolvedValueOnce({ ...initial, enabled: true });
    const client = mockClient({ listMcpProviders, updateMcpProvider });

    render(() => <McpSettingsPanel client={client as never} />);
    fireEvent.click(await screen.findByTestId("mcp-provider-docs"));
    flush();

    fireEvent.input(await screen.findByTestId("mcp-editor-url"), {
      target: { value: "https://broken.example.com/mcp" },
    });
    flush();
    fireEvent.click(screen.getByTestId("mcp-save-connection-docs"));
    flush();
    await waitFor(() => expect(updateMcpProvider).toHaveBeenCalledTimes(1));

    // While saving, the checkbox is disabled.
    expect((screen.getByTestId("mcp-enable-docs") as HTMLInputElement).disabled).toBe(true);

    // After a failed save, the error is shown and the checkbox is usable again.
    rejectSave(new LycaonApiError("connection save rejected", 500, "internal_error"));
    await waitFor(() =>
      expect(screen.getByTestId("mcp-connection-error").textContent).toBeTruthy(),
    );
    const enableToggle = screen.getByTestId("mcp-enable-docs") as HTMLInputElement;
    expect(enableToggle.disabled).toBe(false);
    fireEvent.click(enableToggle);
    flush();
    await waitFor(() => expect(updateMcpProvider).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(enableToggle.checked).toBe(true));
  });

  it("surfaces a failed connection save with the provider name after going back without leaking onto another provider card", async () => {
    let rejectSave!: (err: Error) => void;
    const docs: McpProvider = {
      id: "docs",
      enabled: false,
      class: "web",
      transport: "http",
      url: "https://initial.example.com/mcp",
      tool_loading: "auto",
    };
    const other: McpProvider = {
      id: "other",
      enabled: true,
      class: "web",
      transport: "http",
      url: "https://other.example.com/mcp",
      tool_loading: "auto",
    };
    const listMcpProviders = vi.fn(async () => [docs, other]);
    const updateMcpProvider = vi
      .fn()
      .mockImplementationOnce(
        () => new Promise<McpProvider>((_, reject) => { rejectSave = reject; }),
      );
    const client = mockClient({ listMcpProviders, updateMcpProvider });

    render(() => <McpSettingsPanel client={client as never} />);
    fireEvent.click(await screen.findByTestId("mcp-provider-docs"));
    flush();

    fireEvent.input(await screen.findByTestId("mcp-editor-url"), {
      target: { value: "https://failing.example.com/mcp" },
    });
    flush();
    fireEvent.click(screen.getByTestId("mcp-save-connection-docs"));
    flush();
    await waitFor(() => expect(updateMcpProvider).toHaveBeenCalledTimes(1));

    // User navigates back to the list before the save rejects.
    fireEvent.click(screen.getByTestId("mcp-back"));
    flush();

    rejectSave(new LycaonApiError("connection save rejected", 500, "internal_error"));
    await waitFor(() => {
      const text = screen.getByTestId("mcp-load-error").textContent ?? "";
      expect(text).toContain("docs");
      expect(text).toContain("connection save rejected");
    });

    // Control: another provider's card shows no connection error of its own.
    fireEvent.click(screen.getByTestId("mcp-provider-other"));
    flush();
    expect(screen.queryByTestId("mcp-connection-error")).toBeNull();
  });

  it("surfaces a failed connection save even when the draft was edited while saving", async () => {
    let rejectSave!: (err: Error) => void;
    const docs: McpProvider = {
      id: "docs",
      enabled: false,
      class: "web",
      transport: "http",
      url: "https://initial.example.com/mcp",
      tool_loading: "auto",
    };
    const listMcpProviders = vi.fn(async () => [docs]);
    const updateMcpProvider = vi
      .fn()
      .mockImplementationOnce(
        () => new Promise<McpProvider>((_, reject) => { rejectSave = reject; }),
      );
    const client = mockClient({ listMcpProviders, updateMcpProvider });

    render(() => <McpSettingsPanel client={client as never} />);
    fireEvent.click(await screen.findByTestId("mcp-provider-docs"));
    flush();

    const urlInput = (await screen.findByTestId("mcp-editor-url")) as HTMLInputElement;
    fireEvent.input(urlInput, { target: { value: "https://first-edit.example.com/mcp" } });
    flush();
    fireEvent.click(screen.getByTestId("mcp-save-connection-docs"));
    flush();
    await waitFor(() => expect(updateMcpProvider).toHaveBeenCalledTimes(1));

    // Edit the draft while the save is still in flight, bumping draftEpoch.
    fireEvent.input(urlInput, { target: { value: "https://second-edit.example.com/mcp" } });
    flush();

    rejectSave(new LycaonApiError("save failed mid-edit", 500, "internal_error"));
    await waitFor(() => {
      const text = screen.getByTestId("mcp-load-error").textContent ?? "";
      expect(text).toContain("docs");
      expect(text).toContain("save failed mid-edit");
    });
    expect(urlInput.value).toBe("https://second-edit.example.com/mcp");
  });

  it("ignores a stale reconciliation list read overtaken by a newer toggle", async () => {
    let resolveSaveA!: (provider: McpProvider) => void;
    let resolveSaveB!: (provider: McpProvider) => void;
    let resolveStaleReconcile!: (rows: McpProvider[]) => void;
    let resolveToggle!: (provider: McpProvider) => void;
    const initial: McpProvider = {
      id: "docs",
      enabled: false,
      class: "web",
      transport: "http",
      url: "https://initial.example.com/mcp",
      tool_loading: "auto",
    };
    const afterB: McpProvider = { ...initial, url: "https://second.example.com/mcp", enabled: false };
    const afterToggle: McpProvider = { ...afterB, enabled: true };
    const listMcpProviders = vi
      .fn()
      .mockResolvedValueOnce([initial])
      .mockImplementationOnce(
        () => new Promise<McpProvider[]>((resolve) => { resolveStaleReconcile = resolve; }),
      )
      .mockResolvedValue([afterToggle]);
    const updateMcpProvider = vi
      .fn()
      .mockImplementationOnce(
        () => new Promise<McpProvider>((resolve) => { resolveSaveA = resolve; }),
      )
      .mockImplementationOnce(
        () => new Promise<McpProvider>((resolve) => { resolveSaveB = resolve; }),
      )
      .mockImplementationOnce(
        () => new Promise<McpProvider>((resolve) => { resolveToggle = resolve; }),
      );
    const client = mockClient({ listMcpProviders, updateMcpProvider });

    render(() => <McpSettingsPanel client={client as never} />);
    fireEvent.click(await screen.findByTestId("mcp-provider-docs"));
    flush();

    // Overlap two connection saves so a reconciliation list read starts when both settle.
    fireEvent.input(await screen.findByTestId("mcp-editor-url"), {
      target: { value: "https://first.example.com/mcp" },
    });
    flush();
    fireEvent.click(screen.getByTestId("mcp-save-connection-docs"));
    flush();
    await waitFor(() => expect(updateMcpProvider).toHaveBeenCalledTimes(1));

    fireEvent.click(screen.getByTestId("mcp-back"));
    flush();
    fireEvent.click(await screen.findByTestId("mcp-provider-docs"));
    flush();

    fireEvent.input(await screen.findByTestId("mcp-editor-url"), {
      target: { value: "https://second.example.com/mcp" },
    });
    flush();
    fireEvent.click(screen.getByTestId("mcp-save-connection-docs"));
    flush();
    await waitFor(() => expect(updateMcpProvider).toHaveBeenCalledTimes(2));

    resolveSaveB(afterB);
    resolveSaveA({ ...initial, url: "https://first.example.com/mcp", enabled: false });
    await waitFor(() => expect(listMcpProviders).toHaveBeenCalledTimes(2));

    // While the reconciliation read is held open, toggle enabled -> true and resolve it.
    fireEvent.click(screen.getByTestId("mcp-enable-docs"));
    flush();
    await waitFor(() => expect(updateMcpProvider).toHaveBeenCalledTimes(3));
    resolveToggle(afterToggle);
    await waitFor(() =>
      expect((screen.getByTestId("mcp-enable-docs") as HTMLInputElement).checked).toBe(true),
    );

    // Release the stale reconciliation list (enabled: false); the toggle's newer value must remain.
    resolveStaleReconcile([afterB]);
    await Promise.resolve();
    await Promise.resolve();
    flush();

    expect((screen.getByTestId("mcp-enable-docs") as HTMLInputElement).checked).toBe(true);
  });

  it("does not show a deleted provider again when an earlier reconciliation read answers late", async () => {
    const docs: McpProvider = {
      id: "docs", enabled: false, class: "web", transport: "http",
      url: "https://initial.example.com/mcp", tool_loading: "auto",
    };
    const other: McpProvider = { ...docs, id: "other", url: "https://other.example.com/mcp" };
    const saves: Array<(provider: McpProvider) => void> = [];
    let answerStaleRead!: (rows: McpProvider[]) => void;
    const listMcpProviders = vi.fn()
      .mockResolvedValueOnce([docs, other])
      .mockImplementationOnce(
        () => new Promise<McpProvider[]>((resolve) => { answerStaleRead = resolve; }),
      )
      .mockResolvedValue([other]);
    const updateMcpProvider = vi.fn(
      () => new Promise<McpProvider>((resolve) => { saves.push(resolve); }),
    );
    const deleteMcpProvider = vi.fn(async () => undefined);
    const client = mockClient({ listMcpProviders, updateMcpProvider, deleteMcpProvider });
    render(() => <McpSettingsPanel client={client as never} />);

    // Two overlapping saves make the panel read the list again once both have settled.
    for (const url of ["https://first.example.com/mcp", "https://second.example.com/mcp"]) {
      fireEvent.click(await screen.findByTestId("mcp-provider-docs"));
      flush();
      fireEvent.input(await screen.findByTestId("mcp-editor-url"), { target: { value: url } });
      flush();
      fireEvent.click(screen.getByTestId("mcp-save-connection-docs"));
      flush();
      fireEvent.click(screen.getByTestId("mcp-back"));
      flush();
    }
    await waitFor(() => expect(saves).toHaveLength(2));
    saves.forEach((settle) => settle({ ...docs, url: "https://second.example.com/mcp" }));
    await waitFor(() => expect(listMcpProviders).toHaveBeenCalledTimes(2));

    fireEvent.click(await screen.findByTestId("mcp-provider-docs"));
    flush();
    fireEvent.click(await screen.findByTestId("mcp-delete-provider-docs"));
    await waitFor(() => expect(deleteMcpProvider).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(listMcpProviders).toHaveBeenCalledTimes(3));
    await settled();
    const back = screen.queryByTestId("mcp-back");
    if (back) fireEvent.click(back);
    flush();
    await waitFor(() => expect(screen.queryByTestId("mcp-provider-docs")).toBeNull());

    answerStaleRead([docs, other]);
    await settled();
    expect(screen.queryByTestId("mcp-provider-docs")).toBeNull();
    expect(screen.getByTestId("mcp-provider-other")).toBeTruthy();
  });

  it("ignores a connection check that answers after its provider was deleted", async () => {
    const docs: McpProvider = {
      id: "docs", enabled: true, class: "web", transport: "http",
      url: "https://docs.example.com/mcp", tool_loading: "auto",
    };
    const other: McpProvider = { ...docs, id: "other", url: "https://other.example.com/mcp" };
    let answerCheck!: (rows: McpCheckRow[]) => void;
    const checkMcpProviders = vi.fn(
      () => new Promise<McpCheckRow[]>((resolve) => { answerCheck = resolve; }),
    );
    let rows = [docs, other];
    const listMcpProviders = vi.fn(async () => rows);
    const deleteMcpProvider = vi.fn(async () => { rows = [other]; });
    const client = mockClient({ listMcpProviders, checkMcpProviders, deleteMcpProvider });

    render(() => <McpSettingsPanel client={client as never} />);
    await screen.findByTestId("mcp-provider-docs");
    fireEvent.click(screen.getByTestId("mcp-test-connection"));
    flush();
    await waitFor(() => expect(checkMcpProviders).toHaveBeenCalledTimes(1));

    fireEvent.click(screen.getByTestId("mcp-provider-docs"));
    flush();
    fireEvent.click(await screen.findByTestId("mcp-delete-provider-docs"));
    await waitFor(() => expect(deleteMcpProvider).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(listMcpProviders).toHaveBeenCalledTimes(2));
    await settled();

    answerCheck([{ provider_id: "docs", status: "healthy" }]);
    await settled();
    // An accepted check reads the provider list again.
    expect(listMcpProviders).toHaveBeenCalledTimes(2);
  });

  it("clears a late save failure once a later save of that provider succeeds", async () => {
    const docs: McpProvider = {
      id: "docs", enabled: false, class: "web", transport: "http",
      url: "https://initial.example.com/mcp", tool_loading: "auto",
    };
    let rejectSave!: (err: Error) => void;
    const updateMcpProvider = vi.fn()
      .mockImplementationOnce(
        () => new Promise<McpProvider>((_, reject) => { rejectSave = reject; }),
      )
      .mockResolvedValueOnce({ ...docs, url: "https://second.example.com/mcp" });
    const client = mockClient({ listMcpProviders: vi.fn(async () => [docs]), updateMcpProvider });
    render(() => <McpSettingsPanel client={client as never} />);
    fireEvent.click(await screen.findByTestId("mcp-provider-docs"));
    flush();
    const url = (await screen.findByTestId("mcp-editor-url")) as HTMLInputElement;
    fireEvent.input(url, { target: { value: "https://first.example.com/mcp" } });
    flush();
    fireEvent.click(screen.getByTestId("mcp-save-connection-docs"));
    flush();
    await waitFor(() => expect(updateMcpProvider).toHaveBeenCalledTimes(1));
    fireEvent.input(url, { target: { value: "https://second.example.com/mcp" } });
    flush();
    rejectSave(new LycaonApiError("save failed mid-edit", 500, "internal_error"));
    await waitFor(() =>
      expect(screen.getByTestId("mcp-load-error").textContent).toContain("save failed mid-edit"));

    const save = screen.getByTestId("mcp-save-connection-docs") as HTMLButtonElement;
    await waitFor(() => expect(save.disabled).toBe(false));
    fireEvent.click(save);
    flush();
    await waitFor(() => expect(updateMcpProvider).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(screen.queryByTestId("mcp-load-error")).toBeNull());
  });
});
