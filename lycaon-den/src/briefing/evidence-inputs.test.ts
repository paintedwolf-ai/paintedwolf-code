import { describe, expect, it } from "vitest";
import { briefingCopy } from "./briefing-copy.ts";
import type { BriefingTextForm } from "../api/types.ts";
import { allBriefingTextForms } from "../api/enum-registries.ts";
import { evidenceInputIsProse, evidenceInputParts } from "./evidence-inputs.ts";

const copy = briefingCopy.evidence;

const stored: Record<BriefingTextForm, string> = {
  recent_results: JSON.stringify([
    { tool: "command", outcome: "rejected", content: "Rejected: not literal arguments" },
    { tool: "command", outcome: "completed", content: "ok\n" },
  ]),
  action: `tool=command\nargs=${JSON.stringify({ command: "go vet ./...", cwd: "@project" })}`,
  call_result: `completed\n${JSON.stringify({ changes: ["file"] })}`,
  diffs: "--- a.go\n+++ b.go\n@@ -1 +1 @@\n-old\n+new",
  receipts: [
    JSON.stringify({ command: "go vet ./...", state: "completed", status_code: 0 }),
    JSON.stringify({ command: "go test ./...", state: "failed", status_code: 1 }),
  ].join("\n"),
  literal: JSON.stringify({ path: "a.go", physical_lines: 6 }),
  prose: "Add a Farewell function.",
};

describe("evidenceInputParts", () => {
  it("splits each call, result and receipt into its own block of stored text", () => {
    expect(evidenceInputParts({ text_form: "recent_results", text: stored.recent_results })).toEqual([
      { head: ["command", "rejected"], text: "Rejected: not literal arguments" },
      { head: ["command", "completed"], text: "ok\n" },
    ]);
    expect(evidenceInputParts({ text_form: "action", text: stored.action })).toEqual([
      { head: ["command", copy.workingDirectory("@project")], text: "go vet ./..." },
    ]);
    expect(evidenceInputParts({ text_form: "receipts", text: stored.receipts })).toEqual([
      { head: ["completed", copy.exitStatus(0)], text: "go vet ./..." },
      { head: ["failed", copy.exitStatus(1)], text: "go test ./..." },
    ]);
  });

  it("keeps a call's arguments as stored when it has more than a command", () => {
    const args = JSON.stringify({ path: "a.go", content: "package app" });
    expect(evidenceInputParts({ text_form: "action", text: `tool=write\nargs=${args}` })).toEqual([{ head: ["write", ""], text: args, language: "json" }]);
  });

  it("separates a tool result's status line from its value, and only then", () => {
    const value = JSON.stringify({ state: "completed", status: 0 });
    expect(evidenceInputParts({ text_form: "call_result", text: `completed: [command#4]\n${value}` })).toEqual([{ head: ["completed: [command#4]", ""], text: value, language: "json" }]);
    for (const other of ["completed: no value follows", `completed\n${value.slice(0, 9)}`, value]) {
      expect(evidenceInputParts({ text_form: "call_result", text: other })[0]?.text).toBe(other);
    }
  });

  it("names the language of text that is one whole JSON value, and of nothing else", () => {
    expect(evidenceInputParts({ text_form: "literal", text: stored.literal })).toEqual([{ text: stored.literal, language: "json" }]);
    expect(evidenceInputParts({ text_form: "literal", text: stored.literal!.slice(0, -1) })).toEqual([{ text: stored.literal!.slice(0, -1) }]);
    expect(evidenceInputParts({ text: "plain" })).toEqual([{ text: "plain" }]);
    expect(evidenceInputParts({ text_form: "rich" as BriefingTextForm, text: "plain" })).toEqual([{ text: "plain" }]);
    expect(evidenceInputParts({ text_form: "diffs", text: "--- \n+++ a.go\n@@ -1,0 +1 @@\n+ package app" })).toEqual([{ text: "--- \n+++ a.go\n@@ -1,0 +1 @@\n+ package app", language: "diff" }]);
    expect(evidenceInputParts({ text_form: "prose" })).toEqual([]);
  });

  it("shows a listed key holding some other value exactly as stored, never dropping it", () => {
    for (const [key, other] of [["recent_results", '{"other":1}'], ["recent_results", '[{"other":1}]'], ["receipts", '{"other":1}'], ["receipts", "[1]\n[2]"], ["action", "tool=command\nargs=[1]"]] as const) {
      const parts = evidenceInputParts({ text_form: key, text: other });
      expect(parts.map((part) => [part.head, part.text]), `${key} ${other}`).toEqual([[undefined, other]]);
    }
  });

  it("shows text cut at any point exactly as stored unless the cut left it whole", () => {
    for (const [key, whole] of Object.entries(stored) as [BriefingTextForm, string][]) {
      for (let end = 1; end < whole.length; end++) {
        const cut = whole.slice(0, end);
        const parts = evidenceInputParts({ text_form: key, text: cut });
        const rendered = parts.map(({ head, text }) => [head, text]);
        // A boundary after the first complete receipt may include its newline.
        const firstRow = whole.indexOf("\n");
        const completeRow = key === "receipts" && (end === firstRow || end === firstRow + 1);
        expect(rendered, `${key} cut at ${end}`).toEqual(
          completeRow ? [[["completed", copy.exitStatus(0)], "go vet ./..."]] : [[undefined, cut]],
        );
      }
    }
  });

  it("reads only an input the host declared as prose as sentences", () => {
    for (const form of [...allBriefingTextForms(), undefined, "rich" as BriefingTextForm]) {
      expect(evidenceInputIsProse({ text_form: form }), String(form)).toBe(form === "prose");
    }
  });
});
