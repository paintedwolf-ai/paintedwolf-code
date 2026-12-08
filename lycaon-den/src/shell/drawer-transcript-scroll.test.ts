// @vitest-environment jsdom
import { describe, expect, it, vi } from "vitest";
import { pinDrawerTranscriptSection, revealDrawerTranscriptEntry } from "./drawer-transcript-scroll.ts";
import {
  bindScrollportMotion,
  unbindScrollportMotion,
} from "../platform/scrolling/scrollport-motion.ts";

describe("drawer-transcript-scroll", () => {
  it("pinDrawerTranscriptSection glides the host under stacked headers", async () => {
    const pane = document.createElement("div");
    const summary = document.createElement("div");
    summary.className = "den-worker-transcript-section-summary";
    Object.defineProperty(summary, "offsetHeight", { value: 32 });
    const section = document.createElement("div");
    section.setAttribute("data-section", "progress");
    const body = document.createElement("div");
    body.className = "den-worker-transcript-section-body";
    section.appendChild(body);
    pane.appendChild(summary);
    pane.appendChild(section);
    document.body.appendChild(pane);

    Object.defineProperty(pane, "scrollTop", { value: 0, writable: true });
    Object.defineProperty(pane, "scrollHeight", { value: 500 });
    Object.defineProperty(pane, "clientHeight", { value: 200 });
    bindScrollportMotion(pane, pane, pane);
    vi.spyOn(body, "getBoundingClientRect").mockReturnValue({
      top: 120,
      bottom: 200,
      left: 0,
      right: 0,
      width: 0,
      height: 80,
      x: 0,
      y: 120,
      toJSON: () => ({}),
    });
    vi.spyOn(pane, "getBoundingClientRect").mockReturnValue({
      top: 0,
      bottom: 400,
      left: 0,
      right: 0,
      width: 0,
      height: 400,
      x: 0,
      y: 0,
      toJSON: () => ({}),
    });

    await expect(pinDrawerTranscriptSection({
      pane,
      sectionKey: "progress",
      sectionIndex: 1,
    })).resolves.toBe(true);
    expect(pane.scrollTop).toBe(56);
    unbindScrollportMotion(pane);
    pane.remove();
  });

  it("lands an entry, or a section's body, just below the titles pinned above it", async () => {
    const rect = (top: number) => ({ top, bottom: top + 40, left: 0, right: 0, width: 0, height: 40, x: 0, y: top, toJSON: () => ({}) });
    const pane = document.createElement("div");
    const sections = [0, 1, 2].map((index) => {
      const section = document.createElement("div");
      section.className = "den-worker-transcript-section";
      const summary = document.createElement("button");
      summary.className = "den-worker-transcript-section-summary";
      // The stylesheet stacks each title one header below the last, less the shared border.
      summary.style.top = `${index * 31}px`;
      Object.defineProperty(summary, "offsetHeight", { value: 32 });
      const body = document.createElement("div");
      body.className = "den-worker-transcript-section-body";
      section.append(summary, body);
      pane.appendChild(section);
      return { section, body };
    });
    const entry = document.createElement("li");
    sections[2]!.body.appendChild(entry);
    document.body.appendChild(pane);
    Object.defineProperty(pane, "scrollTop", { value: 0, writable: true });
    Object.defineProperty(pane, "scrollHeight", { value: 5000 });
    Object.defineProperty(pane, "clientHeight", { value: 400 });
    bindScrollportMotion(pane, pane, pane);
    vi.spyOn(pane, "getBoundingClientRect").mockReturnValue(rect(0));
    vi.spyOn(entry, "getBoundingClientRect").mockReturnValue(rect(900));
    vi.spyOn(sections[1]!.body, "getBoundingClientRect").mockReturnValue(rect(600));

    await expect(revealDrawerTranscriptEntry(entry)).resolves.toBe(true);
    expect(pane.scrollTop).toBe(900 - (2 * 31 + 32));
    pane.scrollTop = 0;
    await expect(revealDrawerTranscriptEntry(sections[1]!.section)).resolves.toBe(true);
    expect(pane.scrollTop).toBe(600 - (31 + 32));
    unbindScrollportMotion(pane);
    pane.remove();
  });
});
