import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { afterEach, expect, it, vi } from "vitest";
import type { LycaonClient } from "../../api/client.ts";
import type { WorkerHistoryResponse, WorkerTask } from "../../api/types.ts";
import { setLycaonClientForTest } from "../../platform/connection/app-connection.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { WorkerHistorySection } from "./WorkerHistorySection.tsx";

const created = "2026-11-15T01:00:00Z";
const worker: WorkerTask = {
  id: "job-1",
  worker_record_id: "record",
  worker_name: "reviewer",
  label: "reviewer",
  parent_session_id: "session",
  project_id: "project",
  agent_type: "reviewer",
  status: "complete",
  round: 1,
  created_at: created,
};

afterEach(() => { setLycaonClientForTest(null); });

function range(first: number, last: number) {
  return Array.from({ length: last - first + 1 }, (_, index) => first + index);
}

function page(
  messages: number[], rounds: number[], before?: number, beforeRound?: number,
): WorkerHistoryResponse {
  return {
    worker_id: "record",
    name: "reviewer",
    agent_type: "reviewer",
    state: "delivered",
    messages: messages.map((seq) => ({
      seq, sender_role: "coordinator", body: String(seq), read: true, read_state: "read", read_at: created, created_at: created,
    })),
    rounds: rounds.map((ordinal) => ({ ordinal, worker_id: `job-${ordinal}`, created_at: created })),
    before,
    before_round: beforeRound,
  };
}

function mount(...pages: Array<WorkerHistoryResponse | Promise<WorkerHistoryResponse>>) {
  const calls: Array<[number | undefined, number | undefined]> = [];
  const getWorkerHistory: LycaonClient["getWorkerHistory"] = async (_project, query) => {
    calls.push([query.before, query.beforeRound]);
    const response = pages.shift();
    if (!response) throw new Error("Unexpected history request");
    return response;
  };
  setLycaonClientForTest(stubClient({ getWorkerHistory }));
  const [current, setCurrent] = createSignal(worker);
  render(() => <WorkerHistorySection worker={current} onSelect={vi.fn()} />);
  const refresh = () => flush(() => setCurrent((row) => ({ ...row, round: (row.round ?? 1) + 1 })));
  return { calls, refresh };
}

function expectRows(messages: number[], rounds: number[]) {
  return waitFor(() => {
    expect(screen.queryAllByTestId("worker-history-message").map((row) => row.dataset.messageSeq))
      .toEqual(messages.map(String));
    expect(screen.queryAllByTestId("worker-history-round").map((row) => row.dataset.roundJobId))
      .toEqual(rounds.map((ordinal) => `job-${ordinal}`));
  });
}

const earlier = () => screen.queryByTestId("worker-history-load-more");
const loadEarlier = () => flush(() => fireEvent.click(screen.getByTestId("worker-history-load-more")));

it.each(["messages", "rounds"])("recovers a gap after 21 new %s without paging the exhausted stream", async (stream) => {
  const messages = stream === "messages";
  const rows = (ids: number[]) => messages ? expectRows(ids, [1]) : expectRows([1], ids);
  const { calls, refresh } = mount(
    page([1], [1]),
    messages ? page(range(3, 22), [1], 3) : page([1], range(3, 22), undefined, 3),
    page([1, 2], [1, 2]),
  );
  await rows([1]);
  expect(earlier()).toBeNull();
  refresh();
  await rows([1, ...range(3, 22)]);
  loadEarlier();
  await rows(range(1, 22));
  expect(calls.at(-1)).toEqual(messages ? [3, undefined] : [undefined, 3]);
  expect(earlier()).toBeNull();
});

it("follows a size-limited message cursor only until reaching the previously loaded tail", async () => {
  const { calls, refresh } = mount(
    page(range(1, 20), [1]),
    page([25, 26], [1], 25),
    page(range(5, 24), [1], 5),
  );
  await expectRows(range(1, 20), [1]);
  refresh();
  await expectRows([...range(1, 20), 25, 26], [1]);
  loadEarlier();
  await expectRows(range(1, 26), [1]);
  expect(calls.at(-1)).toEqual([25, undefined]);
  expect(earlier()).toBeNull();
});

it("keeps both histories exhausted when a single new row overlaps the full first page", async () => {
  const { refresh } = mount(
    page(range(1, 20), range(1, 20)),
    page(range(2, 21), range(2, 21), 2, 2),
  );
  await expectRows(range(1, 20), range(1, 20));
  refresh();
  await expectRows(range(1, 21), range(1, 21));
  expect(earlier()).toBeNull();
});

it("retains both gaps across two disjoint refreshes before the first click", async () => {
  const both = (ids: number[]) => expectRows(ids, ids);
  const { calls, refresh } = mount(
    page([1], [1]),
    page(range(3, 22), range(3, 22), 3, 3),
    page(range(24, 43), range(24, 43), 24, 24),
    page(range(4, 23), range(4, 23), 4, 4),
    page([1, 2], [1, 2]),
  );
  await both([1]);
  refresh();
  await both([1, ...range(3, 22)]);
  refresh();
  await both([1, ...range(3, 22), ...range(24, 43)]);
  loadEarlier();
  expect(calls.at(-1)).toEqual([24, 24]);
  await both([1, ...range(3, 43)]);
  loadEarlier();
  expect(calls.at(-1)).toEqual([3, 3]);
  await both(range(1, 43));
  expect(earlier()).toBeNull();
});

it("keeps a new gap reachable when the original earlier request completes after refresh", async () => {
  let release: () => void = () => { throw new Error("Missing earlier request"); };
  const held = new Promise<WorkerHistoryResponse>((resolve) => {
    release = () => resolve(page([1], [1]));
  });
  const { calls, refresh } = mount(
    page(range(2, 21), range(2, 21), 2, 2),
    held,
    page(range(23, 42), range(23, 42), 23, 23),
    page(range(3, 22), range(3, 22), 3, 3),
  );
  await expectRows(range(2, 21), range(2, 21));
  loadEarlier();
  expect(calls.at(-1)).toEqual([2, 2]);
  refresh();
  const latest = range(23, 42);
  await expectRows([...range(2, 21), ...latest], [...range(2, 21), ...latest]);
  release();
  await expectRows([...range(1, 21), ...latest], [...range(1, 21), ...latest]);
  loadEarlier();
  expect(calls.at(-1)).toEqual([23, 23]);
  await expectRows(range(1, 42), range(1, 42));
  expect(earlier()).toBeNull();
});
