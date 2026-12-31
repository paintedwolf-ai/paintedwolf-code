import { createRoot, createSignal, flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, onTestFinished, vi } from "vitest";
import {
  createSettingsDraft,
  type SettingsSaveOutcome,
  type SettingsSaveRequest,
  type StoredSettings,
} from "./settings-draft.ts";
import { storedSettingsScope } from "./settings-scope.ts";

type Command = { command: string };

const stored = (projectId: string, command: string, revision = `${command}-rev`): StoredSettings<Command> => ({
  scope: storedSettingsScope(projectId),
  value: { command },
  revision,
});

function draftFixture(initial?: StoredSettings<Command>) {
  type Pending = {
    request: SettingsSaveRequest<Command>;
    reply: (outcome: SettingsSaveOutcome<Command>) => Promise<void>;
  };
  const saves: Pending[] = [];
  const fixture = createRoot((dispose) => {
    onTestFinished(dispose);
    const [projectId, setProjectId] = createSignal<string | undefined>("a");
    const [host, setHost] = createSignal<StoredSettings<Command> | undefined>(initial);
    const draft = createSettingsDraft<Command>({
      scope: () => {
        const id = projectId();
        return id === undefined ? undefined : storedSettingsScope(id);
      },
      stored: host,
      save: (request) => new Promise((resolve) => {
        saves.push({
          request,
          reply: async (outcome) => {
            resolve(outcome);
            await vi.advanceTimersByTimeAsync(0);
            flush();
          },
        });
      }),
    });
    const settle = (change: () => void) => { change(); flush(); };
    return {
      draft,
      saves,
      text: () => draft.value()?.command,
      type: (command: string) => settle(() => draft.set({ command })),
      open: (id: string | undefined) => settle(() => { setProjectId(id); }),
      host: (next: StoredSettings<Command>) => settle(() => { setHost(next); }),
      sent: () => saves.map(({ request }) => [request.scope.projectId, request.value.command, request.revision]),
    };
  });
  // Outside the root: an effect may not write while the root still owns the scope.
  flush();
  return fixture;
}

describe("settings drafts", () => {
  beforeEach(() => { vi.useFakeTimers(); });
  afterEach(() => { vi.useRealTimers(); });

  it("hydrates clean fields and, where the host counts no revisions, sends typed text on the value it was made on", async () => {
    const f = draftFixture(stored("a", "first"));
    expect(f.text()).toBe("first");
    f.host({ ...stored("a", "external"), revision: undefined });
    expect(f.text()).toBe("external");

    f.type("typed");
    f.host({ ...stored("a", "other window"), revision: undefined });
    expect(f.text()).toBe("typed");
    await vi.advanceTimersByTimeAsync(400);
    expect(f.sent()).toEqual([["a", "typed", undefined]]);
    expect(f.saves[0]!.request.baseline).toEqual({ command: "external" });
  });

  it("keeps a revert made while a save is in flight, but takes over external changes when no save is in flight", async () => {
    const f = draftFixture(stored("a", "A"));
    f.type("B");
    f.host(stored("a", "C"));
    f.type("A");
    // Typing and undoing leaves nothing unsaved, so the refresh is taken over.
    expect(f.text()).toBe("C");

    f.type("D");
    await vi.advanceTimersByTimeAsync(400);
    f.type("C");
    await f.saves[0]!.reply({ status: "saved", value: { command: "D" }, revision: "D-rev" });
    expect(f.text()).toBe("C");
    await vi.advanceTimersByTimeAsync(400);
    expect(f.sent()).toEqual([["a", "D", "C-rev"], ["a", "C", "D-rev"]]);
  });

  it("finishes running and waiting saves of one scope without blocking or changing another", async () => {
    const f = draftFixture(stored("a", "A"));
    f.type("A1");
    await vi.advanceTimersByTimeAsync(400);
    f.type("A2");
    f.open("b");
    expect(f.text()).toBeUndefined();

    // A's waiting text follows its running save while B is still loading.
    await f.saves[0]!.reply({ status: "saved", value: { command: "A1" }, revision: "A1-rev" });
    expect(f.sent()).toEqual([["a", "A1", "A-rev"], ["a", "A2", "A1-rev"]]);
    expect(f.draft.saving()).toBe(false);
    f.host(stored("b", "B"));
    expect(f.text()).toBe("B");

    await f.saves[1]!.reply({ status: "saved", value: { command: "A2" }, revision: "A2-rev" });
    await vi.advanceTimersByTimeAsync(800);
    expect(f.text()).toBe("B");
    expect(f.saves).toHaveLength(2);
  });

  it("saves a waiting edit when its scope is left and still has the text after a failure", async () => {
    const f = draftFixture(stored("a", "A"));
    f.type("typed");
    f.open("b");
    expect(f.sent()).toEqual([["a", "typed", "A-rev"]]);
    await f.saves[0]!.reply({ status: "failed" });
    f.host(stored("b", "B"));
    f.open("a");
    expect(f.text()).toBe("typed");
    // Only another edit sends refused text again.
    await vi.advanceTimersByTimeAsync(800);
    expect(f.saves).toHaveLength(1);
    f.type("typed again");
    await vi.advanceTimersByTimeAsync(400);
    expect(f.sent()[1]).toEqual(["a", "typed again", "A-rev"]);
  });

  it("keeps the typed text on a conflict and sends the next edit on the new baseline", async () => {
    const f = draftFixture(stored("a", "A"));
    f.type("mine");
    await vi.advanceTimersByTimeAsync(400);
    await f.saves[0]!.reply({ status: "conflict", value: { command: "theirs" }, revision: "theirs-rev" });
    expect(f.text()).toBe("mine");
    await vi.advanceTimersByTimeAsync(800);
    expect(f.saves).toHaveLength(1);
    f.type("mine too");
    await vi.advanceTimersByTimeAsync(400);
    expect(f.sent()[1]).toEqual(["a", "mine too", "theirs-rev"]);
    expect(f.saves[1]!.request.baseline).toEqual({ command: "theirs" });
  });

  it("never sends text over a revision stored elsewhere until the person decides", async () => {
    const f = draftFixture(stored("a", "A"));
    f.type("mine");
    await vi.advanceTimersByTimeAsync(400);
    f.type("newer mine");
    await f.saves[0]!.reply({ status: "conflict", value: { command: "theirs" }, revision: "theirs-rev" });
    f.type("newest mine");
    await vi.advanceTimersByTimeAsync(800);
    f.open("b");
    expect(f.saves).toHaveLength(1);

    f.open("a");
    expect(f.text()).toBe("newest mine");
    expect(f.draft.changedElsewhere()).toBe(true);
    f.draft.replaceForeign();
    await vi.advanceTimersByTimeAsync(400);
    expect(f.sent()[1]).toEqual(["a", "newest mine", "theirs-rev"]);
  });

  it("recognises a stored value by its scope when leaving and returning before the other scope loads", () => {
    const f = draftFixture(stored("a", "A"));
    f.open("b");
    expect(f.text()).toBeUndefined();
    // Nothing has loaded, so there is nothing an edit could be based on.
    f.type("lost baseline");
    expect(f.text()).toBeUndefined();
    f.open("a");
    expect(f.text()).toBe("A");
  });

  it("holds a waiting edit while its scope cannot be resolved and saves it once it can", async () => {
    const f = draftFixture(stored("a", "A"));
    f.type("typed");
    f.open(undefined);
    expect(f.text()).toBeUndefined();
    await vi.advanceTimersByTimeAsync(800);
    expect(f.saves).toHaveLength(0);
    f.open("a");
    expect(f.text()).toBe("typed");
    await vi.advanceTimersByTimeAsync(400);
    expect(f.sent()).toEqual([["a", "typed", "A-rev"]]);
  });

  it("saves a waiting edit by itself when the write that replaced its save fails", async () => {
    const f = draftFixture(stored("a", "A"));
    f.type("typed");
    await expect(f.draft.write(async () => { throw new Error("refused"); })).rejects.toThrow("refused");
    expect(f.saves).toHaveLength(0);
    await vi.advanceTimersByTimeAsync(400);
    expect(f.sent()).toEqual([["a", "typed", "A-rev"]]);
  });
});
