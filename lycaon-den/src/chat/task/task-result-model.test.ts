import { describe, expect, it } from "vitest";
import type { Message } from "../../api/types.ts";
import {
  taskJobIdFromPart,
  taskJobIdFromToolMessage,
} from "./task-result-model.ts";

describe("task-result-model", () => {
  it("extracts typed dispatch identity from a tool result message", () => {
    const enqueued: Message = {
      id: "tr1",
      role: "tool", origin: "tool" as const, authority: "none" as const, trust_tier: "untrusted" as const,
      content: '{"job_id":"job-1"}',
      tool_result: {
        content: '{"job_id":"job-1"}',
        dispatch: { worker_id: "job-1" },
      },
      created_at: "t",
    };
    expect(taskJobIdFromToolMessage(enqueued)).toBe("job-1");
  });

  it("does not infer job identity from result content", () => {
    const result: Message = {
      id: "tr1",
      role: "tool", origin: "tool" as const, authority: "none" as const, trust_tier: "untrusted" as const,
      content: '{"job_id":"content-only"}',
      tool_result: { content: '{"job_id":"content-only"}' },
      created_at: "t",
    };
    expect(taskJobIdFromToolMessage(result)).toBeUndefined();
    expect(taskJobIdFromPart({
      id: "tc1", toolCallId: "tc1", assistantMessageId: "a1", messageId: "m1",
      tool: "task", kind: "generic", status: "completed",
      output: '<task job_id="content-only" state="complete"/>', error: null,
    })).toBeUndefined();
  });
});
