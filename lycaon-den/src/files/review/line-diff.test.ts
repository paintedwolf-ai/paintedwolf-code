import { Text } from "@codemirror/state";
import { describe, expect, it } from "vitest";
import {
  changeHunkAtAfterLine,
  computeDiffHunks,
  hunkRestoreChange,
} from "./line-diff.ts";

const text = (value: string) => Text.of(value.split("\n"));

describe("line-diff", () => {
  it("bounds diff work for large unrelated files", () => {
    const before = Array.from({ length: 10_000 }, (_, i) => `before ${i}`).join("\n");
    const after = Array.from({ length: 10_000 }, (_, i) => `after ${i}`).join("\n");

    expect(computeDiffHunks(text(before), text(after)).some((row) => row.kind === "change")).toBe(true);
  });

  it("finds a change hunk by after line, including a pure deletion", () => {
    const hunks = computeDiffHunks(text("a\ngone\nc\n"), text("a\nc\n")).filter(
      (h) => h.kind === "change",
    );
    expect(changeHunkAtAfterLine(hunks, 1)?.kind).toBe("change");
    expect(changeHunkAtAfterLine(hunks, 0)).toBeNull();
  });

  it("puts back exactly the lines of the chosen hunk, for every pair of short texts", () => {
    const texts = ["", "a", "b", "a\n", "b\n", "\n"];
    const pieces = ["a", "b", "c", "d", ""];
    for (const x of pieces) for (const y of pieces) for (const z of pieces) {
      texts.push(`${x}\n${y}\n${z}`, `${x}\n${y}\nsame\nsame\nsame\n${z}\n`);
    }
    for (const before of texts) for (const after of texts) {
      for (const hunk of computeDiffHunks(text(before), text(after))) {
        if (hunk.kind !== "change") continue;
        const change = hunkRestoreChange(text(after), text(before), hunk);
        const got = after.slice(0, change.from) + change.insert.toString() + after.slice(change.to);
        const lines = after.split("\n");
        lines.splice(hunk.afterStart, hunk.afterEnd - hunk.afterStart, ...before.split("\n").slice(hunk.beforeStart, hunk.beforeEnd));
        expect({ before, after, hunk, got }).toEqual({ before, after, hunk, got: lines.join("\n") });
      }
      const only = computeDiffHunks(text(before), text(after)).filter((hunk) => hunk.kind === "change");
      if (only.length !== 1) continue;
      const change = hunkRestoreChange(text(after), text(before), only[0]!);
      expect({ before, after, got: after.slice(0, change.from) + change.insert.toString() + after.slice(change.to) })
        .toEqual({ before, after, got: before });
    }
  });
});
