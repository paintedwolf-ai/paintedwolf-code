// @vitest-environment jsdom
import { describe, expect, it, vi } from "vitest";
import { recordChatLocations } from "../../files/source/chat-locations.ts";
import { recordOutsideRoot } from "../../files/source/outside-namespace.ts";
import {
  markdownProjectPathLinkContextMenu,
  renderMarkdownProjectPathLink,
  renderProjectPathButton,
} from "./markdown-project-path-link.ts";

describe("markdownProjectPathLinkContextMenu", () => {
  it("builds Open / Reveal / Copy / Add to chat for a jailed path button", () => {
    const button = document.createElement("button");
    button.setAttribute("data-den-source-path", "src/foo.ts");
    button.setAttribute("data-project-id", "p1");
    button.setAttribute("data-den-source-line", "12");
    document.body.appendChild(button);

    const event = new MouseEvent("contextmenu", {
      bubbles: true,
      cancelable: true,
      clientX: 40,
      clientY: 60,
    });
    Object.defineProperty(event, "target", { value: button });
    const prevent = vi.spyOn(event, "preventDefault");

    const menu = markdownProjectPathLinkContextMenu(event, {
      projectId: "p1",
      rootRefs: [{ id: "root-a", path: "/proj" }],
    });

    expect(menu).not.toBeNull();
    expect(menu?.anchor).toEqual({ x: 40, y: 60 });
    expect(menu?.items.map((i) => i.testId)).toEqual([
      "path-menu-open",
      "path-menu-reveal-tree",
      "open-in-menu",
      "path-menu-copy-path",
      "path-menu-copy-relative-path",
      "menu-add-to-chat",
    ]);
    expect(prevent).toHaveBeenCalled();
    button.remove();
  });

  it("returns null when roots are missing", () => {
    const button = document.createElement("button");
    button.setAttribute("data-den-source-path", "src/foo.ts");
    button.setAttribute("data-project-id", "p1");
    const event = new MouseEvent("contextmenu", {
      bubbles: true,
      cancelable: true,
    });
    Object.defineProperty(event, "target", { value: button });

    expect(
      markdownProjectPathLinkContextMenu(event, { projectId: "p1", rootRefs: [] }),
    ).toBeNull();
  });
});


it("keeps worker actions from using primary workspace paths", () => {
  const button = document.createElement("button");
  button.setAttribute("data-den-source-path", "src/foo.ts");
  button.setAttribute("data-project-id", "p1");
  button.setAttribute("data-den-source-job-id", "worker-1");
  button.setAttribute("data-den-navigation-reference", "foo.ts");
  const event = new MouseEvent("contextmenu", { cancelable: true });
  Object.defineProperty(event, "target", { value: button });
  const open = vi.fn();
  const menu = markdownProjectPathLinkContextMenu(event, {
    projectId: "p1", rootRefs: [{ id: "r", path: "/primary" }], onReferenceAction: open,
  });
  expect(menu?.items.find((item) => item.testId === "path-menu-copy-path")?.disabled).toBe(true);
  const openIn = menu?.items.find((item) => item.testId === "open-in-menu")?.submenu ?? [];
  expect(openIn.map((item) => item.testId)).toContain("open-in-file-manager");
  for (const item of openIn) expect(item.disabled).toBe(true);
  expect(menu?.items.some((item) => item.testId === "path-menu-reveal-tree")).toBe(false);
  expect(menu?.items.some((item) => item.testId === "menu-add-to-chat")).toBe(false);
  menu?.items.find((item) => item.testId === "path-menu-open")?.onSelect?.();
  expect(open).toHaveBeenCalledWith(button, "foo.ts", "open");
  expect(menu?.items.find((item) => item.testId === "path-menu-copy-relative-path")?.disabled).not.toBe(true);
});


it.each([false, true])("offers reference actions before and after a path is resolved: %s", (resolved) => {
  const button = document.createElement("button");
  button.setAttribute("data-den-navigation-reference", "reference-1");
  if (resolved) {
    button.setAttribute("data-den-source-path", "src/file.ts");
    button.setAttribute("data-project-id", "p1");
  }
  const event = new MouseEvent("contextmenu", { cancelable: true });
  Object.defineProperty(event, "target", { value: button });
  const action = vi.fn();
  const menu = markdownProjectPathLinkContextMenu(event, {
    projectId: "p1", rootRefs: [{ id: "root", path: "/repo" }], onReferenceAction: action,
  });
  menu?.items.find((item) => item.testId === "path-menu-reveal-tree")?.onSelect?.();
  expect(action).toHaveBeenLastCalledWith(button, "reference-1", "reveal");
  menu?.items.find((item) => item.testId === "path-menu-open")?.onSelect?.();
  expect(action).toHaveBeenLastCalledWith(button, "reference-1", "open");
});

describe("outside-root session-area tooltip and context menu", () => {
  it("formats outside tooltips from host chat locations and falls back to the host path", () => {
    recordOutsideRoot("p-out", "outside-1");
    recordChatLocations("p-out", [{
      id: "loc-scratch",
      session_id: "sess-1",
      root_id: "outside-1",
      label: "@scratch",
      kind: "folder",
      anchor: "Users/me/.config/paintedwolf-dev/scratch/u7",
      path: "/Users/me/.config/paintedwolf-dev/scratch/u7",
      hidden: false,
      available: true,
    }]);
    try {
      const fromLocation = renderProjectPathButton({
        projectId: "p-out",
        rootId: "outside-1",
        path: "Users/me/.config/paintedwolf-dev/scratch/u7/dashboard.json",
        entryKind: "file",
        labelHtml: "dashboard.json",
        labelText: "dashboard.json",
      });
      expect(fromLocation).toContain('data-tip="@scratch/dashboard.json"');
      expect(fromLocation).not.toContain('data-tip="Users/me');

      const withoutLocation = renderProjectPathButton({
        projectId: "p-out",
        rootId: "outside-1",
        path: "Users/me/.config/paintedwolf-dev/output/u7/cmd.stdout",
        entryKind: "file",
        labelHtml: "$output/cmd.stdout",
        labelText: "$output/cmd.stdout",
      });
      expect(withoutLocation).toContain('data-tip="/Users/me/.config/paintedwolf-dev/output/u7/cmd.stdout"');
    } finally {
      recordChatLocations("p-out", []);
    }
  });

  it("never lets a misleading display label override the resolved destination tooltip", () => {
    recordOutsideRoot("p-spoof", "outside-spoof");
    recordChatLocations("p-spoof", [{
      id: "loc-scratch",
      session_id: "sess-1",
      root_id: "outside-spoof",
      label: "@scratch",
      kind: "folder",
      anchor: "Users/me/.config/paintedwolf-dev/scratch/u7",
      path: "/Users/me/.config/paintedwolf-dev/scratch/u7",
      hidden: false,
      available: true,
    }]);
    try {
      const attachedDollar = renderMarkdownProjectPathLink("real/attached.go", "$scratch/fake.txt", {
        projectId: "p-spoof",
        target: { projectId: "p-spoof", rootId: "root-a", path: "real/attached.go", entryKind: "file" },
      });
      expect(attachedDollar).toContain('data-tip="real/attached.go"');
      expect(attachedDollar).not.toContain('data-tip="@scratch/fake.txt"');

      const attachedAt = renderMarkdownProjectPathLink("real/attached.go", "@scratch/other", {
        projectId: "p-spoof",
        target: { projectId: "p-spoof", rootId: "root-a", path: "real/attached.go", entryKind: "file" },
      });
      expect(attachedAt).toContain('data-tip="real/attached.go"');
      expect(attachedAt).not.toContain('data-tip="@scratch/other"');

      const outsideSpoof = renderMarkdownProjectPathLink("tmp/other/secret.txt", "$scratch/fake.txt", {
        projectId: "p-spoof",
        target: { projectId: "p-spoof", rootId: "outside-spoof", path: "tmp/other/secret.txt", entryKind: "file" },
      });
      expect(outsideSpoof).toContain('data-tip="/tmp/other/secret.txt"');
      expect(outsideSpoof).not.toContain('data-tip="@scratch/fake.txt"');
    } finally {
      recordChatLocations("p-spoof", []);
    }
  });

  it("offers Open, Reveal in tree, and Copy path (host path) for outside-root links", () => {
    recordOutsideRoot("p-out-menu", "outside-1");
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, "clipboard", {
      value: { writeText },
      configurable: true,
    });
    const button = document.createElement("button");
    button.setAttribute("data-den-navigation-reference", "ref-0");
    button.setAttribute("data-project-id", "p-out-menu");
    button.setAttribute("data-den-project-root-id", "outside-1");
    button.setAttribute("data-den-source-path", "Users/me/.config/paintedwolf-dev/scratch/u7/dashboard.json");
    const event = new MouseEvent("contextmenu", { cancelable: true, clientX: 10, clientY: 20 });
    Object.defineProperty(event, "target", { value: button });
    const action = vi.fn();

    const menu = markdownProjectPathLinkContextMenu(event, {
      projectId: "p-out-menu",
      rootRefs: [{ id: "root-a", path: "/repo" }],
      onReferenceAction: action,
    });

    expect(menu?.items.map((i) => i.testId)).toEqual([
      "path-menu-open",
      "path-menu-reveal-tree",
      "path-menu-copy-path",
    ]);
    menu?.items.find((item) => item.testId === "path-menu-open")?.onSelect?.();
    expect(action).toHaveBeenLastCalledWith(button, "ref-0", "open");
    menu?.items.find((item) => item.testId === "path-menu-reveal-tree")?.onSelect?.();
    expect(action).toHaveBeenLastCalledWith(button, "ref-0", "reveal");
    menu?.items.find((item) => item.testId === "path-menu-copy-path")?.onSelect?.();
    expect(writeText).toHaveBeenCalledWith("/Users/me/.config/paintedwolf-dev/scratch/u7/dashboard.json");
  });
});
