// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { installLiveRegionBridge } from "./live-region-bridge.ts";

const settle = () => Promise.resolve().then(() => Promise.resolve());

describe("installLiveRegionBridge same-tick nested insertions", () => {
  const cleanups: Array<() => void> = [];

  afterEach(() => {
    while (cleanups.length > 0) cleanups.pop()!();
  });

  function mount(html: string) {
    const root = document.createElement("div");
    root.innerHTML = html;
    document.body.append(root);
    const announce = vi.fn();
    const dispose = installLiveRegionBridge(root, announce);
    cleanups.push(() => {
      dispose();
      root.remove();
    });
    return { root, announce };
  }

  it("announces once when an empty box and an alert inside it are appended to an assertive region in one step", async () => {
    const { root, announce } = mount('<div aria-live="assertive" id="outer"></div>');
    const outer = root.querySelector("#outer")!;
    const box = document.createElement("div");
    outer.append(box);
    const alert = document.createElement("span");
    alert.setAttribute("role", "alert");
    alert.textContent = "Disk full";
    box.append(alert);
    await settle();
    expect(announce.mock.calls).toEqual([["Disk full", "assertive"]]);
  });

  it("announces once when an empty box and a non-atomic assertive alert inside it are appended to a polite log in one step", async () => {
    const { root, announce } = mount('<div role="log" id="log"></div>');
    const log = root.querySelector("#log")!;
    const box = document.createElement("div");
    log.append(box);
    const alert = document.createElement("span");
    alert.setAttribute("aria-live", "assertive");
    alert.textContent = "Connection lost";
    box.append(alert);
    await settle();
    expect(announce.mock.calls).toEqual([["Connection lost", "assertive"]]);
  });

  it("announces once when an empty box and plain text child are appended to a non-atomic polite log in one step", async () => {
    const { root, announce } = mount('<div role="log" id="log"></div>');
    const log = root.querySelector("#log")!;
    const box = document.createElement("div");
    log.append(box);
    const line = document.createElement("span");
    line.textContent = "Saved";
    box.append(line);
    await settle();
    expect(announce.mock.calls).toEqual([["Saved", "polite"]]);
  });
});
