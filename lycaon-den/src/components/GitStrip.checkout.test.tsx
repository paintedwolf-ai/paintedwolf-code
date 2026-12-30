import { assertNamedControl } from "../test/controls.ts";
import { afterEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import axe from "axe-core";
import { GitStrip } from "./GitStrip.tsx";
import { loadFailed, loaded, type LoadState } from "../store/load-state.ts";
import type {
  GitBranchEntry,
  GitRepoEntry,
  GitWorktreeView,
} from "../api/types.ts";
import type { GitWorkspaceStatus } from "../chat/actions/git-workspace-status.ts";

// Complete the DOM publication between separate user actions.
function click(element: HTMLElement) {
  fireEvent.click(element);
  flush();
}

function inputEvent(element: HTMLElement, init: Parameters<typeof fireEvent.input>[1]) {
  fireEvent.input(element, init);
  flush();
}

const axeRunOnly = {
  type: "tag" as const,
  values: ["wcag2a", "wcag2aa"],
};

async function assertNoAxeViolations(root: HTMLElement): Promise<void> {
  const results = await axe.run(root, { runOnly: axeRunOnly });
  const summary = results.violations
    .map(
      (v) =>
        `${v.id} (${v.impact ?? "n/a"}): ${v.help} — ${v.nodes
          .map((n) => n.target.join(" "))
          .join("; ")}`,
    )
    .join("\n");
  expect(results.violations, summary || "axe violations").toEqual([]);
}

const unboundWorktree: GitWorktreeView = {
  bound: false,
  session_id: "11111111-1111-4111-8111-111111111111",
  dirty: false,
  ahead_of_base: 0,
  behind_base: 0,
};

const boundWorktree: GitWorktreeView = {
  bound: true,
  session_id: unboundWorktree.session_id,
  repo_id: "rtest",
  label: "app",
  branch: "session/11111111-1111-4111-8111-111111111111",
  base_branch: "main",
  state: "ready",
  dirty: false,
  ahead_of_base: 2,
  behind_base: 0,
};

const staleWorktree: GitWorktreeView = {
  ...boundWorktree,
  state: "stale",
  path: "/tmp/missing-wt",
  ahead_of_base: 0,
};

const noop = () => {};
const noDraft = () => Promise.resolve("");
const noBranches = (): Promise<GitBranchEntry[]> => Promise.resolve([]);

const base = {
  onInit: noop as (rootId: string) => void,
  onCommit: async () => true,
  onStash: noop,
  onDraftMessage: noDraft,
  onListBranches: noBranches,
  onCheckout: async () => {},
  onDiscard: noop,
  onPush: noop,
  onPull: noop,
  onGroupCommit: noop,
  onScopePin: noop as (
    pin: import("./git-repo-scope.ts").GitScope | null,
  ) => void,
  onSelectRepo: noop as (repoId: string) => void,
};

function worktreeBase(view: GitWorktreeView = unboundWorktree) {
  return {
    ...base,
    sessionId: unboundWorktree.session_id,
    onRefreshWorktree: async () => view,
    onBindWorktree: async () => boundWorktree,
    onLandWorktree: async () => ({
      landed: true,
      base_branch: "main",
      commits: 2,
      reason: "",
      conflicts: [],
    }),
    onUnbindWorktree: async () => {},
  };
}

const dirty: GitWorkspaceStatus = {
  available: true,
  repo_id: "rtest",
  root_ids: ["root-1"],
  branch: "main",
  head_short: "abc12345",
  ahead: 0,
  behind: 0,
  dirty: true,
  staged_count: 1,
  unstaged_count: 1,
  changed_count: 2,
  files: [
    {
      path: "src/api/auth.go",
      status: " M",
      root_id: "root-1",
      root_relative_path: "src/api/auth.go",
    },
    {
      path: "src/ui/login.tsx",
      status: "??",
      root_id: "root-1",
      root_relative_path: "src/ui/login.tsx",
    },
  ],
};

function repo(
  overrides: Partial<GitRepoEntry> & Pick<GitRepoEntry, "repo_id" | "label">,
): GitRepoEntry {
  return {
    available: true,
    root_ids: ["root-1"],
    ahead: 0,
    behind: 0,
    dirty: false,
    staged_count: 0,
    unstaged_count: 0,
    changed_count: 0,
    ...overrides,
  };
}

const alpha = repo({
  repo_id: "ra",
  label: "alpha",
  branch: "main",
  staged_count: 1,
  unstaged_count: 2,
  dirty: true,
});
const beta = repo({
  repo_id: "rb",
  label: "beta",
  branch: "feat",
  root_ids: ["root-2"],
  staged_count: 4,
  dirty: true,
});

describe("GitStrip checkout flow", () => {
  afterEach(() => vi.useRealTimers());

  async function openBranchMenu() {
    const button = screen.getByTestId("git-branch");
    await waitFor(() =>
      expect(button.getAttribute("aria-disabled")).toBeNull(),
    );
    click(button);
    await waitFor(() => screen.getByTestId("git-branches"));
  }
  async function openWorktreeForm() {
    await openBranchMenu();
    click(screen.getByTestId("git-worktree-bind-open"));
    await waitFor(() =>
      assertNamedControl(screen.getByTestId("git-checkout-create-modal"), "dialog"),
    );
  }

  it("shows one entry point and distinguishes current location from creation", async () => {
    render(() => <GitStrip {...worktreeBase()} status={loaded(dirty)} />);
    await waitFor(() =>
      expect(screen.getByTestId("git-checkout-mode-project")).toBeTruthy(),
    );
    expect(screen.queryByTestId("git-worktree-bind-open")).toBeNull();
    await openWorktreeForm();
    assertNamedControl(screen.getByTestId("git-checkout-create-modal"), "dialog");
    expect(screen.getByTestId("git-checkout-facts").textContent).toContain("main");
    expect(screen.getByTestId("git-worktree-notice").textContent).toContain("2");
    expect(
      (screen.getByTestId("git-worktree-branch") as HTMLInputElement).value,
    ).toBe("");
    expect(
      (screen.getByTestId("git-worktree-create") as HTMLButtonElement)
        .disabled,
    ).toBe(true);
    expect(screen.getByTestId("git-branch").textContent).toContain("main");
  });

  it("Cancel and Escape close creation without mutation and return focus", async () => {
    const bind = vi.fn(async () => boundWorktree);
    render(() => (
      <GitStrip
        {...worktreeBase()}
        status={loaded(dirty)}
        onBindWorktree={bind}
      />
    ));
    await openWorktreeForm();
    await waitFor(() =>
      expect(document.activeElement).toBe(
        screen.getByTestId("git-worktree-branch"),
      ),
    );
    inputEvent(screen.getByTestId("git-worktree-branch"), {
      target: { value: "feature/hello" },
    });
    click(screen.getByTestId("git-checkout-cancel"));
    expect(screen.queryByRole("dialog")).toBeNull();
    await waitFor(() =>
      expect(document.activeElement).toBe(screen.getByTestId("git-branch")),
    );
    await openWorktreeForm();
    expect(
      (screen.getByTestId("git-worktree-branch") as HTMLInputElement).value,
    ).toBe("");
    fireEvent.keyDown(screen.getByTestId("git-worktree-branch"), {
      key: "Escape",
    });
    flush();
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(bind).not.toHaveBeenCalled();
  });

  it("returns focus to the branch trigger while a background refresh holds it", async () => {
    const [busy, setBusy] = createSignal(false);
    const onListBranches = vi.fn(noBranches);
    render(() => (
      <GitStrip
        {...worktreeBase()}
        status={loaded(dirty)}
        busy={busy}
        onListBranches={onListBranches}
      />
    ));
    await openWorktreeForm();
    setBusy(true);
    fireEvent.keyDown(screen.getByTestId("git-worktree-branch"), {
      key: "Escape",
    });
    flush();
    expect(screen.queryByRole("dialog")).toBeNull();
    const trigger = screen.getByTestId("git-branch");
    expect(trigger.getAttribute("aria-disabled")).toBe("true");
    await waitFor(() => expect(document.activeElement).toBe(trigger));
    click(trigger);
    expect(screen.queryByTestId("git-branches")).toBeNull();
    expect(onListBranches).toHaveBeenCalledOnce();
    setBusy(false);
    flush();
    expect(trigger.getAttribute("aria-disabled")).toBeNull();
    expect(document.activeElement).toBe(trigger);
  });

  it("keeps a failed worktree form and retries the exact named branch", async () => {
    let view = unboundWorktree;
    const bind = vi
      .fn()
      .mockRejectedValueOnce(
        new Error("A branch with that name already exists."),
      )
      .mockImplementationOnce(async () => (view = boundWorktree));
    render(() => (
      <GitStrip
        {...worktreeBase()}
        status={loaded(dirty)}
        onRefreshWorktree={async () => view}
        onBindWorktree={bind}
      />
    ));
    await openWorktreeForm();
    inputEvent(screen.getByTestId("git-worktree-branch"), {
      target: { value: " feature/login " },
    });
    fireEvent.submit(
      screen.getByTestId("git-worktree-branch").closest("form")!,
    );
    await waitFor(() =>
      expect(screen.getByRole("alert").textContent).toContain(
        "already exists",
      ),
    );
    expect(
      (screen.getByTestId("git-worktree-branch") as HTMLInputElement).value,
    ).toBe(" feature/login ");
    inputEvent(screen.getByTestId("git-worktree-branch"), {
      target: { value: "feature/login-2" },
    });
    fireEvent.submit(
      screen.getByTestId("git-worktree-branch").closest("form")!,
    );
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(bind.mock.calls).toEqual([
      ["rtest", "feature/login"],
      ["rtest", "feature/login-2"],
    ]);
    expect(screen.getByTestId("git-checkout-mode-worktree")).toBeTruthy();
  });

  it("keeps branch creation open after checkout failure", async () => {
    const checkout = vi
      .fn()
      .mockRejectedValue(new Error("Invalid branch name"));
    render(() => (
      <GitStrip {...base} status={loaded(dirty)} onCheckout={checkout} />
    ));
    await openBranchMenu();
    click(screen.getByTestId("git-new-branch-open"));
    inputEvent(screen.getByTestId("git-new-branch"), {
      target: { value: "bad..name" },
    });
    fireEvent.submit(
      screen.getByTestId("git-new-branch").closest("form")!,
    );
    await waitFor(() =>
      expect(screen.getByRole("alert").textContent).toContain(
        "Invalid branch name",
      ),
    );
    expect(screen.getByTestId("git-new-branch-notice")).toBeTruthy();
    expect(checkout).toHaveBeenCalledWith("bad..name", true);
  });

  it("loads, filters, and retries branches without losing the creation choices", async () => {
    const list = vi
      .fn()
      .mockRejectedValueOnce(new Error("Repository unavailable"))
      .mockResolvedValueOnce([
        { name: "main", current: true },
        { name: "feature/login", current: false },
      ]);
    render(() => (
      <GitStrip
        {...worktreeBase()}
        status={loaded(dirty)}
        onListBranches={list}
      />
    ));
    await openBranchMenu();
    await waitFor(() =>
      expect(screen.getByRole("alert").textContent).toContain(
        "Repository unavailable",
      ),
    );
    expect(screen.getByTestId("git-worktree-bind-open")).toBeTruthy();
    click(assertNamedControl(screen.getByTestId("retry-branches"), "button"));
    await waitFor(() =>
      expect(screen.getAllByTestId("git-branch-item")).toHaveLength(2),
    );
    inputEvent(screen.getByTestId("git-branch-search"), {
      target: { value: "LOGIN" },
    });
    expect(screen.getAllByTestId("git-branch-item")).toHaveLength(1);
    inputEvent(screen.getByTestId("git-branch-search"), {
      target: { value: "missing" },
    });
  });

  it("does not submit twice while a checkout is pending", async () => {
    let finish!: () => void;
    const checkout = vi.fn(
      () =>
        new Promise<void>((resolve) => {
          finish = resolve;
        }),
    );
    render(() => (
      <GitStrip {...base} status={loaded(dirty)} onCheckout={checkout} />
    ));
    await openBranchMenu();
    click(screen.getByTestId("git-new-branch-open"));
    inputEvent(screen.getByTestId("git-new-branch"), {
      target: { value: "feature/new" },
    });
    const form = screen.getByTestId("git-new-branch").closest("form")!;
    fireEvent.submit(form);
    fireEvent.submit(form);
    expect(checkout).toHaveBeenCalledTimes(1);
    fireEvent.keyDown(screen.getByTestId("git-new-branch"), {
      key: "Escape",
    });
    expect(screen.getByRole("dialog")).toBeTruthy();
    finish();
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await waitFor(() => expect(document.activeElement).toBe(screen.getByTestId("git-branch")));
  });

  it("disables branch options while Git is busy or the entry matches the active branch", async () => {
    const [busy, setBusy] = createSignal(false);
    const checkout = vi.fn(async () => {});
    const list = vi.fn(async () => [
      { name: "main", current: false },
      { name: "feature/other", current: false },
    ]);
    render(() => (
      <GitStrip
        {...base}
        status={loaded(dirty)}
        busy={busy}
        onListBranches={list}
        onCheckout={checkout}
      />
    ));
    await openBranchMenu();
    await waitFor(() =>
      expect(screen.getAllByTestId("git-branch-item")).toHaveLength(2),
    );
    const active = screen.getByRole<HTMLButtonElement>("button", { name: "main" });
    const other = screen.getByRole<HTMLButtonElement>("button", { name: "feature/other" });
    expect(active.disabled).toBe(true);
    expect(other.disabled).toBe(false);

    setBusy(true);
    await waitFor(() => expect(other.disabled).toBe(true));
    click(other);
    expect(checkout).not.toHaveBeenCalled();

    setBusy(false);
    await waitFor(() => expect(other.disabled).toBe(false));
    click(other);
    await waitFor(() => expect(checkout).toHaveBeenCalledWith("feature/other", false));
  });

  it("ignores an old chat's delayed worktree response", async () => {
    let resolveOld!: (view: GitWorktreeView) => void;
    const [session, setSession] = createSignal(unboundWorktree.session_id);
    const refresh = vi
      .fn()
      .mockImplementationOnce(
        () =>
          new Promise<GitWorktreeView>((resolve) => {
            resolveOld = resolve;
          }),
      )
      .mockResolvedValue(unboundWorktree);
    render(() => (
      <GitStrip
        {...worktreeBase()}
        sessionId={session()}
        onRefreshWorktree={refresh}
        status={loaded(dirty)}
      />
    ));
    setSession("another-chat");
    await waitFor(() =>
      expect(screen.getByTestId("git-checkout-mode-project")).toBeTruthy(),
    );
    resolveOld(boundWorktree);
    await Promise.resolve();
    expect(screen.getByTestId("git-checkout-mode-project")).toBeTruthy();
  });

  it("closes drafts when the chat changes and ignores callback identity changes", async () => {
    const first = vi.fn(async () => unboundWorktree);
    const second = vi.fn(async () => unboundWorktree);
    const [callback, setCallback] = createSignal(() => first);
    const [session, setSession] = createSignal(unboundWorktree.session_id);
    render(() => (
      <GitStrip
        {...worktreeBase()}
        sessionId={session()}
        onRefreshWorktree={callback()}
        status={loaded(dirty)}
      />
    ));
    await openWorktreeForm();
    setCallback(() => second);
    flush();
    await Promise.resolve();
    expect(second).not.toHaveBeenCalled();
    setSession("another-chat");
    await waitFor(() => expect(second).toHaveBeenCalledTimes(1));
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("keeps an entered branch name across status refreshes for the same repository", async () => {
    const [status, setStatus] = createSignal(dirty);
    render(() => <GitStrip {...worktreeBase()} status={loaded(status())} />);
    await openWorktreeForm();
    inputEvent(screen.getByTestId("git-worktree-branch"), {
      target: { value: "feature/in-progress" },
    });
    setStatus({ ...dirty, changed_count: 3 });
    await waitFor(() =>
      expect(screen.getByTestId("git-worktree-notice").textContent).toContain("3"),
    );
    expect(
      (screen.getByTestId("git-worktree-branch") as HTMLInputElement).value,
    ).toBe("feature/in-progress");
  });

  it("refreshes merge counts after git status changes", async () => {
    const refresh = vi
      .fn()
      .mockResolvedValueOnce({ ...boundWorktree, ahead_of_base: 0 })
      .mockResolvedValue(boundWorktree);
    const [status, setStatus] = createSignal(dirty);
    render(() => (
      <GitStrip
        {...worktreeBase()}
        status={loaded(status())}
        onRefreshWorktree={refresh}
      />
    ));
    await waitFor(() =>
      expect(
        (screen.getByTestId("git-worktree-land") as HTMLButtonElement)
          .disabled,
      ).toBe(true),
    );
    setStatus({ ...dirty, head_short: "new-commit" });
    await waitFor(() =>
      expect(
        (screen.getByTestId("git-worktree-land") as HTMLButtonElement)
          .disabled,
      ).toBe(false),
    );
  });

  it("names the merge destination, preserves the worktree, and renders conflict paths as text", async () => {
    const merge = vi.fn(async () => ({
      landed: false,
      base_branch: "main",
      commits: 0,
      reason: "conflict",
      conflicts: ["pkg/a.go"],
    }));
    render(() => (
      <GitStrip
        {...worktreeBase(boundWorktree)}
        status={loaded(dirty)}
        onLandWorktree={merge}
      />
    ));
    await waitFor(() => screen.getByTestId("git-worktree-land"));
    click(screen.getByTestId("git-worktree-land"));
    expect(screen.getByTestId("git-worktree-land-description")).toBeTruthy();
    click(screen.getByTestId("git-worktree-land-confirm"));
    await waitFor(() => screen.getByTestId("git-worktree-result"));
    expect(screen.getByTestId("git-worktree-result").textContent).toContain(
      "pkg/a.go",
    );
    expect(
      screen.getByTestId("git-worktree-result").querySelector("a"),
    ).toBeNull();
    expect(screen.getByTestId("git-checkout-mode-worktree")).toBeTruthy();
  });

  it("distinguishes unavailable conflict file names from an empty conflict list", async () => {
    const unavailableMerge = vi.fn(async () => ({
      landed: false,
      base_branch: "main",
      commits: 0,
      reason: "conflict",
      conflicts: [],
      conflicts_unavailable: true,
    }));
    const first = render(() => (
      <GitStrip
        {...worktreeBase(boundWorktree)}
        status={loaded(dirty)}
        onLandWorktree={unavailableMerge}
      />
    ));
    await waitFor(() => screen.getByTestId("git-worktree-land"));
    click(screen.getByTestId("git-worktree-land"));
    click(screen.getByTestId("git-worktree-land-confirm"));
    await waitFor(() => screen.getByTestId("git-worktree-result"));
    expect(screen.getByTestId("git-worktree-result").querySelector("ul")).toBeNull();
    expect(screen.getByTestId("git-worktree-result").textContent).toContain(
      "Conflicting file names could not be read from Git.",
    );
    first.unmount();

    const emptyMerge = vi.fn(async () => ({
      landed: false,
      base_branch: "main",
      commits: 0,
      reason: "conflict",
      conflicts: [],
      conflicts_unavailable: false,
    }));
    const second = render(() => (
      <GitStrip
        {...worktreeBase(boundWorktree)}
        status={loaded(dirty)}
        onLandWorktree={emptyMerge}
      />
    ));
    await waitFor(() => screen.getByTestId("git-worktree-land"));
    click(screen.getByTestId("git-worktree-land"));
    click(screen.getByTestId("git-worktree-land-confirm"));
    await waitFor(() => screen.getByTestId("git-worktree-result"));
    expect(screen.getByTestId("git-worktree-result").querySelector("ul")).toBeNull();
    expect(screen.getByTestId("git-worktree-result").textContent).not.toContain(
      "Conflicting file names could not be read from Git.",
    );
    second.unmount();
  });

  it("returns only after confirmation and says unmerged commits remain on the branch", async () => {
    let view = boundWorktree;
    const remove = vi.fn(async () => { view = unboundWorktree; });
    render(() => (
      <GitStrip
        {...worktreeBase(boundWorktree)}
        onRefreshWorktree={async () => view}
        onUnbindWorktree={remove}
        status={loaded(dirty)}
      />
    ));
    await waitFor(() => screen.getByTestId("git-worktree-unbind"));
    click(screen.getByTestId("git-worktree-unbind"));
    expect(remove).not.toHaveBeenCalled();
    expect(screen.getByTestId("git-worktree-unbind-notice")).toBeTruthy();
    click(screen.getByTestId("git-worktree-unbind-confirm"));
    await waitFor(() =>
      expect(screen.getByTestId("git-checkout-mode-project")).toBeTruthy(),
    );
    expect(remove).toHaveBeenCalledOnce();
  });

  it("keeps missing-worktree recovery available when git status failed", async () => {
    render(() => (
      <GitStrip
        {...worktreeBase(staleWorktree)}
        activeRepoId="rtest"
        status={loadFailed(new Error("Missing checkout"))}
      />
    ));
    await waitFor(() => screen.getByTestId("git-worktree-unbind"));
    expect(screen.getByTestId("git-worktree-stale-status")).toBeTruthy();
    expect(screen.queryByTestId("git-worktree-land")).toBeNull();
  });

  it("does not label another repository as the chat worktree", async () => {
    render(() => (
      <GitStrip
        {...worktreeBase({ ...boundWorktree, repo_id: "ra" })}
        status={loaded({ ...dirty, repo_id: "rb" })}
        repos={[alpha, beta]}
        scopePin={{ kind: "repo", repoId: "rb" }}
      />
    ));
    await waitFor(() =>
      expect(screen.getByTestId("git-checkout-mode-project")).toBeTruthy(),
    );
    expect(screen.getByTestId("git-checkout-location").textContent).toContain(
      "beta",
    );
    expect(screen.queryByTestId("git-worktree-land")).toBeNull();
    await openBranchMenu();
    expect(screen.getByTestId("git-branches-bound-hint").textContent).toContain(
      "app",
    );
    expect(screen.queryByTestId("git-worktree-bind-open")).toBeNull();
  });

  it("reports checkout load failure with retry instead of claiming project-folder mode", async () => {
    const refresh = vi
      .fn()
      .mockRejectedValueOnce(new Error("Checkout unavailable"))
      .mockResolvedValue(unboundWorktree);
    render(() => (
      <GitStrip
        {...worktreeBase()}
        onRefreshWorktree={refresh}
        status={loaded(dirty)}
      />
    ));
    await waitFor(() =>
      expect(screen.getByRole("alert").textContent).toContain(
        "Checkout unavailable",
      ),
    );
    expect(screen.queryByTestId("git-checkout-mode-project")).toBeNull();
    click(screen.getByTestId("git-worktree-retry"));
    await waitFor(() =>
      expect(screen.getByTestId("git-checkout-mode-project")).toBeTruthy(),
    );
  });

  it("keeps an open branch menu while the session's repository resolves and across a same-repo refresh gap", async () => {
    const [repos, setRepos] = createSignal<GitRepoEntry[]>([]);
    const [status, setStatus] = createSignal<LoadState<GitWorkspaceStatus>>(
      loaded({ ...dirty, repo_id: "" }),
    );
    const checkout = vi.fn(async () => {});
    let resolveStaleLoad!: (entries: GitBranchEntry[]) => void;
    const listBranches = vi
      .fn<() => Promise<GitBranchEntry[]>>()
      .mockResolvedValueOnce([
        { name: "main", current: true },
        { name: "feature/other", current: false },
      ])
      .mockImplementationOnce(
        () =>
          new Promise<GitBranchEntry[]>((resolve) => {
            resolveStaleLoad = resolve;
          }),
      )
      .mockResolvedValueOnce([
        { name: "main", current: true },
        { name: "feature/other", current: false },
      ]);
    render(() => (
      <GitStrip
        {...worktreeBase(unboundWorktree)}
        status={status()}
        repos={repos()}
        onListBranches={listBranches}
        onCheckout={checkout}
      />
    ));
    await waitFor(() =>
      expect(screen.getByTestId("git-checkout-mode-project")).toBeTruthy(),
    );
    await openBranchMenu();
    const menu = screen.getByTestId("git-branches");
    expect((screen.getByTestId("git-worktree-bind-open") as HTMLButtonElement).disabled).toBe(true);
    expect((screen.getByTestId("git-new-branch-open") as HTMLButtonElement).disabled).toBe(true);
    expect(listBranches).not.toHaveBeenCalled();

    setRepos([alpha]);
    setStatus(loaded({ ...dirty, repo_id: "ra" }));
    await waitFor(() => {
      expect((screen.getByTestId("git-worktree-bind-open") as HTMLButtonElement).disabled).toBe(false);
      expect((screen.getByTestId("git-new-branch-open") as HTMLButtonElement).disabled).toBe(false);
      expect(screen.getByRole<HTMLButtonElement>("button", { name: "feature/other" }).disabled).toBe(false);
    });
    expect(screen.getByTestId("git-branches")).toBe(menu);
    expect(listBranches).toHaveBeenCalledTimes(1);

    setRepos([]);
    setStatus(loaded({ ...dirty, repo_id: "" }));
    await waitFor(() => {
      expect((screen.getByTestId("git-worktree-bind-open") as HTMLButtonElement).disabled).toBe(true);
      expect((screen.getByTestId("git-new-branch-open") as HTMLButtonElement).disabled).toBe(true);
      expect(screen.getByRole<HTMLButtonElement>("button", { name: "feature/other" }).disabled).toBe(true);
    });
    expect(screen.getByTestId("git-branches")).toBe(menu);
    click(screen.getByRole<HTMLButtonElement>("button", { name: "feature/other" }));
    click(screen.getByTestId("git-new-branch-open"));
    expect(checkout).not.toHaveBeenCalled();
    expect(screen.queryByTestId("git-checkout-create-modal")).toBeNull();

    setRepos([alpha]);
    setStatus(loaded({ ...dirty, repo_id: "ra" }));
    await waitFor(() => expect(listBranches).toHaveBeenCalledTimes(2));
    setRepos([]);
    setStatus(loaded({ ...dirty, repo_id: "" }));
    await waitFor(() =>
      expect((screen.getByTestId("git-new-branch-open") as HTMLButtonElement).disabled).toBe(true),
    );
    resolveStaleLoad([{ name: "stale/branch", current: false }]);
    await Promise.resolve();
    expect(screen.queryByRole("button", { name: "stale/branch" })).toBeNull();

    setRepos([alpha]);
    setStatus(loaded({ ...dirty, repo_id: "ra" }));
    await waitFor(() => {
      expect((screen.getByTestId("git-worktree-bind-open") as HTMLButtonElement).disabled).toBe(false);
      expect((screen.getByTestId("git-new-branch-open") as HTMLButtonElement).disabled).toBe(false);
      expect(screen.getByRole<HTMLButtonElement>("button", { name: "feature/other" }).disabled).toBe(false);
    });
    expect(screen.getByTestId("git-branches")).toBe(menu);
    click(screen.getByRole<HTMLButtonElement>("button", { name: "feature/other" }));
    await waitFor(() => expect(checkout).toHaveBeenCalledWith("feature/other", false));
  });

  it("keeps project-only branch actions enabled without a session repository id", async () => {
    const checkout = vi.fn(async () => {});
    const listBranches = vi.fn(async () => [
      { name: "main", current: true },
      { name: "feature/project", current: false },
    ]);
    render(() => (
      <GitStrip
        {...base}
        status={loaded({ ...dirty, repo_id: "" })}
        onListBranches={listBranches}
        onCheckout={checkout}
      />
    ));
    await openBranchMenu();
    await waitFor(() =>
      expect(screen.getByRole<HTMLButtonElement>("button", { name: "feature/project" }).disabled).toBe(false),
    );
    expect((screen.getByTestId("git-new-branch-open") as HTMLButtonElement).disabled).toBe(false);
    click(screen.getByRole<HTMLButtonElement>("button", { name: "feature/project" }));
    await waitFor(() => expect(checkout).toHaveBeenCalledWith("feature/project", false));
  });

  it("keeps branch actions bound to the originating session and repository", async () => {
    const checkout = vi.fn(async () => {});
    const [sessionId, setSessionId] = createSignal("s1");
    const [repos, setRepos] = createSignal<GitRepoEntry[]>([alpha, beta]);
    const [scopePin, setScopePin] = createSignal<{ kind: "repo"; repoId: string } | undefined>({
      kind: "repo",
      repoId: "ra",
    });
    const [status, setStatus] = createSignal<LoadState<GitWorkspaceStatus>>(
      loaded({ ...dirty, repo_id: "ra" }),
    );
    render(() => (
      <GitStrip
        {...worktreeBase(unboundWorktree)}
        sessionId={sessionId()}
        status={status()}
        repos={repos()}
        scopePin={scopePin()}
        onCheckout={checkout}
      />
    ));
    await waitFor(() =>
      expect(screen.getByTestId("git-checkout-mode-project")).toBeTruthy(),
    );
    await openBranchMenu();
    expect(screen.getByTestId("git-branches")).toBeTruthy();

    setScopePin({ kind: "repo", repoId: "rb" });
    setStatus(loaded({ ...dirty, repo_id: "rb" }));
    await waitFor(() => expect(screen.queryByTestId("git-branches")).toBeNull());

    await openBranchMenu();
    expect(screen.getByTestId("git-branches")).toBeTruthy();
    setScopePin(undefined);
    setRepos([]);
    setStatus(loaded({ ...dirty, repo_id: "" }));
    await waitFor(() => {
      const btn = screen.getByTestId("git-worktree-bind-open") as HTMLButtonElement;
      expect(btn.disabled).toBe(true);
    });
    setRepos([alpha, beta]);
    setScopePin({ kind: "repo", repoId: "ra" });
    setStatus(loaded({ ...dirty, repo_id: "ra" }));
    await waitFor(() => expect(screen.queryByTestId("git-branches")).toBeNull());

    await openBranchMenu();
    click(screen.getByTestId("git-new-branch-open"));
    const field = await waitFor(() => screen.getByTestId("git-new-branch"));
    inputEvent(field, { target: { value: "feature/pending" } });
    setScopePin(undefined);
    setRepos([]);
    setStatus(loaded({ ...dirty, repo_id: "" }));
    await waitFor(() => expect((field as HTMLInputElement).disabled).toBe(true));
    fireEvent.submit(field.closest("form")!);
    expect(checkout).not.toHaveBeenCalled();

    setRepos([beta]);
    setScopePin({ kind: "repo", repoId: "rb" });
    setStatus(loaded({ ...dirty, repo_id: "rb" }));
    await waitFor(() => expect(screen.queryByTestId("git-checkout-create-modal")).toBeNull());
    expect(checkout).not.toHaveBeenCalled();

    await openBranchMenu();
    expect(screen.getByTestId("git-branches")).toBeTruthy();
    setSessionId("s2");
    await waitFor(() => expect(screen.queryByTestId("git-branches")).toBeNull());
  });

  it.each([
    ["project", unboundWorktree],
    ["worktree", boundWorktree],
    ["missing", staleWorktree],
  ] as const)("is accessible in %s mode", async (_label, view) => {
    const { container } = render(() => (
      <GitStrip {...worktreeBase(view)} status={loaded(dirty)} />
    ));
    await waitFor(() =>
      expect(screen.queryByTestId("git-checkout-pending")).toBeNull(),
    );
    await assertNoAxeViolations(container);
  });

  it("has an accessible creation dialog and traps keyboard focus", async () => {
    render(() => <GitStrip {...worktreeBase()} status={loaded(dirty)} />);
    await openWorktreeForm();
    await assertNoAxeViolations(screen.getByRole("dialog"));
    const cancel = screen.getByTestId("git-checkout-cancel");
    cancel.focus();
    fireEvent.keyDown(cancel, { key: "Tab" });
    expect(document.activeElement).toBe(
      screen.getByTestId("git-worktree-branch"),
    );
  });
});
