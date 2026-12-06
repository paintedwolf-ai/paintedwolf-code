import { createSignal, flush } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import { createSeenMarker } from "./seen-marker.ts";

const settle = () => new Promise<void>((resolve) => setTimeout(resolve, 0));

type Harness = {
  setReadable: (id: string | null) => void;
  setRevision: (rev: string) => void;
  mark: ReturnType<typeof vi.fn>;
  dispose: () => void;
};

function harness(
  readableAt: string | null = "s1",
  revisionAt = "idle:1",
): Harness {
  const [readable, setReadable] = createSignal<string | null>(readableAt);
  const [revision, setRevision] = createSignal(revisionAt);
  const mark = vi.fn(() => Promise.resolve());
  const dispose = createSeenMarker({
    readable,
    revision,
    mark,
  });
  flush();
  return { setReadable, setRevision, mark, dispose };
}

describe("createSeenMarker", () => {
  it("marks the readable session once", () => {
    const h = harness();
    expect(h.mark).toHaveBeenCalledExactlyOnceWith("s1");
    h.dispose();
  });

  it("does not re-mark while nothing has changed", () => {
    const h = harness();
    h.setRevision("idle:1");
    flush();
    expect(h.mark).toHaveBeenCalledOnce();
    h.dispose();
  });

  it("re-marks when a turn lands while the person is watching", async () => {
    const h = harness();
    await settle();
    // A finish observed on screen is marked read immediately.
    h.setRevision("idle:2");
    flush();
    expect(h.mark).toHaveBeenCalledTimes(2);
    h.dispose();
  });

  it("marks nothing while no conversation is readable", () => {
    const h = harness(null);
    expect(h.mark).not.toHaveBeenCalled();
    h.setRevision("idle:2");
    flush();
    expect(h.mark).not.toHaveBeenCalled();
    h.dispose();
  });

  it("stops marking when the conversation stops being readable", () => {
    const h = harness();
    h.setReadable(null);
    h.setRevision("idle:2");
    flush();
    expect(h.mark).toHaveBeenCalledOnce();
    h.dispose();
  });

  it("marks the new session after a switch", () => {
    const h = harness();
    h.setReadable("s2");
    flush();
    expect(h.mark).toHaveBeenLastCalledWith("s2");
    h.dispose();
  });

  it("survives a failed post and re-marks on the next change", async () => {
    const [readable] = createSignal<string | null>("s1");
    const [revision, setRevision] = createSignal("idle:1");
    const mark = vi.fn(() => Promise.reject(new Error("offline")));
    const dispose = createSeenMarker({ readable, revision, mark });
    flush();
    await settle();
    setRevision("idle:2");
    flush();
    expect(mark).toHaveBeenCalledTimes(2);
    dispose();
  });

  it("reports each time a session becomes readable, before its stamp posts", () => {
    const [readable, setReadable] = createSignal<string | null>("s1");
    const [revision] = createSignal("idle:1");
    const calls: string[] = [];
    const dispose = createSeenMarker({
      readable,
      revision,
      mark: (id) => {
        calls.push(`mark:${id}`);
        return Promise.resolve();
      },
      onReadable: (id) => calls.push(`readable:${id}`),
    });
    flush();
    setReadable(null);
    flush();
    // Back to the same chat without new rows: no fresh stamp, but a fresh look.
    setReadable("s1");
    flush();
    setReadable("s2");
    flush();
    expect(calls).toEqual(["readable:s1", "mark:s1", "readable:s1", "readable:s2", "mark:s2"]);
    dispose();
  });

  it("collapses changes during a post into one trailing post", async () => {
    const [readable] = createSignal<string | null>("s1");
    const [revision, setRevision] = createSignal("busy:1");
    const posts: Array<() => void> = [];
    const mark = vi.fn(() => new Promise<void>((resolve) => posts.push(resolve)));
    const dispose = createSeenMarker({ readable, revision, mark });
    flush();
    for (let n = 2; n <= 20; n++) setRevision(`busy:${n}`);
    flush();
    expect(mark).toHaveBeenCalledOnce();
    posts.shift()?.();
    await settle();
    expect(mark).toHaveBeenCalledTimes(2);
    posts.shift()?.();
    await settle();
    expect(mark).toHaveBeenCalledTimes(2);
    dispose();
  });

  it("drops the trailing post when the session is no longer readable", async () => {
    const [readable, setReadable] = createSignal<string | null>("s1");
    const [revision, setRevision] = createSignal("busy:1");
    let finish = () => {};
    const mark = vi.fn(() => new Promise<void>((resolve) => { finish = resolve; }));
    const dispose = createSeenMarker({ readable, revision, mark });
    flush();
    setRevision("busy:2");
    flush();
    setReadable(null);
    flush();
    finish();
    await settle();
    expect(mark).toHaveBeenCalledOnce();
    dispose();
  });

  it("does not hold one session's stamp behind another's", () => {
    const [readable, setReadable] = createSignal<string | null>("s1");
    const [revision] = createSignal("idle:1");
    const mark = vi.fn(() => new Promise<void>(() => {}));
    const dispose = createSeenMarker({ readable, revision, mark });
    flush();
    setReadable("s2");
    flush();
    expect(mark.mock.calls).toEqual([["s1"], ["s2"]]);
    dispose();
  });

  it("stops marking after dispose", () => {
    const h = harness();
    h.dispose();
    h.setRevision("idle:2");
    flush();
    expect(h.mark).toHaveBeenCalledOnce();
  });

  it("releases a synchronously failed stamp for the next revision", async () => {
    const [readable] = createSignal<string | null>("s1");
    const [revision, setRevision] = createSignal("idle:1");
    const mark = vi.fn((): Promise<void> => {
      throw new Error("gone");
    });
    const dispose = createSeenMarker({ readable, revision, mark });
    flush();
    await settle();
    setRevision("idle:2");
    flush();
    expect(mark).toHaveBeenCalledTimes(2);
    dispose();
  });

  it("gates re-marking on advancing seen position across toggles and session switches", async () => {
    const [readable, setReadable] = createSignal<string | null>("s1");
    const [revision, setRevision] = createSignal("");
    const [position, setPosition] = createSignal(0);
    const mark = vi.fn(() => Promise.resolve());
    const dispose = createSeenMarker({ readable, revision, position, mark });
    flush();
    await settle();
    expect(mark).toHaveBeenCalledTimes(1);

    // Initial status hydration at the same position does not re-send.
    setRevision("idle");
    flush();
    await settle();
    expect(mark).toHaveBeenCalledTimes(1);

    // Advancing the seen position sends once.
    setPosition(4);
    flush();
    await settle();
    expect(mark).toHaveBeenCalledTimes(2);

    // Regressing or repeating the same position never re-sends.
    setPosition(0);
    flush();
    setPosition(4);
    flush();
    await settle();
    expect(mark).toHaveBeenCalledTimes(2);

    // Switching away to another session and back without advancing does not re-send s1.
    setReadable("s2");
    setPosition(1);
    flush();
    await settle();
    expect(mark).toHaveBeenCalledTimes(3);
    setReadable("s1");
    setPosition(4);
    flush();
    await settle();
    expect(mark).toHaveBeenCalledTimes(3);

    // Advancing s1 sends again.
    setPosition(5);
    flush();
    await settle();
    expect(mark).toHaveBeenCalledTimes(4);
    expect(mark).toHaveBeenLastCalledWith("s1");
    dispose();
  });
});
