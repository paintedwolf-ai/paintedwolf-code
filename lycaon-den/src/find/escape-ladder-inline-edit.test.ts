// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { flush } from "solid-js";
import { tryConsumeEscapeLadder } from "./escape-ladder.ts";
import {
  findController,
  openFind,
  registerFindableView,
  resetFindControllerForTests,
  setPrimaryFindableView,
} from "./find-controller.ts";
import {
  inlineEditOpen,
  openInlineEdit,
  resetInlineEditForTests,
} from "../components/source/inline-edit/inline-edit-controller.ts";

describe("inline edit dismisses before find", () => {
  beforeEach(() => {
    resetInlineEditForTests();
    resetFindControllerForTests();
  });

  afterEach(() => {
    resetInlineEditForTests();
    resetFindControllerForTests();
  });

  it("consumes Escape on the open inline-edit panel before the find bar", () => {
    const root = document.createElement("div");
    registerFindableView({
      id: "stub",
      rootEl: () => root,
      scrollMatchIntoView: () => {},
    });
    setPrimaryFindableView("stub");
    openFind();
    openInlineEdit({
      projectId: "p",
      rootId: "r",
      path: "a.go",
      bufferKey: "r:a.go",
      scope: { startLine: 1, endLine: 2, kind: "selection" },
      mode: { kind: "inline" },
      anchor: { top: 10, left: 10, width: 300 },
    });
    flush();

    expect(inlineEditOpen()).not.toBeNull();
    expect(findController.isOpen()).toBe(true);

    expect(tryConsumeEscapeLadder()).toBe(true);
    flush();
    expect(inlineEditOpen()).toBeNull();
    expect(findController.isOpen()).toBe(true);

    expect(tryConsumeEscapeLadder()).toBe(true);
    flush();
    expect(findController.isOpen()).toBe(false);

    expect(tryConsumeEscapeLadder()).toBe(false);
  });
});
