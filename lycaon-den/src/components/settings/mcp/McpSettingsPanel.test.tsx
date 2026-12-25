import { flush } from "solid-js";
import { assertNamedControl } from "../../../test/controls.ts";
import { describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { McpSettingsPanel } from "./McpSettingsPanel.tsx";
import type { McpCheckRow, McpProvider, McpSignInOutcome } from "../../../api/types.ts";
import { LycaonApiError } from "../../../api/http.ts";
import { MCP_SETTINGS_COPY } from "../../../settings/mcp/mcp-settings-copy.ts";

const confirmAndOpenExternalLink = vi.hoisted(() =>
  vi.fn().mockResolvedValue(true),
);
vi.mock("../../../platform/desktop/external-link.ts", () => ({
  confirmAndOpenExternalLink,
}));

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
      startMcpOAuth: vi.fn().mockResolvedValue({ authorize_url: "", attempt_id: "0198f3a4-0000-7000-8000-000000000001", state: "attempt-1" }),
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
      startMcpOAuth: vi.fn().mockResolvedValue({ authorize_url: "", attempt_id: "0198f3a4-0000-7000-8000-000000000001", state: "attempt-retry" }),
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

  describe("the sign-in dialog follows the outcome the host recorded", () => {
    const attempt = "0198f3a4-0000-7000-8000-000000000001";
    const row = (signIn?: McpProvider["sign_in"]): McpProvider => ({
      id: "remote", enabled: true, class: "web", tool_loading: "auto",
      transport: "http", status: "needs_auth", signed_in: false, sign_in: signIn,
    });
    const notice = { title: "Ended", message: "Why it ended." };
    const outcomes: Record<McpSignInOutcome, "waits" | "closes" | "tells"> = {
      waiting: "waits", signed_in: "closes", canceled: "closes",
      declined: "tells", failed: "tells", not_redeemed: "tells", expired: "tells",
    };
    /** Opens the dialog and lets the host report `signIn` once. */
    const report = async (signIn: McpProvider["sign_in"]) => {
      const polls: (() => void)[] = [];
      const setInterval = window.setInterval.bind(window);
      const spy = vi.spyOn(window, "setInterval").mockImplementation(((run: () => void, ms?: number) => {
        if (ms !== 1500) return setInterval(run, ms);
        polls.push(run);
        return 0;
      }) as typeof window.setInterval);
      const startMcpOAuth = vi.fn().mockResolvedValue({ authorize_url: "", state: "st", attempt_id: attempt });
      const listMcpProviders = vi.fn().mockResolvedValue([row()]);
      render(() => <McpSettingsPanel client={mockClient({ listMcpProviders, startMcpOAuth }) as never} />);
      fireEvent.click(await screen.findByTestId("mcp-provider-remote"));
      flush();
      fireEvent.click(await screen.findByTestId("mcp-oauth-signin-remote"));
      flush();
      await screen.findByTestId("mcp-oauth-waiting");
      await waitFor(() => expect(polls.length).toBeGreaterThan(0));
      const asked = listMcpProviders.mock.calls.length;
      listMcpProviders.mockResolvedValue([row(signIn)]);
      polls.at(-1)?.();
      await waitFor(() => expect(listMcpProviders.mock.calls.length).toBeGreaterThan(asked));
      await Promise.resolve();
      flush();
      spy.mockRestore();
      return startMcpOAuth;
    };

    it.each(Object.entries(outcomes))("%s: %s", async (outcome, does) => {
      const told = does === "tells" ? { code: "mcp_oauth_failed" as const, notice } : {};
      const startMcpOAuth = await report({ attempt_id: attempt, outcome: outcome as McpSignInOutcome, ...told });
      if (does === "waits") {
        expect(screen.getByTestId("mcp-oauth-waiting")).toBeTruthy();
        return;
      }
      if (does === "closes") {
        await waitFor(() => expect(screen.queryByTestId("mcp-oauth-complete-dialog")).toBeNull());
        return;
      }
      expect((await screen.findByTestId("mcp-oauth-ended")).textContent).toContain(notice.message);
      expect(screen.queryByTestId("mcp-oauth-waiting")).toBeNull();
      expect(screen.queryByTestId("mcp-oauth-manual")).toBeNull();
      fireEvent.click(screen.getByTestId("mcp-oauth-again"));
      flush();
      await screen.findByTestId("mcp-oauth-waiting");
      expect(startMcpOAuth).toHaveBeenCalledTimes(2);
    });

    it("closes when the host no longer knows the attempt", async () => {
      await report({ attempt_id: "0198f3a4-0000-7000-8000-000000000002", outcome: "waiting" });
      await waitFor(() => expect(screen.queryByTestId("mcp-oauth-complete-dialog")).toBeNull());
    });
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

  it("saves the sign-in addresses a person allows for a provider", async () => {
    const provider: McpProvider = {
      id: "remote", enabled: true, class: "web", tool_loading: "auto",
      transport: "http", url: "https://example.test/mcp", status: "needs_auth",
      sign_in_addresses: ["https://login.corp.example"],
    };
    const updateMcpProvider = vi.fn().mockResolvedValue(provider);
    const client = mockClient({
      listMcpProviders: vi.fn().mockResolvedValue([provider]),
      updateMcpProvider,
    });
    const { getByTestId } = render(() => <McpSettingsPanel client={client as never} />);
    await waitFor(() => expect(getByTestId("mcp-provider-remote")).toBeTruthy());
    fireEvent.click(getByTestId("mcp-provider-remote"));
    flush();
    const field = await waitFor(() => getByTestId("mcp-editor-sign-in-addresses") as HTMLTextAreaElement);
    expect(field.value).toBe("https://login.corp.example");
    fireEvent.input(field, { target: { value: "https://login.corp.example\nhttps://sso.corp.example\n" } });
    flush();
    fireEvent.click(getByTestId("mcp-save-connection-remote"));
    flush();
    await waitFor(() =>
      expect(updateMcpProvider).toHaveBeenCalledWith(
        "remote",
        expect.objectContaining({
          sign_in_addresses: ["https://login.corp.example", "https://sso.corp.example"],
        }),
        undefined,
      ),
    );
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
});
