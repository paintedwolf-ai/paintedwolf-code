import { describe, expect, it, vi } from "vitest";
import { EditorState } from "@codemirror/state";
import type { EditorView } from "@codemirror/view";
import { stubClient } from "../../../test/client-fixture.ts";
import { assistantProseAfterOrd } from "./assistant-prose.ts";
import { resolveScopeForView } from "./run-editor-action.ts";

describe("assistantProseAfterOrd", () => {
  it("never reuses an assistant response from before the action", () => {
    expect(assistantProseAfterOrd([
      { role: "assistant", content: "stale response", ord: 4 },
      { role: "user", content: "new action", ord: 5 },
    ], 4)).toBeNull();
  });

  it("excludes the response belonging to a later user submission", () => {
    expect(assistantProseAfterOrd([
      { role: "assistant", content: "action response", ord: 6 },
      { role: "user", origin: "host", content: "host wake", ord: 7 },
      { role: "assistant", content: "final action response", ord: 8 },
      { role: "user", origin: "user", content: "another request", ord: 9 },
      { role: "assistant", content: "unrelated response", ord: 10 },
    ], 5)).toBe("final action response");
  });

  it("returns the newest assistant response after the action boundary", () => {
    expect(assistantProseAfterOrd([
      { role: "assistant", content: "stale response", ord: 4 },
      { role: "assistant", content: " first response ", ord: 6 },
      { role: "assistant", content: " final response ", ord: 8 },
    ], 4)).toBe("final response");
  });
});

describe("resolveScopeForView", () => {
  it("pairs selection and document line count from the pre-await snapshot", async () => {
    const initialDoc = Array.from({ length: 10 }, (_, i) => `line ${i + 1}`).join("\n");
    const mutatedDoc = Array.from({ length: 25 }, (_, i) => `line ${i + 1}`).join("\n");
    const initialState = EditorState.create({
      doc: initialDoc,
      selection: { anchor: initialDoc.indexOf("line 6") },
    });
    const fakeView = { state: initialState } as unknown as EditorView;

    let resolveSymbols!: (value: { sha256: string; symbols: Array<{ name: string; kind: string; line: number }> }) => void;
    const pendingSymbols = new Promise<{ sha256: string; symbols: Array<{ name: string; kind: string; line: number }> }>((resolve) => {
      resolveSymbols = resolve;
    });
    const client = stubClient({
      listProjectSourceSymbols: vi.fn(() => pendingSymbols as never),
    });

    const scopePromise = resolveScopeForView({
      client,
      projectId: "proj-snapshot",
      rootId: "root-1",
      path: "src/example.ts",
      contentSha256: "sha-before-edit",
      view: fakeView,
    } as never);

    // Mutate view.state while symbol fetch is awaiting.
    (fakeView as { state: EditorState }).state = EditorState.create({ doc: mutatedDoc });

    resolveSymbols({
      sha256: "sha-before-edit",
      symbols: [{ name: "targetFn", kind: "function", line: 5 }],
    });
    const scope = await scopePromise;

    expect(scope.startLine).toBe(5);
    expect(scope.endLine).toBe(10);
  });
});
