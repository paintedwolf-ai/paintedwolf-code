import { flush } from "solid-js";
import { assertNamedControl } from "../../test/controls.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { afterEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import type { PendingCheckpoint } from "../../chat/checkpoint/checkpoint-model.ts";
import { approvalOptionFixture, toolApprovalFixture } from "../../chat/checkpoint/approval-test-fixtures.ts";

import { ApprovalCard as ApprovalCardView } from "./ApprovalCard.tsx";
import type { ComponentProps } from "@solidjs/web";
import { openFilesSurface } from "../../platform/navigation/open-files-surface.ts";
vi.mock("../../platform/navigation/open-files-surface.ts", () => ({openFilesSurface: vi.fn()}));
function ApprovalCard(props: ComponentProps<typeof ApprovalCardView>) {
  return <ApprovalCardView projectId="project" {...props} />;
}
function openedText(view: ReturnType<typeof render>, label = "Approval details in Files"): string {
  fireEvent.click(view.getByRole("button", {name:label}));
  const request = vi.mocked(openFilesSurface).mock.lastCall?.[0];
  if(request?.kind !== "chat-content" || request.document.content.kind !== "inline") throw new Error("Expected recorded approval text");
  return request.document.content.text;
}

import { registerChatDestinationOpenSink } from "../../chat/composer/chat-destination.ts";

const openSourceLocation = vi.hoisted(() => vi.fn());
vi.mock("../../platform/navigation/open-source.ts", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../platform/navigation/open-source.ts")>();
  return { ...actual, openSourceLocation };
});

import { checkpoint, contentCheckpoint, secretCheckpoint } from "./approval-card-test-fixtures.ts";
const noopContent = vi.fn();

afterEach(() => vi.clearAllMocks());

describe("ApprovalCard content plan", () => {
  it("approves the complete host proposal when every hunk remains selected", () => {
    const onContentApply = vi.fn();
    const view = render(() => (
      <ApprovalCard
        checkpoint={contentCheckpoint()}
        onToolApproval={vi.fn()}
        onContentApply={onContentApply}
      />
    ));
    fireEvent.click(view.getByTestId("content-apply-approve"));
    expect(onContentApply).toHaveBeenCalledWith({ decision: "approve" });
  });

  it.each(["too_large", "not_text", "same_text"] as const)("decides a %s change as a whole", (reason) => {
    const onContentApply = vi.fn();
    const pending = contentCheckpoint();
    pending.content_apply = { tool: "write", path: "data.bin", after: "", hunks: [], uncompared: { reason, before_bytes: 0, after_bytes: 3 } };
    const view = render(() => (
      <ApprovalCard checkpoint={pending} onToolApproval={vi.fn()} onContentApply={onContentApply} />
    ));
    expect(view.getByTestId("content-apply-uncompared").textContent).toContain("0 B → 3 B");
    expect(view.queryByTestId("content-apply-hunks")).toBeNull();
    expect(view.queryByTestId("content-apply-review-in-files")).toBeNull();
    fireEvent.click(view.getByTestId("content-apply-approve"));
    expect(onContentApply).toHaveBeenCalledWith({ decision: "approve" });
  });

  it("submits only selected host hunk ids for partial approval", () => {
    const onContentApply = vi.fn();
    const view = render(() => (
      <ApprovalCard
        checkpoint={contentCheckpoint()}
        onToolApproval={vi.fn()}
        onContentApply={onContentApply}
      />
    ));
    const checkboxes = view.getAllByRole("checkbox") as HTMLInputElement[];
    fireEvent.click(checkboxes[0]!);
    fireEvent.click(view.getByTestId("content-apply-approve"));
    expect(onContentApply).toHaveBeenCalledWith({
      decision: "approve_partial",
      approvedHunks: ["host-hunk-2"],
    });
    expect(view.queryByTestId("content-apply-edit")).toBeNull();
  });

  it("does not allow an empty hunk selection to masquerade as full approval", () => {
    const view = render(() => (
      <ApprovalCard
        checkpoint={contentCheckpoint()}
        onToolApproval={vi.fn()}
        onContentApply={vi.fn()}
      />
    ));
    for (const checkbox of view.getAllByRole("checkbox")) {
      fireEvent.click(checkbox);
    }
    flush();
    expect(
      (view.getByTestId("content-apply-approve") as HTMLButtonElement).disabled,
    ).toBe(true);
  });

  it("names the workflow that asks and offers a skip only for reviews that rules ask for", () => {
    const mount = (workflow?: string) => {
      const value = contentCheckpoint();
      value.content_apply = { ...value.content_apply!, workflow };
      const view = render(() => (
        <ApprovalCard checkpoint={value} onToolApproval={vi.fn()} onContentApply={vi.fn()} onSkipReviewPath={vi.fn()} />
      ));
      const found = {
        workflow: view.queryByTestId("content-apply-workflow")?.textContent?.includes("Release checks") ?? false,
        skip: view.queryByTestId("content-apply-skip-face") !== null,
      };
      view.unmount();
      return found;
    };
    expect(mount("Release checks")).toEqual({ workflow: true, skip: false });
    expect(mount()).toEqual({ workflow: false, skip: true });
  });
});

describe("evidence on the card", () => {
  function evidenceCheckpoint(): PendingCheckpoint {
    return {
      checkpointId: "checkpoint-evidence",
      sessionId: "session-1",
      kind: "tool_approval",
      status: "pending",
      tool_approval: toolApprovalFixture({
        tool: "write",
        command: "",
        reasons: ["sensitive_location", "outside_roots_write"],
        presentation: {
          gate: "sensitive_location",
          cited: [
            { gate: "sensitive_location", key: "file.path", value: "/Users/x/.zshrc", source: "confine" },
            {
              gate: "sensitive_location",
              key: "location.catalog",
              value: "Shell startup file",
              source: "sensitive_locations",
            },
            {
              gate: "outside_roots_write",
              key: "file.outside_roots",
              value: "true",
              source: "boundary",
            },
          ],
        },
      }),
    } as PendingCheckpoint;
  }

  it("names the gate and lists what was observed", () => {
    const view = render(() => (
      <ApprovalCard
        checkpoint={evidenceCheckpoint()}
        resolving={false}
        onToolApproval={() => {}}
        onContentApply={noopContent}
      />
    ));
    const text = openedText(view);
    expect(text).toContain("file.path: /Users/x/.zshrc (confine)");
    expect(text).toContain("location.catalog: Shell startup file (sensitive_locations)");
    expect(text).toContain("Observed · This writes outside your attached folders");
  });

  it("shows extension policy provenance from the host", () => {
    const cp = evidenceCheckpoint();
    if (cp.tool_approval) {
      cp.tool_approval.plan.presentation.approval_rules = [{
        category: "command",
        pattern: "git push*",
        effect: "ask",
        unit_id: "approvals/rules/release",
        pack_id: "acme/policy",
        scope: "project",
      }];
    }
    const view = render(() => (
      <ApprovalCard
        checkpoint={cp}
        resolving={false}
        onToolApproval={() => {}}
        onContentApply={noopContent}
      />
    ));
    const text = openedText(view);
    expect(text).toContain("Policy");
    expect(text).toContain("Ask command:git push* · Repository · acme/policy");
  });

  it("carries no external-content provenance", () => {
    const { queryByTestId } = render(() => (
      <ApprovalCard
        checkpoint={evidenceCheckpoint()}
        resolving={false}
        onToolApproval={() => {}}
        onContentApply={noopContent}
      />
    ));
    expect(queryByTestId("approval-external-content-chip")).toBeNull();
  });

  it("leads with the missing-path fact on outside-root reads", () => {
    const cp: PendingCheckpoint = {
      checkpointId: "checkpoint-missing-path",
      sessionId: "session-1",
      kind: "tool_approval",
      status: "pending",
      tool_approval: toolApprovalFixture({
        tool: "read",
        command: "",
        reasons: ["outside_roots_read"],
        presentation: {
          gate: "outside_roots_read",
          lead: "This path doesn't exist",
          cited: [
            {
              gate: "outside_roots_read",
              key: "file.path",
              value: "/Volumes/data/notes.md",
              source: "boundary",
            },
            {
              gate: "outside_roots_read",
              key: "file.exists",
              value: "this path doesn't exist",
              source: "boundary",
            },
          ],
        },
      }),
    } as PendingCheckpoint;
    const view = render(() => (
      <ApprovalCard
        checkpoint={cp}
        resolving={false}
        onToolApproval={() => {}}
        onContentApply={noopContent}
      />
    ));
    expect(view.getByTestId("approval-lead").textContent).toBe("This path doesn't exist");
    const text = openedText(view);
    expect(text).toContain("file.exists: this path doesn't exist (boundary)");
    expect(text).toContain("file.path: /Volumes/data/notes.md (boundary)");
  });
});

describe("ApprovalCard repeat block", () => {
  it("hides repeat when count is 1", () => {
    const view = render(() => (
      <ApprovalCard
        checkpoint={{
          checkpointId: "cp-repeat-1",
          sessionId: "session-1",
          kind: "tool_approval",
          status: "pending",
          tool_approval: toolApprovalFixture({
            repeat: {
              reason_key: "authority_misuse:aws-cli/s3-remove-bucket",
              count: 1,
              subjects: [],
            },
          }),
        }}
        onToolApproval={vi.fn()}
        onContentApply={noopContent}
      />
    ));
    expect(view.queryByTestId("approval-repeat")).toBeNull();
  });

  it("shows repeat summary, scope note, and prior subjects when count is 4", () => {
    const view = render(() => (
      <ApprovalCard
        checkpoint={{
          checkpointId: "cp-repeat-4",
          sessionId: "session-1",
          kind: "tool_approval",
          status: "pending",
          tool_approval: toolApprovalFixture({
            command: "aws s3 rb s3://d",
            repeat: {
              reason_key: "authority_misuse:aws-cli/s3-remove-bucket",
              count: 4,
              subjects: [
                "aws s3 rb s3://a",
                "aws s3 rb s3://b",
                "aws s3 rb s3://c",
              ],
            },
          }),
        }}
        onToolApproval={vi.fn()}
        onContentApply={noopContent}
      />
    ));
    expect(view.getByTestId("approval-repeat").textContent).toContain(
      "Asked 4 times for this reason since your last message",
    );
    const text = openedText(view, "Repeated requests in Files");
    expect(text).toContain("aws s3 rb s3://a");
    expect(text).toContain("aws s3 rb s3://c");
    expect(view.queryByTestId("approval-repeat-subjects")).toBeNull();
  });

  it("renders joined waiters and repeat together", () => {
    const view = render(() => (
      <ApprovalCard
        checkpoint={{
          checkpointId: "cp-both",
          sessionId: "session-1",
          kind: "tool_approval",
          status: "pending",
          tool_approval: toolApprovalFixture({
            joinedCount: 3,
            repeat: {
              reason_key: "authority_misuse:aws-cli/s3-remove-bucket",
              count: 4,
              subjects: ["aws s3 rb s3://a"],
            },
          }),
        }}
        onToolApproval={vi.fn()}
        onContentApply={noopContent}
      />
    ));
    expect(view.getByTestId("approval-joined-waiters").textContent).toContain(
      "3 identical calls waiting",
    );
    expect(view.getByTestId("approval-repeat").textContent).toContain(
      "Asked 4 times for this reason",
    );
  });

  it("uses asks instead of count when host sends asks and avoids a hardcoded 1 for truncated subjects", () => {
    const view = render(() => (
      <ApprovalCard
        checkpoint={{
          checkpointId: "cp-repeat-asks",
          sessionId: "session-1",
          kind: "tool_approval",
          status: "pending",
          tool_approval: toolApprovalFixture({
            command: "aws s3 rb s3://d",
            repeat: {
              reason_key: "authority_misuse:aws-cli/s3-remove-bucket",
              count: 3,
              asks: 2,
              suppressed_count: 1,
              subjects: ["aws s3 rb s3://a", "aws s3 rb s3://b"],
              subjects_truncated: true,
            },
          }),
        }}
        onToolApproval={vi.fn()}
        onContentApply={noopContent}
      />
    ));
    const summary = view.getByTestId("approval-repeat").textContent ?? "";
    expect(summary).toContain("Asked 2 times for this reason");
    expect(summary).not.toContain("Asked 3 times");
    const text = openedText(view, "Repeated requests in Files");
    expect(text).toContain("…and more");
    expect(text).not.toContain("…and 1 more");
    expect(text).toContain("1 more was blocked without showing a card.");
  });

  it("gives digit 1 only to Protect on a model secret plan and matches every shown digit to its row", () => {
    const onToolApproval = vi.fn();
    const approval = toolApprovalFixture({
      command: "curl https://api.example.com",
      recommendedOptionId: "track_and_replace",
      options: [
        approvalOptionFixture({
          id: "track_and_replace",
          kind: "tracked",
          rung: "tracked",
          decision_action: "track",
          title: "Protect",
          coverage: "Replace with a tracked placeholder",
        }),
        approvalOptionFixture({
          id: "send_unchanged",
          kind: "current_action",
          rung: "unchanged",
          decision_action: "approve",
          title: "Send unchanged",
          coverage: "Send the original value once",
        }),
        approvalOptionFixture({
          id: "allow_day",
          kind: "lease",
          rung: "day",
          decision_action: "approve",
          title: "Allow for 1 day",
          coverage: "This secret to Fireworks 1",
        }),
        approvalOptionFixture({
          id: "allow_chat",
          kind: "lease",
          rung: "chat",
          decision_action: "approve",
          title: "Allow for this chat",
          coverage: "This secret to Fireworks 1",
        }),
        approvalOptionFixture({
          id: "send_redacted",
          kind: "redacted",
          rung: "redacted",
          decision_action: "redact",
          title: "Send redacted",
          coverage: "Replace with [REDACTED]",
        }),
      ],
    });
    const view = render(() => (
      <ApprovalCard
        checkpoint={{
          checkpointId: "cp-secret-slots",
          sessionId: "session-1",
          kind: "tool_approval",
          status: "pending",
          tool_approval: approval,
        }}
        onToolApproval={onToolApproval}
        onContentApply={noopContent}
      />
    ));
    const trigger = view.getByTestId("approval-grant-face");
    fireEvent.click(trigger);
    flush();
    const items = [...document.querySelectorAll<HTMLElement>("[role='menuitem']")];
    const unchangedItem = items.find((el) => el.dataset.offerId === "send_unchanged");
    expect(unchangedItem).toBeTruthy();
    expect(unchangedItem?.dataset.slot).toBeUndefined();
    expect(unchangedItem?.querySelector(".den-approval-grant-slot")).toBeNull();

    // Every menu row that shows a digit must be the exact option picked by pressing that digit.
    const card = view.getByTestId("tool-approval-card");
    for (const item of items) {
      const slot = item.dataset.slot;
      if (!slot) continue;
      onToolApproval.mockClear();
      fireEvent.keyDown(card, { key: slot });
      expect(onToolApproval).toHaveBeenCalledTimes(1);
      expect(onToolApproval).toHaveBeenCalledWith("approve", { optionId: item.dataset.offerId });
    }

    // Pressing 1 picks the recommended Protect option.
    onToolApproval.mockClear();
    fireEvent.keyDown(card, { key: "1" });
    expect(onToolApproval).toHaveBeenCalledWith("approve", { optionId: "track_and_replace" });
  });
});



describe("Service secret permissions", () => {
  it("shows every recipient and keeps the chat choice on the primary button", () => {
    const item = checkpoint();
    const approval = item.tool_approval!;
    approval.plan.subject = {
      kind: "action_set", title: "Use the local service",
      targets: [
        { kind: "local_port", label: "Port 8080 · connect", details: { port: 8080, connect: true } },
        { kind: "secret", label: "Service password" },
      ],
    };
    approval.plan.presentation.location = {
      origin: "in arguments", origin_kind: "field",
      destination: "Processes in this chat", destination_kind: "process",
      secret_names: ["Service password"],
      recipients: [
        { label: "Processes in this chat", surface: "command", kind: "process" },
        { label: "http://127.0.0.1:8080", surface: "http_request", kind: "service" },
      ],
    };
    const onToolApproval = vi.fn();
    const view = render(() => <ApprovalCard checkpoint={item} onToolApproval={onToolApproval} onContentApply={noopContent} />);
    expect(view.getByTestId("approval-secret-names").textContent).toContain("Service password");
    expect(view.getAllByText("Service password")).toHaveLength(1);
    expect(view.getAllByTestId("approval-location-destination").map((row) => row.textContent)).toEqual([
      "Processes in this chat", "http://127.0.0.1:8080",
    ]);
    expect(view.getByTestId("approval-approve-primary").textContent).toContain("Allow for this chat");
    fireEvent.click(view.getByTestId("approval-approve-primary"));
    expect(onToolApproval).toHaveBeenCalled();
  });

  it("discloses process destination and distinct declared service recipients without duplicates", () => {
    const mountLocation = (
      destination: string,
      destinationKind: "process" | "service",
      recipients: { label: string; surface: "command" | "http_request"; kind: "process" | "service" }[],
    ) => {
      const item = checkpoint();
      item.tool_approval!.plan.presentation.location = {
        origin: "in arguments",
        origin_kind: "field",
        destination,
        destination_kind: destinationKind,
        secret_names: ["Service password"],
        recipients,
      };
      const view = render(() => (
        <ApprovalCard checkpoint={item} onToolApproval={vi.fn()} onContentApply={noopContent} />
      ));
      const rows = view.getAllByTestId("approval-location-destination").map((row) => row.textContent);
      view.unmount();
      return rows;
    };

    // 1. Zero recipients: process destination shown alone.
    expect(mountLocation("processes in this chat with mediated network access", "process", [])).toEqual([
      "processes in this chat with mediated network access",
    ]);

    // 2. One distinct recipient: process scope and declared service both shown.
    expect(
      mountLocation("processes in this chat with mediated network access", "process", [
        { label: "http://127.0.0.1:45447", surface: "http_request", kind: "service" },
      ]),
    ).toEqual([
      "processes in this chat with mediated network access",
      "http://127.0.0.1:45447",
    ]);

    // 3. Identical destination and recipient: deduplicated to one row.
    expect(
      mountLocation("http://127.0.0.1:45447", "service", [
        { label: "http://127.0.0.1:45447", surface: "http_request", kind: "service" },
      ]),
    ).toEqual(["http://127.0.0.1:45447"]);

    // 4. Multiple recipients (with duplicate): process scope plus all distinct services.
    expect(
      mountLocation("processes in this chat with mediated network access", "process", [
        { label: "http://127.0.0.1:45447", surface: "http_request", kind: "service" },
        { label: "http://127.0.0.1:45447", surface: "http_request", kind: "service" },
        { label: "https://api.example.com", surface: "http_request", kind: "service" },
      ]),
    ).toEqual([
      "processes in this chat with mediated network access",
      "http://127.0.0.1:45447",
      "https://api.example.com",
    ]);

    // 5. Same label with different destination kinds: both shown (not collapsed).
    expect(
      mountLocation("local-proxy", "process", [
        { label: "local-proxy", surface: "http_request", kind: "service" },
      ]),
    ).toEqual(["local-proxy", "local-proxy"]);
  });
});

it("writes a reviewed project ignore without resolving the held approval", async () => {
  const checkpoint = secretCheckpoint();
  checkpoint.tool_approval!.plan.presentation.ignore_candidate_id = "candidate";
  const add = vi.fn(async () => ({ rules: [], invalid: [] }));
  const approve = vi.fn();
  const client = stubClient({
    getProject: vi.fn(async () => ({ roots: [{ id: "root", label: "App", path: "/app" }] })),
    getSecretIgnoreCandidate: vi.fn(async () => ({ value: "public fixture" })),
    createProjectSecretIgnore: add,
  });
  render(() => <ApprovalCard client={client} projectId="project" checkpoint={checkpoint} onToolApproval={approve} onContentApply={noopContent} />);
  fireEvent.click(assertNamedControl(screen.getByTestId("ignore-this-value-in-this-project"), "button"));
  const reason = await screen.findByTestId("ignore-secret-reason");
  fireEvent.input(reason, { target: { value: "Published example" } });
  flush();
  fireEvent.click(assertNamedControl(screen.getByTestId("ignore-secret-save"), "button"));
  await waitFor(() => expect(add).toHaveBeenCalledOnce());
  expect(approve).not.toHaveBeenCalled();
  await screen.findByTestId("approval-ignore-saved");
});

describe("ApprovalCard shortcuts", () => {
  function mountWithoutGlobalKeyListeners(checkpoint: PendingCheckpoint) {
    const onToolApproval = vi.fn();
    const onContentApply = vi.fn();
    const documentListen = vi.spyOn(document, "addEventListener");
    const windowListen = vi.spyOn(window, "addEventListener");
    const view = render(() => (
      <ApprovalCard
        checkpoint={checkpoint}
        onToolApproval={onToolApproval}
        onContentApply={onContentApply}
      />
    ));
    const keyListeners = [...documentListen.mock.calls, ...windowListen.mock.calls]
      .filter(([type]) => type === "keydown" || type === "keyup");
    documentListen.mockRestore();
    windowListen.mockRestore();
    expect(keyListeners).toEqual([]);
    return { view, onToolApproval, onContentApply };
  }

  it("names the answer buttons without their keycaps and exposes the keys as shortcuts", () => {
    const { view } = mountWithoutGlobalKeyListeners(checkpoint());
    const no = view.getByTestId("approval-no");
    const primary = view.getByTestId("approval-approve-primary");
    expect(no.getAttribute("aria-keyshortcuts")).toBe("Escape");
    expect(primary.getAttribute("aria-keyshortcuts")).toBe("Enter");
    for (const keycap of [...no.querySelectorAll("kbd"), ...primary.querySelectorAll("kbd")]) {
      expect(keycap.getAttribute("aria-hidden")).toBe("true");
    }
  });

  it("answers Enter on the tool card and ignores keys pressed outside it", () => {
    const { view, onToolApproval } = mountWithoutGlobalKeyListeners(checkpoint());
    const outside = document.createElement("div");
    outside.tabIndex = 0;
    document.body.append(outside);
    outside.focus();
    fireEvent.keyDown(outside, { key: "Enter" });
    expect(onToolApproval).not.toHaveBeenCalled();
    outside.remove();

    const card = view.getByTestId("tool-approval-card");
    card.focus();
    fireEvent.keyDown(card, { key: "Enter" });
    expect(onToolApproval).toHaveBeenCalledWith("approve", { optionId: "allow_for_chat" });
  });

  it("answers Enter on the content card and ignores keys pressed outside it", () => {
    const { view, onContentApply } = mountWithoutGlobalKeyListeners(contentCheckpoint());
    fireEvent.keyDown(document.body, { key: "Enter" });
    expect(onContentApply).not.toHaveBeenCalled();

    const card = view.getByTestId("content-apply-card");
    card.focus();
    fireEvent.keyDown(card, { key: "Enter" });
    expect(onContentApply).toHaveBeenCalledWith({ decision: "approve" });
  });
});

describe("held release", () => {
  function heldCheckpoint(): PendingCheckpoint {
    const value = checkpoint();
    value.tool_approval!.plan.held_release = {
      chat_session_id: "session-1",
      secrets: [{ reference: "{{paintedwolf-secret:aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa}}", name: "Deploy key", version: 1 }],
      recipients: [{ label: "Local file: .env", surface: "file", kind: "file" }],
    };
    return value;
  }

  // Tests run outside the desktop shell, which alone can confirm the person.
  it("names the values and who can read them, and leaves approval to the desktop app", () => {
    const onToolApproval = vi.fn();
    const view = render(() => (
      <ApprovalCard checkpoint={heldCheckpoint()} onToolApproval={onToolApproval} onContentApply={noopContent} />
    ));
    const notice = view.getByTestId("approval-held-release");
    expect(notice.textContent).toContain("Deploy key");
    expect(notice.textContent).toContain("Anything that can read this project's files can read it.");
    const primary = view.getByTestId("approval-approve-primary") as HTMLButtonElement;
    expect(primary.disabled).toBe(true);
    fireEvent.click(primary);
    expect(onToolApproval).not.toHaveBeenCalled();
  });
});

describe("path access rungs", () => {
  it("defaults to rung 0 and dispatches the selected option with matching path_rungs", () => {
    const onToolApproval = vi.fn();
    const cp = checkpoint();
    cp.tool_approval = toolApprovalFixture({
      tool: "read",
      subject: {
        kind: "path_access",
        title: "Read outside the project",
        targets: [{ kind: "path", label: "/workspace/src/pkg/file.go" }],
      },
      pathSubjects: [{ path: "/workspace/src/pkg/file.go", access: "read", folder: false }],
      options: [
        approvalOptionFixture({
          id: "path_access_chat", kind: "lease", rung: "chat", scope: "chat",
          title: "Allow for this chat", coverage: "reads of /workspace/src/pkg/file.go",
        }),
      ],
      recommendedOptionId: "path_access_chat",
    });
    const view = render(() => <ApprovalCard checkpoint={cp} resolving={false} onToolApproval={onToolApproval} onContentApply={vi.fn()} />);
    expect(view.getByTestId("approval-path-scope-0").textContent).toBe("file.go only");
    fireEvent.click(view.getByTestId("approval-path-wider-0"));
    flush();
    expect(view.getByTestId("approval-path-scope-0").textContent).toBe("everything in pkg/");
    fireEvent.keyDown(view.getByTestId("tool-approval-card"), { key: "3" });
    flush();
    expect(onToolApproval).toHaveBeenCalledWith("approve", { optionId: "path_access_chat", pathRungs: [1] });
  });
});

describe("loopback port holder attribution", () => {
  it("renders the holder lead and opens the other chat when clicked", () => {
    const openChat = vi.fn(async () => {});
    const unregister = registerChatDestinationOpenSink(openChat);
    const cp = checkpoint();
    cp.tool_approval = toolApprovalFixture({
      subject: {
        kind: "local_port",
        title: "Allow a local service connection",
        targets: [
          {
            kind: "local_port",
            label: "Port 8000 · connect",
            details: {
              port: 8000,
              connect: true,
            },
            holders: [
              {
                kind: "other_session",
                pid: 401,
                address: "127.0.0.1:8000",
                session_id: "session-ttt",
                session_title: "Tic Tac Toe Game with AI",
                project_id: "proj-ttt",
                project_name: "Tic-Tac-Toe",
                handle: "bg-1",
                command: "python3 -m http.server 8000",
                background: true,
              },
            ],
          },
        ],
      },
      presentation: {
        lead: "Port 8000 is served by `python3 -m http.server 8000`, a background command in the chat 'Tic Tac Toe Game with AI' in the project 'Tic-Tac-Toe'.",
      } as never,
    });
    const view = render(() => (
      <ApprovalCard
        checkpoint={cp}
        resolving={false}
        onToolApproval={vi.fn()}
        onContentApply={vi.fn()}
      />
    ));
    expect(view.getByTestId("approval-lead").textContent).toContain(
      "Port 8000 is served by `python3 -m http.server 8000`, a background command in the chat 'Tic Tac Toe Game with AI' in the project 'Tic-Tac-Toe'.",
    );
    const openBtn = view.getByTestId("approval-open-holder-chat");
    expect(openBtn.textContent).toBe("Open chat 'Tic Tac Toe Game with AI'");
    fireEvent.click(openBtn);
    expect(openChat).toHaveBeenCalledWith({
      projectId: "proj-ttt",
      sessionId: "session-ttt",
    });
    unregister();
  });
});
