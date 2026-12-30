import { readFileSync } from "node:fs";
import { join } from "node:path";
import { createSignal, flush } from "solid-js";
import { fireEvent, render } from "@solidjs/testing-library";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { parse } from "yaml";
import type { ActionDescriptor } from "../../api/types.ts";
import type { ToolPartView } from "../../chat/tool/tool-part-model.ts";
import { ToolContentProvider } from "../../chat/tool/tool-content.tsx";
import { CHAT_ATTACHMENT_DRAG_TYPE } from "../../chat/composer/chat-attachment-drag.ts";
import { ActionLinks } from "./ActionLinks.tsx";

const openSourceLocation = vi.hoisted(() => vi.fn());
vi.mock("../../platform/navigation/open-source.ts", async (importOriginal) => ({
  ...await importOriginal<typeof import("../../platform/navigation/open-source.ts")>(), openSourceLocation,
}));
vi.mock("../../platform/connection/app-connection.ts", () => ({ getLycaonClient: () => null }));

type CatalogTool = { path_entry?: "file" | "folder" };
const catalog = parse(readFileSync(join(import.meta.dirname, "../../../../lycaon/config/packs/painted-wolf/platform/tools/tool-presentation.yaml"), "utf8")) as { tools: Record<string, CatalogTool> };

const action: ActionDescriptor = { label: "Action", status: "done", ran: { text: "docs.v2", noun: "path" }, facts: [], row: [], links: [], opener: { kind: "file", path: "@r/docs.v2" } };
const rootRefs = [{ id: "r", path: "/repo", label: "r" }];

function part(tool: string, sourceLocations?: ToolPartView["sourceLocations"]): ToolPartView {
  return { id: "row", toolCallId: "call", assistantMessageId: "a", messageId: "m", tool, kind: "generic", status: "completed", args: {}, output: "{}", sourceLocations };
}

function clickOpener(container: HTMLElement) {
  fireEvent.click(container.querySelector('[data-testid="action-opener"] [data-testid="source-path-link"]')!);
}

describe("ActionLinks file opener", () => {
  beforeEach(() => {
    openSourceLocation.mockReset();
    openSourceLocation.mockResolvedValue({ status: "opened-in-app" });
  });

  it.each(Object.entries(catalog.tools))("opens %s's path with the kind its presentation entry declares", (tool, entry) => {
    const { container } = render(() => <ActionLinks action={action} part={part(tool)} projectId="p" rootRefs={rootRefs} />);
    clickOpener(container);
    expect(openSourceLocation.mock.calls[0]![0]).toMatchObject({
      address: { kind: "exact", rootId: "r", path: "docs.v2" },
      entryKind: entry.path_entry ?? "unknown",
    });
  });

  it.each(["file", "folder"] as const)("opens a recorded location with the host's %s kind", (kind) => {
    const location = { project_id: "p", root_id: "r", path: "docs.v2", entry_kind: kind };
    const { container } = render(() => <ActionLinks action={action} part={part("undeclared_tool", [location])} projectId="p" rootRefs={rootRefs} />);
    clickOpener(container);
    expect(openSourceLocation.mock.calls[0]![0]).toMatchObject({
      address: { kind: "exact", rootId: "r", path: "docs.v2" },
      entryKind: kind,
    });
  });
});

describe("ActionLinks chat attachment drag payload", () => {
  it("transfers the revealed folded member's toolCallId and tool name instead of staying pinned to the lead part", () => {
    const member: ToolPartView = {
      id: "row-member",
      toolCallId: "call-member-2",
      assistantMessageId: "a",
      messageId: "m2",
      tool: "grep",
      kind: "generic",
      status: "completed",
      args: {},
      output: "{}",
    };
    const lead: ToolPartView = {
      id: "row-lead",
      toolCallId: "call-lead",
      assistantMessageId: "a",
      messageId: "m1",
      tool: "read_file",
      kind: "generic",
      status: "completed",
      args: {},
      output: "{}",
      foldMembers: [member],
    };

    const [revealedCallId, setRevealedCallId] = createSignal<string | undefined>(undefined);
    const { getByTestId } = render(() => (
      <ToolContentProvider
        value={{
          identity: () => ({ sessionId: "sess-1", messageId: "m1", toolCallId: "call-lead" }),
          output: () => undefined,
          args: () => undefined,
          revealedCallId,
          argsOffset: () => undefined,
          outputOffset: () => undefined,
        }}
      >
        <ActionLinks
          action={{ ...action, opener: undefined }}
          part={lead}
          projectId="proj-1"
          sessionId="sess-1"
        />
      </ToolContentProvider>
    ));

    const dragPayload = () => {
      const store = new Map<string, string>();
      const dataTransfer = {
        setData: (type: string, value: string) => store.set(type, value),
        getData: (type: string) => store.get(type) ?? "",
        effectAllowed: "none",
      };
      const nav = getByTestId("action-links");
      const event = new Event("dragstart", { bubbles: true, cancelable: true }) as DragEvent;
      Object.defineProperty(event, "dataTransfer", { value: dataTransfer });
      nav.dispatchEvent(event);
      return JSON.parse(store.get(CHAT_ATTACHMENT_DRAG_TYPE) ?? "null") as Record<string, unknown>;
    };

    expect(dragPayload()).toMatchObject({
      kind: "search-hit",
      hitKind: "tool",
      projectId: "proj-1",
      sessionId: "sess-1",
      sourceRef: "call-lead",
      name: "read_file",
    });

    flush(() => setRevealedCallId("call-member-2"));

    expect(dragPayload()).toMatchObject({
      kind: "search-hit",
      hitKind: "tool",
      projectId: "proj-1",
      sessionId: "sess-1",
      sourceRef: "call-member-2",
      name: "grep",
    });
  });
});
