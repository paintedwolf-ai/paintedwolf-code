import { beforeEach, describe, expect, it } from "vitest";
import { render, screen } from "@solidjs/testing-library";
import { selectionCopyTextAtTarget } from "../../platform/interaction/text-edit-context.ts";
import { createAppStore } from "../../store/app-state.ts";
import type { ProjectRoot } from "../../api/types.ts";
import { ProjectFilesView } from "./ProjectFilesView.tsx";
import { resetProjectFilesForTests } from "../documents/project-files-buffer-lifecycle.ts";

const ROOTS: ProjectRoot[] = [
  {
    id: "r1",
    path: "/repo",
    label: "repo",
    is_primary: true,
    added_at: "2026-01-01T00:00:00Z",
    kind: "attached",
  },
];

describe("Files stage selection discipline", () => {
  it("does not offer Copy when chrome is right-clicked over a live selection", () => {
    const prose = document.createElement("p");
    prose.style.userSelect = "text";
    prose.textContent = "selected elsewhere";
    const chrome = document.createElement("div");
    chrome.className = "den-files-tree__row";
    chrome.style.userSelect = "none";
    chrome.textContent = "row";
    document.body.append(prose, chrome);
    const range = document.createRange();
    range.selectNodeContents(prose);
    window.getSelection()?.removeAllRanges();
    window.getSelection()?.addRange(range);
    expect(selectionCopyTextAtTarget(chrome)).toBeNull();
    prose.remove();
    chrome.remove();
  });
});

describe("ProjectFilesView stage chrome", () => {
  beforeEach(() => {
    resetProjectFilesForTests();
  });

  it("keeps Files controls inside the sidebar", () => {
    const appStore = createAppStore();
    render(() => (
      <ProjectFilesView
        projectId="p1"
        appStore={appStore}
        roots={ROOTS}
        client={null}
      />
    ));
    expect(document.querySelector(".den-browse-chrome__chips")).toBeNull();
    expect(document.querySelector(".den-browse-chrome")).toBeNull();
  });

  it("leaves routed-return chrome to the Shell titlebar", () => {
    const appStore = createAppStore();
    render(() => (
      <ProjectFilesView
        projectId="p1"
        appStore={appStore}
        roots={ROOTS}
        client={null}
      />
    ));
    expect(screen.queryByTestId("stage-back")).toBeNull();
    expect(document.querySelector(".den-files-stage-gutter")).toBeNull();
    expect(document.querySelector(".den-browse-chrome")).toBeNull();
  });
});
