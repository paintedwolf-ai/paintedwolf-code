import { cleanup, fireEvent, render, screen } from "@solidjs/testing-library";
import { flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { ApprovalPathSubject } from "../../api/types.ts";
import {
  approvalOptionFixture,
  toolApprovalFixture,
} from "../../chat/checkpoint/approval-test-fixtures.ts";
import { ApprovalCard } from "./ApprovalCard.tsx";
import { checkpoint } from "./approval-card-test-fixtures.ts";
import { pathPrimaryButtonLabel, pathSubjectsSummary } from "./path-access-model.ts";

afterEach(cleanup);

function pathAccessCheckpoint(subjects: ApprovalPathSubject[]) {
  const cp = checkpoint();
  cp.tool_approval = toolApprovalFixture({
    tool: "command",
    command: "> /tmp/pw-ua/notes.txt",
    subject: {
      kind: "path_access",
      title: "Write outside the project",
      targets: subjects.map((s) => ({ kind: "path", label: s.path })),
    },
    pathSubjects: subjects,
    options: [
      approvalOptionFixture({
        id: "path_access_once",
        kind: "current_action",
        rung: "once",
        title: "Allow once",
        coverage: "only this exact action",
        expires_when: "after this action",
      }),
      approvalOptionFixture({
        id: "path_access_day",
        kind: "lease",
        rung: "day",
        scope: "project",
        title: "Allow for 1 day",
        coverage: "writes to target",
        expires_when: "in 1 day or when revoked",
      }),
      approvalOptionFixture({
        id: "path_access_chat",
        kind: "lease",
        rung: "chat",
        scope: "chat",
        title: "Allow for this chat",
        coverage: "writes to target",
        expires_when: "when this chat is deleted",
      }),
      approvalOptionFixture({
        id: "path_access_device",
        kind: "lease",
        rung: "device",
        scope: "device",
        title: "Allow on this device",
        coverage: "writes to target, in any project",
        expires_when: "in 30 days or when revoked",
      }),
    ],
    recommendedOptionId: "path_access_chat",
  });
  return cp;
}

describe("PathAccessCard (UA05 / D19)", () => {
  it("shows everything the card asks about, whatever stands next to a path", () => {
    const path = "/harness/pw-ua/notes.txt";
    const cp = pathAccessCheckpoint([{ path, access: "write", folder: false }]);
    cp.tool_approval!.plan.subject.kind = "action_set";
    cp.tool_approval!.plan.subject.targets.push(
      { kind: "action", label: "Start a worker\nwrites to `/harness/other.txt`" },
      { kind: "socket", label: "/harness/service.sock" },
    );
    const view = render(() => (
      <ApprovalCard checkpoint={cp} resolving={false} onToolApproval={vi.fn()} onContentApply={vi.fn()} />
    ));
    const shown = view.getByTestId("tool-approval-card").textContent;
    expect(shown).toContain("Start a worker");
    expect(shown).toContain("/harness/other.txt");
    expect(shown).toContain("/harness/service.sock");
    expect(view.getByTestId("approval-path-scope-0").textContent).toBe("notes.txt only");
  });

  it("clicks each folder segment, updates scope & primary label, and sends matching path_rungs", () => {
    const onToolApproval = vi.fn();
    const cp = pathAccessCheckpoint([
      {
        path: "/private/tmp/pw-ua/notes.txt",
        requested: "/tmp/pw-ua/notes.txt",
        access: "write",
        folder: false,
      },
    ]);
    const view = render(() => (
      <ApprovalCard
        checkpoint={cp}
        resolving={false}
        onToolApproval={onToolApproval}
        onContentApply={vi.fn()}
      />
    ));

    // Shows "Requested as" on one line when requested differs.
    expect(view.getByTestId("approval-path-requested-0").textContent).toContain(
      "Requested as /tmp/pw-ua/notes.txt",
    );
    expect(view.getByTestId("approval-path-scope-0").textContent).toBe("notes.txt only");
    expect(view.getByTestId("approval-approve-primary").textContent).toContain(
      "Allow notes.txt for this chat",
    );

    // Click "/private/tmp" (rung 2).
    const tmpBtn = view.getByRole("button", { name: "/private/tmp" });
    fireEvent.click(tmpBtn);
    flush();
    expect(view.getByTestId("approval-path-scope-0").textContent).toBe("everything in tmp/");
    expect(view.getByTestId("approval-approve-primary").textContent).toContain(
      "Allow tmp/ for this chat",
    );

    // Approve primary sends chat option + pathRungs: [2] (never a path string).
    fireEvent.click(view.getByTestId("approval-approve-primary"));
    flush();
    expect(onToolApproval).toHaveBeenCalledWith("approve", {
      optionId: "path_access_chat",
      pathRungs: [2],
    });
  });

  it("supports Wider, Narrower (in that order), and Alt+ArrowUp / Alt+ArrowDown shortcuts", () => {
    const onToolApproval = vi.fn();
    const cp = pathAccessCheckpoint([
      { path: "/private/tmp/pw-ua/notes.txt", access: "write", folder: false },
    ]);
    const view = render(() => (
      <ApprovalCard
        checkpoint={cp}
        resolving={false}
        onToolApproval={onToolApproval}
        onContentApply={vi.fn()}
      />
    ));

    const wider = view.getByTestId("approval-path-wider-0") as HTMLButtonElement;
    const narrower = view.getByTestId("approval-path-narrower-0") as HTMLButtonElement;
    // Wider appears before Narrower in DOM order.
    expect(wider.compareDocumentPosition(narrower) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(narrower.disabled).toBe(true);
    expect(wider.disabled).toBe(false);

    // Click Wider once -> rung 1 (pw-ua/).
    fireEvent.click(wider);
    flush();
    expect(view.getByTestId("approval-path-scope-0").textContent).toBe("everything in pw-ua/");
    expect(narrower.disabled).toBe(false);

    // Alt+ArrowUp widens to rung 2 (tmp/).
    const card = view.getByTestId("tool-approval-card");
    fireEvent.keyDown(card, { key: "ArrowUp", altKey: true });
    flush();
    expect(view.getByTestId("approval-path-scope-0").textContent).toBe("everything in tmp/");

    // Alt+ArrowDown narrows back to rung 1 (pw-ua/).
    fireEvent.keyDown(card, { key: "ArrowDown", altKey: true });
    flush();
    expect(view.getByTestId("approval-path-scope-0").textContent).toBe("everything in pw-ua/");

    // Open duration menu and pick 1 day -> sends path_access_day with pathRungs: [1].
    fireEvent.click(view.getByTestId("approval-grant-face"));
    flush();
    const dayItem = screen.getByRole("menuitem", { name: /Allow for 1 day/ });
    expect(dayItem.textContent).toContain("/private/tmp/pw-ua/");
    fireEvent.click(dayItem);
    flush();
    expect(onToolApproval).toHaveBeenCalledWith("approve", {
      optionId: "path_access_day",
      pathRungs: [1],
    });
  });

  it("hides Wider/Narrower for an exact subject, shows its note, and sends rung 0", () => {
    const onToolApproval = vi.fn();
    const cp = pathAccessCheckpoint([
      {
        path: "/Users/person/.ssh/id_ed25519",
        requested: "~/.ssh/id_ed25519",
        access: "write",
        folder: false,
        exact: true,
      },
    ]);
    const view = render(() => (
      <ApprovalCard
        checkpoint={cp}
        resolving={false}
        onToolApproval={onToolApproval}
        onContentApply={vi.fn()}
      />
    ));

    expect(view.queryByTestId("approval-path-wider-0")).toBeNull();
    expect(view.queryByTestId("approval-path-narrower-0")).toBeNull();
    expect(view.getByTestId("approval-path-exact-note-0").textContent).toContain(
      "Key and credential files are granted one at a time.",
    );

    // Ancestor segment buttons are disabled.
    const sshBtn = view.getByRole("button", { name: "/Users/person/.ssh" }) as HTMLButtonElement;
    expect(sshBtn.disabled).toBe(true);

    // Alt+ArrowUp does not change rung on exact subject.
    fireEvent.keyDown(view.getByTestId("tool-approval-card"), { key: "ArrowUp", altKey: true });
    flush();
    fireEvent.click(view.getByTestId("approval-approve-primary"));
    flush();
    expect(onToolApproval).toHaveBeenCalledWith("approve", {
      optionId: "path_access_chat",
      pathRungs: [0],
    });
  });

  it("middle-truncates long folder names while keeping the full path in the accessible name", () => {
    const longSeg = "BookCheck-fhqkzyxwvutsrqponmlkjihgfedcba-DerivedData";
    const full = `/Users/person/${longSeg}/main.o`;
    const cp = pathAccessCheckpoint([{ path: full, access: "write", folder: false }]);
    const view = render(() => (
      <ApprovalCard
        checkpoint={cp}
        resolving={false}
        onToolApproval={vi.fn()}
        onContentApply={vi.fn()}
      />
    ));
    const btn = view.getByRole("button", { name: `/Users/person/${longSeg}` });
    expect(btn.textContent).toContain("…");
    expect(btn.textContent?.endsWith("/")).toBe(true);
  });

  it("uses exact-folder note for exact folders, consistent folder phrasing, and scoped once labels", () => {
    const readFile: ApprovalPathSubject = {
      path: "/harness/pw-ua/notes.txt",
      access: "read",
      folder: false,
    };
    const writeFile: ApprovalPathSubject = {
      path: "/harness/pw-ua/notes.txt",
      access: "write",
      folder: false,
    };
    expect(pathSubjectsSummary([readFile], [0])).toBe("reads `/harness/pw-ua/notes.txt` only");
    expect(pathSubjectsSummary([readFile], [1])).toBe("reads anything in `/harness/pw-ua/`");
    expect(pathSubjectsSummary([writeFile], [0])).toBe("writes to `/harness/pw-ua/notes.txt` only");
    expect(pathSubjectsSummary([readFile, writeFile], [0, 1])).toBe(
      "reads `/harness/pw-ua/notes.txt` only · writes anything in `/harness/pw-ua/`",
    );

    const deep40 = "/" + Array.from({ length: 40 }, (_, i) => `dir${String(i).padStart(2, "0")}`).join("/");
    const deepSummary = pathSubjectsSummary([{ path: deep40, access: "write", folder: false }], [0]);
    expect(deepSummary).toContain("`…/");
    expect(deepSummary).toContain("/dir39` only");

    expect(pathPrimaryButtonLabel([writeFile], [0], "Allow once", "once")).toBe(
      "Allow notes.txt once",
    );
    expect(pathPrimaryButtonLabel([writeFile], [1], "Allow once", "once")).toBe(
      "Allow pw-ua/ once",
    );

    const cp = pathAccessCheckpoint([
      {
        path: "/harness/home/.ssh",
        access: "write",
        folder: true,
        exact: true,
      },
    ]);
    const view = render(() => (
      <ApprovalCard
        checkpoint={cp}
        resolving={false}
        onToolApproval={vi.fn()}
        onContentApply={vi.fn()}
      />
    ));
    expect(view.getByTestId("approval-path-exact-note-0").textContent).toContain(
      "This folder holds key or credential files and is granted only as named.",
    );
  });
});
