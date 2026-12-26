import { readFileSync } from "node:fs";
import { join } from "node:path";
import { fireEvent, render } from "@solidjs/testing-library";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { parse } from "yaml";
import type { ActionDescriptor } from "../../api/types.ts";
import type { ToolPartView } from "../../chat/tool/tool-part-model.ts";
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
