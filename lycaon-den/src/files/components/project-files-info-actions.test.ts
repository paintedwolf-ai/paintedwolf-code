import { describe, expect, it, vi } from "vitest";
import { filePathActionItems } from "./project-files-info-actions.ts";
import { resetHostIdentityForTest } from "../../platform/connection/host-identity.ts";
import { testHostInfo } from "../../platform/connection/host-identity-test.ts";

describe("shared file actions", () => {
  it.each(["files-image", "files-info"])("offers destination and path actions for %s", (prefix) => {
    const handlers = { openIn: { projectId: "attached", absolutePath: "/repo/image.png", projectRoots: ["/repo"], entryKind: "file" as const },
      copyPath: vi.fn(), copyRelativePath: vi.fn(), addToChat: vi.fn() };
    const items = filePathActionItems(handlers, prefix);
    expect(items[0]?.submenu?.map((item) => item.testId)).toEqual(["open-in-file-manager", "open-in-editor", "open-in-browser", "open-in-default-application"]);

    // Choose one menu item at a time and verify only its own handler runs.
    items.find((item) => item.testId === `${prefix}-copy-path`)?.onSelect?.();
    expect(handlers.copyPath).toHaveBeenCalledTimes(1);
    expect(handlers.copyRelativePath).not.toHaveBeenCalled();
    expect(handlers.addToChat).not.toHaveBeenCalled();

    items.find((item) => item.testId === `${prefix}-copy-relative-path`)?.onSelect?.();
    expect(handlers.copyPath).toHaveBeenCalledTimes(1);
    expect(handlers.copyRelativePath).toHaveBeenCalledTimes(1);
    expect(handlers.addToChat).not.toHaveBeenCalled();

    items.find((item) => item.testId === `${prefix}-add-to-chat`)?.onSelect?.();
    expect(handlers.copyPath).toHaveBeenCalledTimes(1);
    expect(handlers.copyRelativePath).toHaveBeenCalledTimes(1);
    expect(handlers.addToChat).toHaveBeenCalledTimes(1);
  });
  it("omits local destinations when the host does not share the device", () => {
    resetHostIdentityForTest(testHostInfo({ capabilities: [] }));
    const items = filePathActionItems({ openIn: { absolutePath: "/repo/a", projectRoots: ["/repo"], entryKind: "file" }, copyPath: vi.fn(), addToChat: vi.fn() }, "files-info");
    expect(items.map((item) => item.testId)).toEqual(["files-info-copy-path", "files-info-add-to-chat"]);
  });
});
