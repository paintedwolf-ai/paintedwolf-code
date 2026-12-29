// @vitest-environment jsdom
import { forceParsing, indentUnit } from "@codemirror/language";
import { EditorState } from "@codemirror/state";
import { EditorView } from "@codemirror/view";
import { describe, expect, it } from "vitest";
import { languageExtensionForPath } from "../editor/codemirror-lang.ts";
import { createPrettyExtension } from "./pretty-layout.ts";
import { prettyLayoutDecorations } from "./pretty-view.ts";

const mdExtensions = [
  indentUnit.of("  "),
  languageExtensionForPath("README.md")!,
  createPrettyExtension({ enabled: true, path: "README.md" }),
];

/** A fenced plan lays out once the parse covers the document, as it does in a live view. */
function parsedState(doc: string): EditorState {
  const view = new EditorView({ state: EditorState.create({ doc, extensions: mdExtensions }) });
  try {
    expect(forceParsing(view, doc.length, 5_000)).toBe(true);
    return view.state;
  } finally {
    view.destroy();
  }
}

function breakCount(state: EditorState, from = 0, to = state.doc.length): number {
  let count = 0;
  state.facet(prettyLayoutDecorations).between(from, to, (start, end, value) => {
    if (start === end && value.spec.widget) count += 1;
  });
  return count;
}

describe("Markdown fenced code improvements", () => {
  it("lays out blockquoted and 6-space list-indented fences", () => {
    const firstBody = '> {"a":1,"b":{"c":2,"d":[3,4]}}';
    const secondBody =
      "      const config = { alpha: compute(firstArgument, secondArgument, thirdArgument, fourthArgument), beta: [10, 20, 30, 40, 50, 60], gamma: { nestedFlag: true, retryLimit: 99, label: 'demo' }, delta: combine(fifthArgument, sixthArgument, seventhArgument) };";
    const doc = [
      "> ```json",
      firstBody,
      "> ```",
      "",
      "- item",
      "      ```ts",
      secondBody,
      "      ```",
    ].join("\n");
    const state = parsedState(doc);
    const firstFrom = doc.indexOf(firstBody);
    const secondFrom = doc.indexOf(secondBody);
    expect(breakCount(state, firstFrom, firstFrom + firstBody.length)).toBeGreaterThan(0);
    expect(breakCount(state, secondFrom, secondFrom + secondBody.length)).toBeGreaterThan(0);
  });

  it("lays out JSON containers inside unlabelled fences while leaving prose fences untouched", () => {
    const jsonDoc = ["```", '{"a":1,"b":{"c":2}}', "```"].join("\n");
    const jsonState = parsedState(jsonDoc);
    expect(breakCount(jsonState)).toBeGreaterThan(0);

    const proseDoc = ["```", "+---+   +---+", "| A |-->| B |", "+---+   +---+", "```"].join("\n");
    const proseState = parsedState(proseDoc);
    expect(breakCount(proseState)).toBe(0);
  });
});
