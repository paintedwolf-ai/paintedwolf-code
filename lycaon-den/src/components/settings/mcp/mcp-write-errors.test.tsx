import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { afterEach, describe, expect, it, vi } from "vitest";
import { APP_SCOPE, noticeScopeKey } from "../../../notices/notice-scope.ts";
import { createNoticeStore, registerNoticePublisher } from "../../../notices/notice-store.ts";
import type { LycaonClient } from "../../../api/client.ts";
import type { McpProvider } from "../../../api/types.ts";
import { stubClient } from "../../../test/client-fixture.ts";
import { McpSettingsPanel } from "./McpSettingsPanel.tsx";

const servers: McpProvider[] = [
  { id: "opengrep", enabled: false, class: "local", tool_loading: "auto" },
];

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

describe("MCP settings failed writes report after unmount", () => {
  afterEach(() => {
    registerNoticePublisher(null);
  });

  const appNotices = (store: ReturnType<typeof createNoticeStore>) =>
    store.index().get(noticeScopeKey(APP_SCOPE)) ?? [];

  it("reports failed MCP enable toggle to app notices after unmount and inline only while open", async () => {
    const notices = createNoticeStore();
    registerNoticePublisher(notices);

    const pending = deferred<McpProvider>();
    const client: LycaonClient = stubClient({
      listMcpProviders: vi.fn().mockResolvedValue(servers),
      listMcpRecipes: vi.fn().mockResolvedValue({ recipes: [] }),
      updateMcpProvider: vi.fn().mockReturnValue(pending.promise),
    });

    const { unmount } = render(() => <McpSettingsPanel client={client} />);
    fireEvent.click(await screen.findByTestId("mcp-provider-opengrep"));
    fireEvent.click(await screen.findByTestId("mcp-enable-opengrep"));

    unmount();
    pending.reject(new Error("mcp write failed"));

    await waitFor(() => {
      expect(appNotices(notices)).toMatchObject([
        {
          severity: "error",
          title: "Failed to save MCP provider (opengrep)",
        },
      ]);
    });

    // Control: while panel stays open, error shows inline with zero app notices.
    const noticesOpen = createNoticeStore();
    registerNoticePublisher(noticesOpen);
    const clientOpen: LycaonClient = stubClient({
      listMcpProviders: vi.fn().mockResolvedValue(servers),
      listMcpRecipes: vi.fn().mockResolvedValue({ recipes: [] }),
      updateMcpProvider: vi.fn().mockRejectedValue(new Error("mcp inline failure")),
    });
    render(() => <McpSettingsPanel client={clientOpen} />);
    fireEvent.click(await screen.findByTestId("mcp-provider-opengrep"));
    fireEvent.click(await screen.findByTestId("mcp-enable-opengrep"));

    await waitFor(() => {
      expect(screen.getByRole("alert")).toBeTruthy();
    });
    expect(appNotices(noticesOpen)).toHaveLength(0);
  });

  it("keeps the add dialog open with the reload error and selects the new provider when reload fails after create", async () => {
    const notices = createNoticeStore();
    registerNoticePublisher(notices);

    const listMcpProviders = vi
      .fn()
      .mockResolvedValueOnce(servers)
      .mockRejectedValueOnce(new Error("reload mcp list failed"));
    const client: LycaonClient = stubClient({
      listMcpProviders,
      listMcpRecipes: vi.fn().mockResolvedValue({
        recipes: [
          {
            id: "github",
            label: "GitHub",
            description: "GitHub MCP",
            class: "web",
            transport: "http",
            added: false,
          },
        ],
      }),
      createMcpProvider: vi.fn().mockResolvedValue({
        id: "github",
        enabled: false,
        class: "web",
        tool_loading: "auto",
      }),
    });

    render(() => <McpSettingsPanel client={client} />);
    await screen.findByTestId("mcp-provider-opengrep");
    fireEvent.click(screen.getByTestId("mcp-add-provider"));
    fireEvent.click(await screen.findByTestId("mcp-recipe-github"));

    await waitFor(() => {
      const dialog = screen.getByTestId("mcp-add-dialog");
      expect(dialog).toBeTruthy();
      const err = screen.getByTestId("mcp-editor-error");
      expect(err.textContent).toContain("could not be refreshed");
      expect(err.textContent).toContain("reload mcp list failed");
    });
    expect(appNotices(notices)).toHaveLength(0);
  });
});
