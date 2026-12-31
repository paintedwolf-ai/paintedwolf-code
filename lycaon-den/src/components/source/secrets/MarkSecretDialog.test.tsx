// @vitest-environment jsdom
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { Errored, createSignal, flush } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import { MarkSecretFailure } from "./mark-secret-failure.ts";
import { SECRET_SPAN_COPY } from "./secret-span-copy.ts";
import { MarkSecretDialog, type MarkSecretTarget } from "./MarkSecretDialog.tsx";

function target(overrides: Partial<MarkSecretTarget> = {}): MarkSecretTarget {
  return {
    path: ".env",
    line: 22,
    dirty: false,
    preview: vi.fn(async () => ({
      eligible: true,
      start: 0,
      end: 36,
      rune_length: 36,
      byte_length: 36,
      shape: "a1b2c3a1-a1b2-1231-a1b2-a1b2c3a1b2c3 (36 characters)",
      trimmed_leading: 1,
      trimmed_trailing: 1,
    })),
    mark: vi.fn(async () => "Stripe test key"),
    ...overrides,
  };
}

function open(overrides: Partial<MarkSecretTarget> = {}) {
  // The dialog portals to document.body, so queries go through `screen`.
  const captured = target(overrides);
  return render(() => (
    <MarkSecretDialog
      target={captured}
      onClose={vi.fn()}
      onMarked={vi.fn()}
      onError={vi.fn()}
    />
  ));
}

describe("MarkSecretDialog ineligible preview", () => {
  it("says a managed secret already protects the selection", async () => {
    open({
      preview: vi.fn(async () => ({
        eligible: false,
        reason: "already_protected" as const,
        start: 0,
        end: 24,
        rune_length: 24,
        byte_length: 24,
      })),
    });
    const refusal = await screen.findByRole("alert");
    expect(refusal.textContent).toBe(SECRET_SPAN_COPY.sheetAlreadyProtected);
  });
});

/** Revision conflicts appear in the dialog without replacing the file stage. */
describe("MarkSecretDialog refused preview", () => {
  it("reports the refusal in the sheet instead of reaching the stage boundary", async () => {
    const stageFailed = vi.fn();
    const captured = target({
      preview: vi.fn(async () => {
        throw new MarkSecretFailure("That file changed while the sheet was open.");
      }),
    });
    render(() => (
      <Errored
        fallback={(err) => {
          stageFailed(err);
          return <p data-testid="stage-boundary">Reload view</p>;
        }}
      >
        <MarkSecretDialog
          target={captured}
          onClose={vi.fn()}
          onMarked={vi.fn()}
          onError={vi.fn()}
        />
      </Errored>
    ));

    const refusal = await screen.findByTestId("mark-secret-preview-error");
    expect(refusal.textContent).toContain("That file changed");
    expect(stageFailed).not.toHaveBeenCalled();
    expect(screen.queryByTestId("stage-boundary")).toBeNull();
    expect((screen.getByTestId("mark-secret-submit") as HTMLButtonElement).disabled).toBe(
      true,
    );
  });
});

describe("MarkSecretDialog layout", () => {
  it("puts every field in a scrollable body between the header and the footer", () => {
    open();
    const dialog = screen.getByTestId("mark-secret-dialog");
    const body = dialog.querySelector(".den-dialog__body");
    expect(body).toBeTruthy();

    for (const id of ["mark-secret-receipt", "mark-secret-name", "mark-secret-purpose"]) {
      expect(body!.contains(screen.getByTestId(id))).toBe(true);
    }
    const footer = dialog.querySelector(".den-dialog__footer");
    expect(footer).toBeTruthy();
    expect(body!.contains(screen.getByTestId("mark-secret-submit"))).toBe(false);
    expect(body!.contains(screen.getByTestId("mark-secret-origin"))).toBe(false);
  });

  it("frames that body as a scrollport so a cramped window scrolls", () => {
    open();
    const body = screen.getByTestId("mark-secret-dialog").querySelector(".den-dialog__body");
    expect(body?.getAttribute("data-den-scrollport")).toBe("y");
    expect(body?.querySelector(":scope > .den-scrollport__viewport")).toBeTruthy();
  });

  it("states the captured length once", async () => {
    open();
    const receipt = screen.getByTestId("mark-secret-receipt");
    await waitFor(() => expect(receipt.textContent).toContain("36 characters"));
    const occurrences = receipt.textContent?.match(/36 characters/g) ?? [];
    expect(occurrences).toHaveLength(1);
  });

  it("requires a name and purpose and leaves composition Enter to the input method", async () => {
    const mark = vi.fn(async () => "Registry key");
    open({ mark });
    const submit = screen.getByTestId("mark-secret-submit");
    await waitFor(() =>
      expect(screen.getByTestId("mark-secret-receipt").textContent).toContain("36 characters"),
    );
    expect((submit as HTMLButtonElement).disabled).toBe(true);
    fireEvent.input(screen.getByTestId("mark-secret-name"), { target: { value: "Registry key" } });
    flush();
    expect((submit as HTMLButtonElement).disabled).toBe(true);
    fireEvent.input(screen.getByTestId("mark-secret-purpose"), { target: { value: "Publish packages" } });
    flush();
    expect((submit as HTMLButtonElement).disabled).toBe(false);
    const input = screen.getByTestId("mark-secret-name");
    for (const composition of [{ isComposing: true }, { keyCode: 229 }]) {
      fireEvent.keyDown(input, { key: "Enter", ...composition });
      expect(mark).not.toHaveBeenCalled();
    }
    fireEvent.keyDown(input, { key: "Enter" });
    await waitFor(() => expect(mark).toHaveBeenCalledOnce());
  });

  it("hides stale trimmed preview while untrimmed preview is pending", async () => {
    let resolveUntrimmed!: (value: {
      eligible: boolean;
      start: number;
      end: number;
      shape: string;
      rune_length: number;
      byte_length: number;
      trimmed_leading: number;
      trimmed_trailing: number;
    }) => void;
    const untrimmed = new Promise<{
      eligible: boolean;
      start: number;
      end: number;
      shape: string;
      rune_length: number;
      byte_length: number;
      trimmed_leading: number;
      trimmed_trailing: number;
    }>((resolve) => {
      resolveUntrimmed = resolve;
    });
    const t: MarkSecretTarget = {
      path: "config.env",
      line: 3,
      dirty: false,
      preview: vi.fn((trim: boolean) =>
        trim
          ? Promise.resolve({
              eligible: true,
              start: 0,
              end: 12,
              shape: "TRIMMED_SHAPE",
              rune_length: 12,
              byte_length: 12,
              trimmed_leading: 2,
              trimmed_trailing: 0,
            })
          : untrimmed,
      ),
      mark: vi.fn(async () => "API_KEY"),
    };

    render(() => (
      <MarkSecretDialog
        target={t}
        onClose={vi.fn()}
        onMarked={vi.fn()}
        onError={vi.fn()}
      />
    ));

    await waitFor(() =>
      expect(screen.getByTestId("mark-secret-receipt").textContent).toContain("TRIMMED_SHAPE"),
    );

    fireEvent.input(screen.getByTestId("mark-secret-name"), { target: { value: "API_KEY" } });
    fireEvent.input(screen.getByTestId("mark-secret-purpose"), { target: { value: "Production key" } });
    flush();
    expect((screen.getByTestId("mark-secret-submit") as HTMLButtonElement).disabled).toBe(false);

    fireEvent.click(screen.getByTestId("mark-secret-trim-toggle"));
    flush();
    expect(screen.getByTestId("mark-secret-receipt").textContent).not.toContain("TRIMMED_SHAPE");
    expect((screen.getByTestId("mark-secret-submit") as HTMLButtonElement).disabled).toBe(true);

    resolveUntrimmed({
      eligible: true,
      start: 0,
      end: 14,
      shape: "UNTRIMMED_SHAPE",
      rune_length: 14,
      byte_length: 14,
      trimmed_leading: 0,
      trimmed_trailing: 0,
    });
    await waitFor(() =>
      expect(screen.getByTestId("mark-secret-receipt").textContent).toContain("UNTRIMMED_SHAPE"),
    );
    expect((screen.getByTestId("mark-secret-submit") as HTMLButtonElement).disabled).toBe(false);
  });

  it("guards onMarked, onClose, and onError against stale success, failure, and same-target reopen", async () => {
    let resolveA!: (name: string) => void;
    const markA = new Promise<string>((resolve) => {
      resolveA = resolve;
    });
    const targetA: MarkSecretTarget = {
      path: "a.env",
      line: 1,
      dirty: false,
      preview: vi.fn(async () => ({
        eligible: true,
        start: 0,
        end: 10,
        shape: "SHAPE_A",
        rune_length: 10,
        byte_length: 10,
        trimmed_leading: 0,
        trimmed_trailing: 0,
      })),
      mark: vi.fn(() => markA),
    };

    let rejectSameFirst!: (err: Error) => void;
    const sameFirst = new Promise<string>((_res, rej) => {
      rejectSameFirst = rej;
    });
    let resolveSameSecond!: (name: string) => void;
    const sameSecond = new Promise<string>((res) => {
      resolveSameSecond = res;
    });
    let sameCalls = 0;
    const targetB: MarkSecretTarget = {
      path: "b.env",
      line: 2,
      dirty: false,
      preview: vi.fn(async () => ({
        eligible: true,
        start: 0,
        end: 10,
        shape: "SHAPE_B",
        rune_length: 10,
        byte_length: 10,
        trimmed_leading: 0,
        trimmed_trailing: 0,
      })),
      mark: vi.fn(() => {
        sameCalls += 1;
        return sameCalls === 1 ? sameFirst : sameSecond;
      }),
    };

    const [activeTarget, setActiveTarget] = createSignal<MarkSecretTarget | null>(targetA);
    const onClose = vi.fn(() => setActiveTarget(null));
    const onMarked = vi.fn();
    const onError = vi.fn();

    render(() => (
      <MarkSecretDialog
        target={activeTarget()}
        onClose={onClose}
        onMarked={onMarked}
        onError={onError}
      />
    ));

    await waitFor(() =>
      expect(screen.getByTestId("mark-secret-receipt").textContent).toContain("SHAPE_A"),
    );
    fireEvent.input(screen.getByTestId("mark-secret-name"), { target: { value: "KEY_A" } });
    fireEvent.input(screen.getByTestId("mark-secret-purpose"), { target: { value: "Purpose A" } });
    flush();
    fireEvent.click(screen.getByTestId("mark-secret-submit"));
    flush();

    // Close target A while markA is in-flight, open target B and enter draft values
    fireEvent.click(screen.getByTestId("mark-secret-cancel"));
    flush();
    flush(() => setActiveTarget(targetB));
    await waitFor(() =>
      expect(screen.getByTestId("mark-secret-receipt").textContent).toContain("SHAPE_B"),
    );
    fireEvent.input(screen.getByTestId("mark-secret-name"), { target: { value: "KEY_B" } });
    fireEvent.input(screen.getByTestId("mark-secret-purpose"), { target: { value: "Purpose B" } });
    flush();

    // Late success from target A must not call onMarked, dismiss target B, or wipe target B's inputs
    resolveA("KEY_A");
    await new Promise((r) => setTimeout(r, 0));
    flush();
    expect(onMarked).not.toHaveBeenCalled();
    expect(onClose).toHaveBeenCalledTimes(1);
    expect(screen.getByTestId("mark-secret-dialog")).toBeTruthy();
    expect((screen.getByTestId("mark-secret-name") as HTMLInputElement).value).toBe("KEY_B");

    // Submit target B, close, reopen the SAME targetB reference, and submit again
    fireEvent.click(screen.getByTestId("mark-secret-submit"));
    flush();
    fireEvent.click(screen.getByTestId("mark-secret-cancel"));
    flush();
    flush(() => setActiveTarget(targetB));
    await waitFor(() =>
      expect(screen.getByTestId("mark-secret-receipt").textContent).toContain("SHAPE_B"),
    );
    fireEvent.input(screen.getByTestId("mark-secret-name"), { target: { value: "KEY_B2" } });
    fireEvent.input(screen.getByTestId("mark-secret-purpose"), { target: { value: "Purpose B2" } });
    flush();
    fireEvent.click(screen.getByTestId("mark-secret-submit"));
    flush();

    // Late rejection from first targetB submit must not call onError or re-enable submit on the active second submit
    rejectSameFirst(new Error("stale error"));
    await new Promise((r) => setTimeout(r, 0));
    flush();
    expect(onError).not.toHaveBeenCalled();
    expect((screen.getByTestId("mark-secret-submit") as HTMLButtonElement).disabled).toBe(true);

    // Current-session positive control: second submit succeeds cleanly
    resolveSameSecond("KEY_B2");
    await waitFor(() => expect(onMarked).toHaveBeenCalledExactlyOnceWith("KEY_B2"));
    expect(screen.queryByTestId("mark-secret-dialog")).toBeNull();
  });

  it.each(["resolve", "reject"] as const)(
    "resets submitting and draft state on direct non-null A->B target replacement when stale A %s",
    async (settlement) => {
    let resolveA!: (name: string) => void;
    let rejectA!: (err: Error) => void;
    const markA = new Promise<string>((resolve, reject) => {
      resolveA = resolve;
      rejectA = reject;
    });
    const targetA: MarkSecretTarget = {
      path: "a.env",
      line: 1,
      dirty: false,
      preview: vi.fn(async () => ({
        eligible: true,
        start: 0,
        end: 10,
        shape: "SHAPE_A",
        rune_length: 10,
        byte_length: 10,
        trimmed_leading: 0,
        trimmed_trailing: 0,
      })),
      mark: vi.fn(() => markA),
    };
    let resolveB!: (name: string) => void;
    const markBPromise = new Promise<string>((resolve) => {
      resolveB = resolve;
    });
    const markB = vi.fn(() => markBPromise);
    const targetB: MarkSecretTarget = {
      path: "b.env",
      line: 2,
      dirty: false,
      preview: vi.fn(async () => ({
        eligible: true,
        start: 0,
        end: 10,
        shape: "SHAPE_B",
        rune_length: 10,
        byte_length: 10,
        trimmed_leading: 0,
        trimmed_trailing: 0,
      })),
      mark: markB,
    };

    const [activeTarget, setActiveTarget] = createSignal<MarkSecretTarget | null>(targetA);
    const onClose = vi.fn(() => setActiveTarget(null));
    const onMarked = vi.fn();
    const onError = vi.fn();

    render(() => (
      <MarkSecretDialog
        target={activeTarget()}
        onClose={onClose}
        onMarked={onMarked}
        onError={onError}
      />
    ));

    await waitFor(() =>
      expect(screen.getByTestId("mark-secret-receipt").textContent).toContain("SHAPE_A"),
    );
    fireEvent.input(screen.getByTestId("mark-secret-name"), { target: { value: "DRAFT_A" } });
    fireEvent.input(screen.getByTestId("mark-secret-purpose"), { target: { value: "Purpose A" } });
    flush();
    fireEvent.click(screen.getByTestId("mark-secret-submit"));
    flush();
    expect((screen.getByTestId("mark-secret-submit") as HTMLButtonElement).disabled).toBe(true);

    // Direct non-null A -> B swap without intermediate null
    flush(() => setActiveTarget(targetB));
    await waitFor(() =>
      expect(screen.getByTestId("mark-secret-receipt").textContent).toContain("SHAPE_B"),
    );
    expect((screen.getByTestId("mark-secret-name") as HTMLInputElement).value).toBe("");
    expect((screen.getByTestId("mark-secret-purpose") as HTMLInputElement).value).toBe("");

    // B is independently usable and submits BEFORE stale A settles
    fireEvent.input(screen.getByTestId("mark-secret-name"), { target: { value: "KEY_B" } });
    fireEvent.input(screen.getByTestId("mark-secret-purpose"), { target: { value: "Purpose B" } });
    flush();
    expect((screen.getByTestId("mark-secret-submit") as HTMLButtonElement).disabled).toBe(false);
    fireEvent.click(screen.getByTestId("mark-secret-submit"));
    flush();
    expect(markB).toHaveBeenCalledTimes(1);
    expect((screen.getByTestId("mark-secret-submit") as HTMLButtonElement).disabled).toBe(true);

    // Stale A settlement while B is in flight must not disturb B
    if (settlement === "resolve") resolveA("DRAFT_A");
    else rejectA(new Error("stale A failure"));
    await new Promise((r) => setTimeout(r, 0));
    flush();
    expect(onMarked).not.toHaveBeenCalled();
    expect(onClose).not.toHaveBeenCalled();
    expect(onError).not.toHaveBeenCalled();
    expect((screen.getByTestId("mark-secret-submit") as HTMLButtonElement).disabled).toBe(true);

    // B settles cleanly
    resolveB("KEY_B");
    await waitFor(() => expect(onMarked).toHaveBeenCalledExactlyOnceWith("KEY_B"));
    expect(onClose).toHaveBeenCalledTimes(1);
    expect(onError).not.toHaveBeenCalled();
  });

  it("shows chat scope copy for chat-scoped targets and project scope copy for project-scoped targets", async () => {
    const chatTarget = target({ path: "Message draft", scope: "chat" });
    const projectTarget = target({ path: ".env", scope: "project" });
    const [activeTarget, setActiveTarget] = createSignal<MarkSecretTarget | null>(chatTarget);

    render(() => (
      <MarkSecretDialog
        target={activeTarget()}
        onClose={vi.fn()}
        onMarked={vi.fn()}
        onError={vi.fn()}
      />
    ));

    const dialog = await screen.findByTestId("mark-secret-dialog");
    expect(dialog.textContent).not.toContain("every chat in this project");
    expect(dialog.textContent).toContain("only this chat");
    expect(dialog.textContent).not.toContain("The file is not modified");

    flush(() => setActiveTarget(projectTarget));
    await waitFor(() =>
      expect(screen.getByTestId("mark-secret-dialog").textContent).toContain(
        "every chat in this project",
      ),
    );
    expect(screen.getByTestId("mark-secret-dialog").textContent).toContain(
      "The file is not modified",
    );
  });

  it("delivers an unresolved cleanup warning after dismissal without resetting a newer dialog", async () => {
    let rejectFirst!: (err: unknown) => void;
    const markFirst = vi.fn(() => new Promise<string>((_res, rej) => { rejectFirst = rej; }));
    const markSecond = vi.fn(async () => "KEY_B");
    const onError = vi.fn();
    const onMarked = vi.fn();
    const targetA = target({ path: "Message draft", scope: "chat", mark: markFirst });
    const targetB = target({ path: ".env", scope: "project", mark: markSecond });
    const [activeTarget, setActiveTarget] = createSignal<MarkSecretTarget | null>(targetA);

    render(() => (
      <MarkSecretDialog
        target={activeTarget()}
        onClose={() => setActiveTarget(null)}
        onMarked={onMarked}
        onError={onError}
      />
    ));

    await screen.findByTestId("mark-secret-dialog");
    await waitFor(() => expect(screen.getByTestId("mark-secret-receipt").textContent).toContain("36 characters"));
    fireEvent.input(screen.getByTestId("mark-secret-name"), { target: { value: "KEY_A" } });
    fireEvent.input(screen.getByTestId("mark-secret-purpose"), { target: { value: "Purpose A" } });
    flush();
    fireEvent.click(screen.getByTestId("mark-secret-submit"));
    await waitFor(() => expect(markFirst).toHaveBeenCalledTimes(1));

    // Dismiss A and open B before A settles with an unresolved cleanup failure.
    flush(() => setActiveTarget(null));
    flush(() => setActiveTarget(targetB));
    await screen.findByTestId("mark-secret-dialog");
    await waitFor(() => expect(screen.getByTestId("mark-secret-receipt").textContent).toContain("36 characters"));
    fireEvent.input(screen.getByTestId("mark-secret-name"), { target: { value: "KEY_B" } });
    fireEvent.input(screen.getByTestId("mark-secret-purpose"), { target: { value: "Purpose B" } });
    flush();

    rejectFirst(new MarkSecretFailure(SECRET_SPAN_COPY.markLeftSecretActive, { unresolvedCleanup: true }));
    await waitFor(() => expect(onError).toHaveBeenCalledExactlyOnceWith(SECRET_SPAN_COPY.markLeftSecretActive));

    // Dialog B remains intact with its inputs and submits cleanly.
    expect((screen.getByTestId("mark-secret-name") as HTMLInputElement).value).toBe("KEY_B");
    expect((screen.getByTestId("mark-secret-submit") as HTMLButtonElement).disabled).toBe(false);
    fireEvent.click(screen.getByTestId("mark-secret-submit"));
    await waitFor(() => expect(onMarked).toHaveBeenCalledExactlyOnceWith("KEY_B"));
  });
});
