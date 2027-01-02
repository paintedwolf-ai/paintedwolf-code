import { createRoot, createSignal, flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, onTestFinished, vi } from "vitest";
import type { ModelPolicy, ModelPolicyPatch } from "../api/types.ts";
import { assignmentPatch, hasAssignmentChanges, rebaseAssignments } from "./providers/models-editor-model.ts";
import {
  createSettingsDraft,
  type SettingsSaveOutcome,
  type SettingsSaveRequest,
  type StoredSettings,
} from "./settings-draft.ts";
import { storedSettingsScope } from "./settings-scope.ts";

type Command = { command: string };

const stored = (projectId: string, command: string, revision = `${command}-rev`, read = 0): StoredSettings<Command> => ({
  scope: storedSettingsScope(projectId),
  value: { command },
  revision,
  read,
});

function draftFixture(
  initial?: StoredSettings<Command>,
  rebase?: (value: Command, from: Command, onto: Command) => Command,
) {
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
      ...(rebase ? { rebase } : {}),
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

  it.each([
    { host: "whole values", rebase: undefined },
    { host: "single fields", rebase: (value: Command) => value },
  ])("asks after a conflict with nothing typed meanwhile and acts on the answer's revision ($host)", async ({ rebase }) => {
    const theirs = stored("a", "theirs");
    const conflicted = async () => {
      const f = draftFixture(stored("a", "A"), rebase);
      f.type("mine");
      await vi.advanceTimersByTimeAsync(400);
      await f.saves[0]!.reply({ status: "conflict", value: theirs.value, revision: theirs.revision });
      f.host(theirs);
      expect(f.draft.changedElsewhere()).toBe(true);
      f.type("mine too");
      await vi.advanceTimersByTimeAsync(800);
      expect(f.text()).toBe("mine too");
      expect(f.saves).toHaveLength(1);
      return f;
    };

    const replaced = await conflicted();
    replaced.draft.replaceForeign();
    await vi.advanceTimersByTimeAsync(400);
    expect(replaced.sent()[1]).toEqual(["a", "mine too", "theirs-rev"]);
    expect(replaced.saves[1]!.request.baseline).toEqual({ command: "theirs" });

    const discarded = await conflicted();
    discarded.draft.discard();
    flush();
    expect(discarded.text()).toBe("theirs");
    expect(discarded.draft.changedElsewhere()).toBe(false);
    discarded.type("next");
    await vi.advanceTimersByTimeAsync(400);
    expect(discarded.sent()[1]).toEqual(["a", "next", "theirs-rev"]);
  });

  it("is settled when a conflict answers with the text on screen", async () => {
    const f = draftFixture(stored("a", "A"));
    f.type("same");
    await vi.advanceTimersByTimeAsync(400);
    await f.saves[0]!.reply({ status: "conflict", value: { command: "same" }, revision: "theirs-rev" });
    expect(f.draft.changedElsewhere()).toBe(false);
    f.type("next");
    await vi.advanceTimersByTimeAsync(400);
    expect(f.sent()[1]).toEqual(["a", "next", "theirs-rev"]);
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

  it("takes a value stored during a save over the save's answer, and asks when the text moved on", async () => {
    const f = draftFixture(stored("a", "A"));
    f.type("B");
    await vi.advanceTimersByTimeAsync(400);
    f.host(stored("a", "C"));
    // The answer of a replaced connection never reaches the store.
    await f.saves[0]!.reply({ status: "saved", value: { command: "B" }, revision: "B-rev" });
    expect(f.text()).toBe("C");

    f.type("D");
    await vi.advanceTimersByTimeAsync(400);
    f.type("D2");
    f.host(stored("a", "E"));
    await f.saves[1]!.reply({ status: "saved", value: { command: "D" }, revision: "D-rev" });
    expect(f.text()).toBe("D2");
    expect(f.draft.changedElsewhere()).toBe(true);
    await vi.advanceTimersByTimeAsync(800);
    expect(f.saves).toHaveLength(2);
  });

  it("takes a value read anew after a save even when it equals the one from before the save", async () => {
    const f = draftFixture(stored("a", "A"));
    f.type("B");
    await vi.advanceTimersByTimeAsync(400);
    // The answer of a replaced connection never reaches the store, which still holds A.
    await f.saves[0]!.reply({ status: "saved", value: { command: "B" }, revision: "B-rev" });
    f.host(stored("a", "A"));
    expect(f.text()).toBe("B");
    f.host(stored("a", "A", "A-rev", 1));
    expect(f.text()).toBe("A");
  });

  it("withdraws the choice when the host returns to the value the text was made on", async () => {
    const f = draftFixture(stored("a", "A"));
    f.type("mine");
    f.host(stored("a", "C"));
    expect(f.draft.changedElsewhere()).toBe(true);
    f.host(stored("a", "A", "third-rev"));
    expect(f.draft.changedElsewhere()).toBe(false);
    await vi.advanceTimersByTimeAsync(400);
    expect(f.sent()).toEqual([["a", "mine", "third-rev"]]);
  });

  it("carries only the edited fields onto the host's answer to a save", async () => {
    const ref = (model: string) => ({ provider_id: "openai", model });
    const policy = (coordinator: string, lite: string): ModelPolicy => ({
      coordinator: ref(coordinator),
      lite: ref(lite),
      agent_pool: { selection: "first", models: [] },
    });
    const patches: ModelPolicyPatch[] = [];
    const replies: ((policy: ModelPolicy) => void)[] = [];
    const scope = storedSettingsScope("a");
    const draft = createRoot((dispose) => {
      onTestFinished(dispose);
      return createSettingsDraft<ModelPolicy>({
        scope: () => scope,
        stored: () => ({ scope, value: policy("c1", "l1"), read: 0 }),
        changed: hasAssignmentChanges,
        rebase: rebaseAssignments,
        save: ({ value, baseline }) => new Promise((resolve) => {
          patches.push(assignmentPatch(value, baseline));
          replies.push((answer) => { resolve({ status: "saved", value: answer }); });
        }),
      });
    });
    flush();
    const chooseLite = (model: string) => { draft.set((previous) => ({ ...previous, lite: ref(model) })); flush(); };

    chooseLite("l2");
    await vi.advanceTimersByTimeAsync(400);
    chooseLite("l3");
    // Another window changed the coordinator before the host stored l2.
    replies[0]!(policy("c2", "l2"));
    await vi.advanceTimersByTimeAsync(400);
    flush();
    expect(draft.value()).toEqual(policy("c2", "l3"));
    expect(patches).toEqual([{ lite: ref("l2") }, { lite: ref("l3") }]);
  });
});
