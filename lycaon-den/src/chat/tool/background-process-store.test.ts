import { describe, expect, it, vi } from "vitest";
import {
  applyBackgroundProcessEvent,
  applyBackgroundProcessOutputs,
  forgetBackgroundProcessSession,
  getBackgroundProcessSnapshot,
  getBackgroundProcessText,
  hasHydratedBackgroundProcesses,
  prepareBackgroundProcessOutput,
  refreshBackgroundProcessSnapshots,
  resetBackgroundProcessStoreForTests,
  subscribeBackgroundProcessStore,
} from "./background-process-store.ts";

describe("background-process-store", () => {
  it("accumulates stdout chunks by process", () => {
    resetBackgroundProcessStoreForTests();
    applyBackgroundProcessEvent({
      process_id: "h1",
      session_id: "s1",
      stream: "stdout",
      text: "line1",
      end_offset: 0,
      running: true,
    });
    applyBackgroundProcessEvent({
      process_id: "h1",
      session_id: "s1",
      stream: "stdout",
      text: "line2",
      end_offset: 5,
      running: true,
    });
    const snap = getBackgroundProcessSnapshot("s1", "h1");
    expect(snap?.text).toBe("line1line2");
    expect(snap?.running).toBe(true);
  });

  it("does not wake unrelated cards or status subscribers for output-only events", () => {
    resetBackgroundProcessStoreForTests();
    const status = vi.fn(); const output = vi.fn(); const other = vi.fn();
    subscribeBackgroundProcessStore(status, () => ({ sessionId: "s", statusOnly: true }));
    subscribeBackgroundProcessStore(output, () => ({ sessionId: "s", processId: "h" }));
    subscribeBackgroundProcessStore(other, () => ({ sessionId: "another" }));
    const event = { session_id: "s", process_id: "h", running: true, end_offset: 0, stream: "stdout", text: "a" };
    applyBackgroundProcessEvent(event);
    applyBackgroundProcessEvent({ ...event, end_offset: 1, text: "b" });
    expect(status).toHaveBeenCalledTimes(1);
    expect(output).toHaveBeenCalledTimes(2);
    expect(other).not.toHaveBeenCalled();
    applyBackgroundProcessEvent({ ...event, stream: "exit", running: false, exit_code: 0 });
    expect(status).toHaveBeenCalledTimes(2);
  });

  it("tracks running state per process", () => {
    resetBackgroundProcessStoreForTests();
    applyBackgroundProcessEvent({
      process_id: "h1",
      session_id: "s1",
      stream: "stdout",
      text: "a",
      end_offset: 0,
      running: true,
    });
    applyBackgroundProcessEvent({
      process_id: "h2",
      session_id: "s1",
      stream: "exit",
      end_offset: 0,
      running: false,
      exit_code: 0,
    });
    expect(getBackgroundProcessSnapshot("s1", "h1")?.running).toBe(true);
    expect(getBackgroundProcessSnapshot("s1", "h2")?.running).toBe(false);
  });

  it("rehydrates process output from the host after a frontend reload", async () => {
    resetBackgroundProcessStoreForTests();
    const listSessionBackgroundProcesses = vi.fn(async () => [
      { process_id: "h1", running: true, output: { process_id: "h1", chunks: [{ offset: 0, stream: "stdout", text: "running\n" }], running: true } },
    ]);
    const getSessionBackgroundProcessOutput = vi.fn(async () => ({
      process_id: "h1",
      chunks: [
        { offset: 0, stream: "stdout", text: "running\n" },
      ],
      running: true,
    }));

    await refreshBackgroundProcessSnapshots(
      { listSessionBackgroundProcesses, getSessionBackgroundProcessOutput },
      "s1",
    );

    expect(getSessionBackgroundProcessOutput).not.toHaveBeenCalled();
    expect(getBackgroundProcessSnapshot("s1", "h1")).toMatchObject({
      running: true,
      text: "running\n",
    });
    expect(hasHydratedBackgroundProcesses("s1")).toBe(true);
  });

  it("drops stale process cards once the host snapshot is authoritative", async () => {
    resetBackgroundProcessStoreForTests();
    applyBackgroundProcessEvent({
      process_id: "evicted",
      session_id: "s1",
      stream: "stdout",
      text: "old",
      end_offset: 0,
      running: true,
    });

    await refreshBackgroundProcessSnapshots(
      {
        listSessionBackgroundProcesses: vi.fn(async () => []),
        getSessionBackgroundProcessOutput: vi.fn(async () => ({
          process_id: "late",
          chunks: [],
          running: true,
        })),
      },
      "s1",
    );

    expect(getBackgroundProcessSnapshot("s1", "evicted")).toBeUndefined();
    expect(hasHydratedBackgroundProcesses("s1")).toBe(true);
  });

  it("keeps terminal details when a host snapshot replaces an SSE-only card", async () => {
    resetBackgroundProcessStoreForTests();
    applyBackgroundProcessEvent({
      process_id: "h1",
      session_id: "s1",
      stream: "stdout",
      text: "old",
      end_offset: 0,
      running: true,
    });
    await refreshBackgroundProcessSnapshots(
      {
        listSessionBackgroundProcesses: vi.fn(async () => [
          { process_id: "h1", running: false, output: { process_id: "h1", chunks: [{ offset: 0, stream: "stdout", text: "done" }], running: false, exit_code: 0 } },
        ]),
        getSessionBackgroundProcessOutput: vi.fn(async () => ({
          process_id: "h1",
          chunks: [{ offset: 0, stream: "stdout", text: "done" }],
          running: false,
          exit_code: 0,
        })),
      },
      "s1",
    );
    expect(getBackgroundProcessSnapshot("s1", "h1")).toMatchObject({
      running: false,
      exitCode: 0,
      text: "done",
    });
  });

  it("caps accumulated text while retaining current output and explicit truncation", () => {
    resetBackgroundProcessStoreForTests();
    const chunk = "x".repeat(50_000);
    for (let i = 0; i < 10; i++) {
      applyBackgroundProcessEvent({
        process_id: "h1",
        session_id: "s1",
        stream: "stdout",
        text: i === 0 ? `HEAD${chunk}` : i === 9 ? `${chunk}TAIL` : chunk,
        end_offset: i,
        running: true,
      });
    }
    const text = getBackgroundProcessSnapshot("s1", "h1")?.text ?? "";
    expect(text.length).toBeLessThanOrEqual(8192);
    expect(text.endsWith("TAIL")).toBe(true);
    expect(getBackgroundProcessSnapshot("s1", "h1")?.truncated).toBe(true);
  });

  it("evicts the oldest session's snapshots past the session cap", () => {
    resetBackgroundProcessStoreForTests();
    for (let i = 0; i < 70; i++) {
      applyBackgroundProcessEvent({
        process_id: "h1",
        session_id: `s${i}`,
        stream: "stdout",
        text: "out",
        end_offset: 0,
        running: true,
      });
    }
    expect(getBackgroundProcessSnapshot("s0", "h1")).toBeUndefined();
    expect(hasHydratedBackgroundProcesses("s0")).toBe(false);
    expect(getBackgroundProcessSnapshot("s69", "h1")?.text).toBe("out");
  });

  it("forgets retired sessions and rejects a late hydration result", async () => {
    resetBackgroundProcessStoreForTests();
    let resolveList: ((value: Array<{ process_id: string; running: boolean }>) => void) |
      undefined;
    const pending = refreshBackgroundProcessSnapshots(
      {
        listSessionBackgroundProcesses: () =>
          new Promise((resolve) => {
            resolveList = resolve;
          }),
        getSessionBackgroundProcessOutput: vi.fn(),
      },
      "s1",
    );
    forgetBackgroundProcessSession("s1");
    resolveList?.([{ process_id: "late", running: true }]);
    await pending;

    expect(getBackgroundProcessSnapshot("s1", "late")).toBeUndefined();
    expect(hasHydratedBackgroundProcesses("s1")).toBe(false);
  });

  it("tolerates missing or null chunks on bootstrap, list, and output snapshots", async () => {
    resetBackgroundProcessStoreForTests();
    applyBackgroundProcessOutputs("s1", [
      {
        process_id: "silent",
        running: true,
        chunks: null as unknown as [],
      },
    ]);
    expect(getBackgroundProcessSnapshot("s1", "silent")).toMatchObject({
      processId: "silent",
      sessionId: "s1",
      running: true,
      text: "",
    });

    await refreshBackgroundProcessSnapshots(
      {
        listSessionBackgroundProcesses: vi.fn(async () => [
          {
            process_id: "silent-list",
            running: true,
            output: {
              process_id: "silent-list",
              running: true,
              chunks: null as unknown as [],
            },
          },
        ]),
        getSessionBackgroundProcessOutput: vi.fn(async () => ({
          process_id: "silent-direct",
          running: true,
          chunks: undefined as unknown as [],
        })),
      },
      "s1",
    );
    expect(getBackgroundProcessSnapshot("s1", "silent-list")).toMatchObject({
      running: true,
      text: "",
    });

    await prepareBackgroundProcessOutput(
      {
        listSessionBackgroundProcesses: vi.fn(async () => []),
        getSessionBackgroundProcessOutput: vi.fn(async () => ({
          process_id: "silent-direct",
          running: true,
          chunks: null as unknown as [],
        })),
      },
      "s1",
      "silent-direct",
    );
    expect(getBackgroundProcessSnapshot("s1", "silent-direct")).toMatchObject({
      running: true,
      text: "",
    });
  });

  it("tracks unknown liveness on status events and clears it on exit", () => {
    applyBackgroundProcessEvent({
      session_id: "s1",
      process_id: "p-live",
      stream: "stdout",
      text: "hello\n",
      end_offset: 6,
      running: true,
      liveness: "active",
    });
    applyBackgroundProcessEvent({
      session_id: "s1",
      process_id: "p-live",
      stream: "status",
      end_offset: 6,
      running: true,
      liveness: "unknown",
    });
    expect(getBackgroundProcessSnapshot("s1", "p-live")).toMatchObject({
      running: true,
      liveness: "unknown",
      text: "hello\n",
    });
    applyBackgroundProcessEvent({
      session_id: "s1",
      process_id: "p-live",
      stream: "exit",
      end_offset: 6,
      running: false,
      exit_code: 0,
    });
    expect(getBackgroundProcessSnapshot("s1", "p-live")).toMatchObject({
      running: false,
      exitCode: 0,
      text: "hello\n",
    });
    expect(getBackgroundProcessSnapshot("s1", "p-live")?.liveness).toBeUndefined();
  });

  it("cancels an open single-process read when a newer full list omits that process", async () => {
    resetBackgroundProcessStoreForTests();
    let resolveSingle!: (output: {
      process_id: string;
      running: boolean;
      chunks: Array<{ offset: number; stream: string; text: string }>;
    }) => void;
    const client = {
      listSessionBackgroundProcesses: vi.fn(),
      getSessionBackgroundProcessOutput: vi.fn(
        () =>
          new Promise<{
            process_id: string;
            running: boolean;
            chunks: Array<{ offset: number; stream: string; text: string }>;
          }>((resolve) => {
            resolveSingle = resolve;
          }),
      ),
    };

    const pending = prepareBackgroundProcessOutput(client, "s1", "gone-proc");
    applyBackgroundProcessOutputs("s1", [
      { process_id: "still-here", running: true, chunks: [{ offset: 0, stream: "stdout", text: "ok" }] },
    ]);
    resolveSingle({
      process_id: "gone-proc",
      running: true,
      chunks: [{ offset: 0, stream: "stdout", text: "stale" }],
    });
    await pending;

    expect(getBackgroundProcessSnapshot("s1", "gone-proc")).toBeUndefined();
    expect(getBackgroundProcessSnapshot("s1", "still-here")?.text).toBe("ok");
  });

  it("keeps evicted output unknown across status and exit events so prepareBackgroundProcessOutput reloads it", async () => {
    resetBackgroundProcessStoreForTests();
    // Seed a target process with output and a known-empty control process.
    applyBackgroundProcessEvent({
      session_id: "s1",
      process_id: "evicted-target",
      stream: "stdout",
      text: "original output\n",
      end_offset: 16,
      running: true,
    });
    expect(getBackgroundProcessText("s1", "evicted-target")).toBe("original output\n");

    // Fill the 4 MiB byte cache using 260 processes (< 512 entry cap) of 8192 chars (~16 KiB each)
    // to trigger real eviction by byte size while keeping evicted-target's status snapshot intact.
    const filler = "a".repeat(8192);
    for (let i = 0; i < 260; i++) {
      applyBackgroundProcessEvent({
        session_id: "s1",
        process_id: `filler-${i}`,
        stream: "stdout",
        text: filler,
        end_offset: filler.length,
        running: true,
      });
    }
    expect(getBackgroundProcessSnapshot("s1", "evicted-target")).toBeDefined();
    expect(getBackgroundProcessText("s1", "evicted-target")).toBeUndefined();

    // Subsequent status and exit events must NOT record "" as known text.
    applyBackgroundProcessEvent({
      session_id: "s1",
      process_id: "evicted-target",
      stream: "status",
      end_offset: 16,
      running: true,
      liveness: "active",
    });
    expect(getBackgroundProcessText("s1", "evicted-target")).toBeUndefined();

    applyBackgroundProcessEvent({
      session_id: "s1",
      process_id: "evicted-target",
      stream: "exit",
      end_offset: 16,
      running: false,
      exit_code: 0,
    });
    expect(getBackgroundProcessText("s1", "evicted-target")).toBeUndefined();

    // Preparing output must still fetch from the host and restore the real text.
    const getSessionBackgroundProcessOutput = vi.fn(async () => ({
      process_id: "evicted-target",
      running: false,
      exit_code: 0,
      chunks: [{ offset: 0, stream: "stdout", text: "reloaded output\n" }],
    }));
    await prepareBackgroundProcessOutput(
      { listSessionBackgroundProcesses: vi.fn(), getSessionBackgroundProcessOutput },
      "s1",
      "evicted-target",
    );
    expect(getSessionBackgroundProcessOutput).toHaveBeenCalledTimes(1);
    expect(getBackgroundProcessText("s1", "evicted-target")).toBe("reloaded output\n");

    // Control: a process whose empty output IS known stays "" across exit and does not re-fetch.
    applyBackgroundProcessOutputs("s2", [
      { process_id: "known-empty", running: true, chunks: [] },
    ]);
    expect(getBackgroundProcessText("s2", "known-empty")).toBe("");
    applyBackgroundProcessEvent({
      session_id: "s2",
      process_id: "known-empty",
      stream: "exit",
      end_offset: 0,
      running: false,
      exit_code: 0,
    });
    expect(getBackgroundProcessText("s2", "known-empty")).toBe("");
    const emptyFetch = vi.fn();
    await prepareBackgroundProcessOutput(
      { listSessionBackgroundProcesses: vi.fn(), getSessionBackgroundProcessOutput: emptyFetch },
      "s2",
      "known-empty",
    );
    expect(emptyFetch).not.toHaveBeenCalled();
  });
});
