import { afterEach, describe, expect, it, vi } from "vitest";
import { nativeUpdateService, type NativeUpdateState } from "./update-service.ts";
import { updateFixture } from "./update-test-fixture.ts";

type HostListener = (event: { payload: unknown }) => void;

const listeners = new Map<string, Set<HostListener>>();
const invoke = vi.fn(async () => ({}));
const listenHostEvent = vi.fn(async (eventName: string, handler: HostListener) => {
  let bucket = listeners.get(eventName);
  if (!bucket) {
    bucket = new Set();
    listeners.set(eventName, bucket);
  }
  bucket.add(handler);
  return () => {
    bucket.delete(handler);
  };
});

function emitHostEvent(eventName: string, payload: unknown) {
  for (const handler of listeners.get(eventName) ?? []) {
    handler({ payload });
  }
}

vi.mock("@tauri-apps/api/core", () => ({
  invoke: (...args: unknown[]) => invoke(...(args as [])),
}));
vi.mock("../../platform/windows/window-channel.ts", () => ({
  listenHostEvent: (eventName: string, handler: HostListener) =>
    listenHostEvent(eventName, handler),
}));

afterEach(() => {
  vi.unstubAllGlobals();
  listeners.clear();
  invoke.mockClear();
  listenHostEvent.mockClear();
});

describe("native update service", () => {
  it("reaches the update feed only through native commands", async () => {
    const fetch = vi.fn();
    vi.stubGlobal("fetch", fetch);

    await nativeUpdateService.getState();
    await nativeUpdateService.setAutomaticUpdatesEnabled(false);
    await nativeUpdateService.setChannel("preview");
    await nativeUpdateService.check();
    await nativeUpdateService.download("release-1");
    await nativeUpdateService.retry("release-1");
    await nativeUpdateService.restart("release-1");
    const stop = await nativeUpdateService.subscribe(() => {});
    stop();

    expect(fetch).not.toHaveBeenCalled();
    expect(invoke.mock.calls).toEqual([
      ["get_update_state"],
      ["set_automatic_updates_enabled", { enabled: false }],
      ["set_update_channel", { channel: "preview" }],
      ["check_update"],
      ["download_update", { expectedReleaseId: "release-1" }],
      ["retry_update", { expectedReleaseId: "release-1" }],
      ["restart_to_update", { expectedReleaseId: "release-1" }],
    ]);
    expect(listenHostEvent).toHaveBeenCalledTimes(1);
    expect(listenHostEvent).toHaveBeenCalledWith("update-state-changed", expect.any(Function));
  });

  it("delivers successive update-state-changed payloads and stops after unsubscribe", async () => {
    const received: NativeUpdateState[] = [];
    const stop = await nativeUpdateService.subscribe((state) => received.push(state));

    const first = updateFixture({ revision: 2, discovery: "checking" });
    const second = updateFixture({
      revision: 3,
      discovery: "available",
      installation: "downloading",
      downloaded_bytes: 512,
      total_bytes: 1024,
    });
    const afterStop = updateFixture({ revision: 4, installation: "staged", staged_release_id: "rel-4" });

    emitHostEvent("unrelated-event", first);
    expect(received).toEqual([]);

    emitHostEvent("update-state-changed", first);
    emitHostEvent("update-state-changed", second);
    expect(received).toEqual([first, second]);

    stop();
    emitHostEvent("update-state-changed", afterStop);
    expect(received).toEqual([first, second]);
  });
});
