import { afterEach, expect, it, vi } from "vitest";
import { applySourceChangesEvent } from "../source/source-events.ts";
import { stubClient } from "../../test/client-fixture.ts";
import {
  cachedWalkPreview,
  hasWalkPreviewCard,
  refreshWalkPreviews,
  resetWalkPreviewsForTests,
  subscribeWalkPreview,
} from "./walk-preview.ts";

afterEach(() => { resetWalkPreviewsForTests(); vi.useRealTimers(); });

it("batches visible turns without fetching Walk history and scopes session refreshes", async () => {
  vi.useFakeTimers();
  const read = vi.fn(async (_project: string, _session: string, ids: string[]) => ids.map((id) => ({ message_id: id, turn: 2, steps: 2, items: 1 })));
  const history = vi.fn();
  const client = stubClient({ getProjectSourceWalkSummary: read, listProjectSourceWalk: history });
  const notify = vi.fn();
  const release = Array.from({ length: 205 }, (_, index) => subscribeWalkPreview(client, "p", "s", `message-${index}`, notify));
  await vi.advanceTimersByTimeAsync(450);
  expect(read.mock.calls.map((args) => args[2].length)).toEqual([100, 100, 5]);
  expect(history).not.toHaveBeenCalled();
  expect(notify).toHaveBeenLastCalledWith({ message_id: "message-204", turn: 2, steps: 2, items: 1 });
  refreshWalkPreviews("p", "other");
  await vi.advanceTimersByTimeAsync(450);
  expect(read).toHaveBeenCalledTimes(3);
  for (const stop of release) stop();
  refreshWalkPreviews("p", "s");
  await vi.advanceTimersByTimeAsync(450);
  expect(read).toHaveBeenCalledTimes(3);
});

it("answers a remounted card from the host's last answer until sources change", async () => {
  vi.useFakeTimers();
  const read = vi.fn(async (_project: string, _session: string, ids: string[]) =>
    ids.filter((id) => id !== "quiet").map((id) => ({ message_id: id, turn: 2, steps: 2, items: 1 })));
  const client = stubClient({ getProjectSourceWalkSummary: read });
  const stopTurn = subscribeWalkPreview(client, "p", "s", "turn", vi.fn());
  const stopQuiet = subscribeWalkPreview(client, "p", "s", "quiet", vi.fn());
  await vi.advanceTimersByTimeAsync(450);
  stopTurn();
  stopQuiet();

  expect(cachedWalkPreview("p", "s", "turn")).toEqual({ message_id: "turn", turn: 2, steps: 2, items: 1 });
  expect(cachedWalkPreview("p", "s", "quiet")).toBeNull();
  expect(cachedWalkPreview("p", "s", "unasked")).toBeUndefined();

  const remounted = vi.fn();
  const stop = subscribeWalkPreview(client, "p", "s", "turn", remounted);
  expect(remounted).toHaveBeenCalledWith({ message_id: "turn", turn: 2, steps: 2, items: 1 });
  await vi.advanceTimersByTimeAsync(450);
  expect(read).toHaveBeenCalledTimes(1);

  refreshWalkPreviews("p", "s");
  await vi.advanceTimersByTimeAsync(450);
  expect(read).toHaveBeenCalledTimes(2);
  stop();
});

it("refreshes a zero-step turn when a commit arrives without a file batch", async () => {
  vi.useFakeTimers();
  let steps = 0;
  const read = vi.fn(async () => [{message_id: "prompt", turn: 1, steps, items: 0}]);
  const notify = vi.fn();
  const stop = subscribeWalkPreview(stubClient({getProjectSourceWalkSummary: read}), "git-project", "session", "prompt", notify);
  await vi.advanceTimersByTimeAsync(450);
  expect(notify).toHaveBeenLastCalledWith(expect.objectContaining({steps: 0}));
  steps = 1;
  applySourceChangesEvent({project_id: "git-project", workspace_id: "workspace", workspace_kind: "project", resync: false, git_changed: true, changes: []});
  await vi.advanceTimersByTimeAsync(450);
  expect(notify).toHaveBeenLastCalledWith(expect.objectContaining({steps: 1, items: 0}));
  expect(read).toHaveBeenCalledTimes(2);
  stop();
});

it("keeps spacing facts for mounted cards when retained sessions fill the cache", async () => {
  vi.useFakeTimers();
  const client = stubClient({ getProjectSourceWalkSummary: async () => [
    { message_id: "prompt", turn: 1, steps: 1, items: 1 },
  ] });
  const releases = Array.from({ length: 17 }, (_, i) =>
    subscribeWalkPreview(client, "p", String(i), "prompt", vi.fn()));
  await vi.advanceTimersByTimeAsync(450);
  expect(hasWalkPreviewCard("p", "0", "prompt")).toBe(true);
  releases.shift()?.();
  expect(hasWalkPreviewCard("p", "0", "prompt")).toBe(false);
  for (const release of releases) release();
});

it("keeps invalidated previews stale when the last listener unmounts before a trailing rerun, while preserving mounted trailing refreshes", async () => {
  vi.useFakeTimers();
  let resolveFirst!: (rows: Array<{ message_id: string; turn: number; steps: number; items: number }>) => void;
  let call = 0;
  const read = vi.fn(() => {
    call += 1;
    if (call === 1) {
      return new Promise<Array<{ message_id: string; turn: number; steps: number; items: number }>>((resolve) => {
        resolveFirst = resolve;
      });
    }
    return Promise.resolve([{ message_id: "m1", turn: 1, steps: 2, items: 2 }]);
  });
  const client = stubClient({ getProjectSourceWalkSummary: read });
  const notifyA = vi.fn();
  const stopA = subscribeWalkPreview(client, "p", "s", "m1", notifyA);

  await vi.advanceTimersByTimeAsync(450);
  expect(read).toHaveBeenCalledTimes(1);

  // Source change arrives while run 1 is in flight, then run 1 finishes with pre-invalidation data.
  refreshWalkPreviews("p", "s");
  resolveFirst([{ message_id: "m1", turn: 1, steps: 1, items: 1 }]);
  await Promise.resolve();
  await Promise.resolve();

  // Last listener unmounts before the trailing rerun fires.
  stopA();
  await vi.advanceTimersByTimeAsync(2500);
  expect(read).toHaveBeenCalledTimes(1);

  // Remounting on the same client must still fetch because run 1 was invalidated mid-flight.
  const notifyB = vi.fn();
  const stopB = subscribeWalkPreview(client, "p", "s", "m1", notifyB);
  await vi.advanceTimersByTimeAsync(450);
  expect(read).toHaveBeenCalledTimes(2);
  expect(notifyB).toHaveBeenLastCalledWith({ message_id: "m1", turn: 1, steps: 2, items: 2 });

  // Once settled without further invalidation, same-client remount reuses the fresh cache.
  stopB();
  const notifyC = vi.fn();
  const stopC = subscribeWalkPreview(client, "p", "s", "m1", notifyC);
  await vi.advanceTimersByTimeAsync(450);
  expect(read).toHaveBeenCalledTimes(2);
  expect(notifyC).toHaveBeenLastCalledWith({ message_id: "m1", turn: 1, steps: 2, items: 2 });
  stopC();
});

it("invalidates prior visible answers on client swap and blocks stale A->B->A completions", async () => {
  vi.useFakeTimers();
  let resolveA1!: (rows: Array<{ message_id: string; turn: number; steps: number; items: number }>) => void;
  let callsA = 0;
  const readA = vi.fn(() => {
    callsA += 1;
    if (callsA === 1) {
      return new Promise<Array<{ message_id: string; turn: number; steps: number; items: number }>>((resolve) => {
        resolveA1 = resolve;
      });
    }
    return Promise.resolve([{ message_id: "m1", turn: 1, steps: 3, items: 3 }]);
  });
  const readB = vi.fn(async () => [{ message_id: "m1", turn: 1, steps: 2, items: 2 }]);
  const clientA = stubClient({ getProjectSourceWalkSummary: readA });
  const clientB = stubClient({ getProjectSourceWalkSummary: readB });

  // Client A starts an in-flight request (epoch 1).
  const notifyA1 = vi.fn();
  const stopA1 = subscribeWalkPreview(clientA, "p", "s", "m1", notifyA1);
  await vi.advanceTimersByTimeAsync(450);
  expect(readA).toHaveBeenCalledTimes(1);

  // Swap to Client B (epoch 2): fetches B's answer and exposes it.
  const notifyB = vi.fn();
  const stopB = subscribeWalkPreview(clientB, "p", "s", "m1", notifyB);
  expect(notifyB).toHaveBeenCalledWith(null);
  await vi.advanceTimersByTimeAsync(450);
  expect(readB).toHaveBeenCalledTimes(1);
  expect(cachedWalkPreview("p", "s", "m1")).toEqual({ message_id: "m1", turn: 1, steps: 2, items: 2 });
  expect(hasWalkPreviewCard("p", "s", "m1")).toBe(true);

  // Swap back to Client A (A->B->A, epoch 3): prior visible B answer is cleared immediately.
  stopB();
  const notifyA2 = vi.fn();
  const stopA2 = subscribeWalkPreview(clientA, "p", "s", "m1", notifyA2);
  expect(notifyA2).toHaveBeenCalledWith(null);
  expect(cachedWalkPreview("p", "s", "m1")).toBeUndefined();
  expect(hasWalkPreviewCard("p", "s", "m1")).toBe(false);

  // Stale A1 completion must NOT populate cache or notify A2.
  resolveA1([{ message_id: "m1", turn: 1, steps: 99, items: 99 }]);
  await Promise.resolve();
  await Promise.resolve();
  expect(cachedWalkPreview("p", "s", "m1")).toBeUndefined();
  expect(notifyA2).toHaveBeenLastCalledWith(null);

  // A2's own scheduled fetch settles cleanly.
  await vi.advanceTimersByTimeAsync(450);
  expect(readA).toHaveBeenCalledTimes(2);
  expect(cachedWalkPreview("p", "s", "m1")).toEqual({ message_id: "m1", turn: 1, steps: 3, items: 3 });
  expect(notifyA2).toHaveBeenLastCalledWith({ message_id: "m1", turn: 1, steps: 3, items: 3 });

  stopA1();
  stopA2();
});
