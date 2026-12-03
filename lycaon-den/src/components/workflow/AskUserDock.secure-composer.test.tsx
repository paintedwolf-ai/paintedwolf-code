import { render } from "@solidjs/testing-library";
import { expect, it, vi } from "vitest";
import { stubClient } from "../../test/client-fixture.ts";
import { AskUserDock, type AskUserDockSubmitFn } from "./AskUserDock.tsx";

it("retries an ordinary answer to a secure question without attaching managed references", async () => {
  const resolveWorkflowFeedback = vi.fn().mockRejectedValueOnce(new Error("Temporary failure")).mockResolvedValue({});
  const resolveWorkflowSecret = vi.fn();
  let submit: AskUserDockSubmitFn | undefined;
  const { findByText } = render(() => <AskUserDock
    client={stubClient({ resolveWorkflowFeedback, resolveWorkflowSecret })}
    meta={{ phase_id: "ask", prompt: "Provide access", response_type: "secret", secret: { name: "Access", scope: "chat" } }}
    runId="run" runRevision={3} sessionId="session" registerSubmit={(fn) => { submit = fn; }}
  />);
  const chips = [{ reference: "fixture-reference" }];
  expect(await submit?.("", chips)).toBe(false);
  expect(resolveWorkflowFeedback.mock.calls.length).toBe(0);
  const answer = "Use the public example.";
  expect(await submit?.(answer, chips)).toBe(false);
  await findByText("Temporary failure");
  expect(await submit?.(answer, chips)).toBe(true);
  expect(resolveWorkflowFeedback.mock.calls).toEqual([
    ["run", "ask", { expected_revision: 3, response: answer, secrets: undefined }],
    ["run", "ask", { expected_revision: 3, response: answer, secrets: undefined }],
  ]);
  expect(resolveWorkflowSecret.mock.calls.length).toBe(0);
});
