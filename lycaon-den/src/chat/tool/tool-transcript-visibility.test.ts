import { expect, it } from "vitest";
import type { Message } from "../../api/types.ts";
import {
  FORM_PROGRAM_TOOLS,
  PROGRAM_ACTIVITY_TOOLS,
  noteToolCallShownInFlight,
  shouldOmitToolPartFromTranscript,
  toolDrawsWhileRunning,
  wasToolCallShownInFlight,
} from "./tool-transcript-visibility.ts";

it("evicts the least recently used call within its session", () => {
  const session = "call-capacity";
  for (let index = 0; index < 2048; index++) noteToolCallShownInFlight(session, String(index));
  expect(wasToolCallShownInFlight(session, "0")).toBe(true);
  noteToolCallShownInFlight(session, "new");
  expect(wasToolCallShownInFlight(session, "1")).toBe(false);
  expect(wasToolCallShownInFlight(session, "0")).toBe(true);
  expect(wasToolCallShownInFlight(session, "new")).toBe(true);
});

it("keeps eight recent sessions and isolates matching call IDs", () => {
  const session = (index: number) => `session-capacity-${index}`;
  for (let index = 0; index < 8; index++) noteToolCallShownInFlight(session(index), "shared");
  expect(wasToolCallShownInFlight(session(8), "shared")).toBe(false);
  expect(wasToolCallShownInFlight(session(0), "shared")).toBe(true);
  noteToolCallShownInFlight(session(8), "shared");
  expect(wasToolCallShownInFlight(session(1), "shared")).toBe(false);
  expect(wasToolCallShownInFlight(session(0), "shared")).toBe(true);
  expect(wasToolCallShownInFlight(session(8), "shared")).toBe(true);
});

it("keeps a benign result with a live process visible", () => {
  const result: Message = {
    role: "tool", id: "result", content: "", origin: "tool", authority: "none",
    trust_tier: "untrusted", created_at: "t1",
    tool_result: { content: "", ui_visibility: "benign", process: { handle: "job", running: true } },
  };
  const quiet = { verboseMode: false };
  expect(shouldOmitToolPartFromTranscript(result, "command", quiet)).toBe(false);
  result.tool_result!.process!.running = false;
  expect(shouldOmitToolPartFromTranscript(result, "command", quiet)).toBe(true);
});

it("keeps direct python visible while running and after settling in quiet and verbose chat", () => {
  const settledBenign: Message = {
    role: "tool", id: "py-res", content: "", origin: "tool", authority: "none",
    trust_tier: "untrusted", created_at: "t1",
    tool_result: { tool: "python", content: '{"exit_code":0}', ui_visibility: "benign" },
  };
  expect(FORM_PROGRAM_TOOLS.has("python")).toBe(false);
  expect(PROGRAM_ACTIVITY_TOOLS.has("python")).toBe(false);
  expect(toolDrawsWhileRunning("python", { verboseMode: false })).toBe(true);
  expect(toolDrawsWhileRunning("python", { verboseMode: true })).toBe(true);
  expect(shouldOmitToolPartFromTranscript(undefined, "python", { verboseMode: false })).toBe(false);
  expect(shouldOmitToolPartFromTranscript(settledBenign, "python", { verboseMode: false })).toBe(false);
  expect(shouldOmitToolPartFromTranscript(settledBenign, "python", { verboseMode: true })).toBe(false);
});
