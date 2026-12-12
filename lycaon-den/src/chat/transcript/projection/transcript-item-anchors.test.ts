// @vitest-environment jsdom
import { measureActivityGroupMemberOffsetPx, transcriptToolTarget, visibleTranscriptToolTarget } from "./activity-group-anchors.ts";
import { createRoot, createSignal } from "solid-js";
import { describe, expect, it } from "vitest";
import { fileEditPreviewFixture } from "../../../test/file-edit-fixture.ts";
import type { TranscriptItem } from "./transcript-item-model.ts";
import {
  bindTranscriptSpanAnchors,
  transcriptItemContainsMessage,
} from "./transcript-item-anchors.ts";

describe("visibleTranscriptToolTarget", () => {
  it("follows nested disclosures down to the selected command as they open", () => {
    const root = document.createElement("div");
    root.innerHTML = '<div id="outer" data-transcript-disclosure><button>Activity</button><div id="inner" data-transcript-disclosure><button>Task</button><div class="den-tool-part" data-transcript-disclosure data-tool-call-id="chosen"><button>Command</button></div></div></div>';
    const outer = root.querySelector<HTMLElement>("#outer")!;
    const inner = root.querySelector<HTMLElement>("#inner")!;
    const command = root.querySelector<HTMLElement>("[data-tool-call-id]")!;
    expect(visibleTranscriptToolTarget(root, "chosen")).toBe(outer);
    outer.setAttribute("data-expanded", String(true));
    expect(visibleTranscriptToolTarget(root, "chosen")).toBe(inner);
    inner.setAttribute("data-expanded", String(true));
    expect(visibleTranscriptToolTarget(root, "chosen")).toBe(command);
    outer.setAttribute("data-expanded", String(false));
    expect(visibleTranscriptToolTarget(root, "chosen")).toBe(outer);
  });

  it("keeps the containing card selected while its body is animating", () => {
    const root = document.createElement("div");
    root.innerHTML = '<div id="card" data-transcript-disclosure data-expanded="true" data-animating="true"><button>Activity</button><div class="den-tool-part" data-tool-call-id="chosen"></div></div>';
    expect(visibleTranscriptToolTarget(root, "chosen")).toBe(root.querySelector("#card"));
    root.querySelector("#card")!.removeAttribute("data-animating");
    expect(visibleTranscriptToolTarget(root, "chosen")).toBe(root.querySelector("[data-tool-call-id]"));
  });
});

describe("transcriptToolTarget", () => {
  it("finds a folded diff through its row's tool-call identities", () => {
    const root = document.createElement("div");
    root.innerHTML = '<div data-tool-call-ids="first second"><div class="den-diff-group" data-tool-call-ids="first second" data-transcript-disclosure><button>1 file changed</button></div></div>';
    expect(transcriptToolTarget(root, "second")).toBe(root.querySelector(".den-diff-group"));
    expect(transcriptToolTarget(root, "sec")).toBeNull();
  });
  it("returns the visible card around a nested tool marker", () => {
    const root = document.createElement("div");
    root.innerHTML = `
      <article class="den-tool-part">
        <div data-tool-call-id="t1"></div>
      </article>
    `;

    expect(transcriptToolTarget(root, "t1")).toBe(
      root.querySelector(".den-tool-part"),
    );
  });

  it("matches tool IDs without building a selector from them", () => {
    const root = document.createElement("div");
    const card = document.createElement("div");
    card.className = "den-tool-part";
    card.dataset.toolCallId = 'call"1';
    root.append(card);

    expect(transcriptToolTarget(root, 'call"1')).toBe(card);
  });
});

it("a pending seat becomes a navigation target only after host confirmation", () => {
  const pending = { kind: "prompt" as const, operationId: "op", text: "hello", state: "sending" as const, createdAt: 1 };
  expect(transcriptItemContainsMessage({ kind: "pending_user", key: "op", text: "hello", pending }, "op")).toBe(false);
  expect(transcriptItemContainsMessage({ kind: "user", key: "op", text: "hello" }, "op")).toBe(true);
});

describe("regrouped activity group anchors", () => {
  it("transfers multi-section activity_group disclosures and diff-file keys across prepend, eviction, and merge", () => {
    const groupItem = (lead: string, entries: string[], paths: string[] = []): TranscriptItem => ({
      kind: "activity_group",
      key: `activity-group:${lead}`,
      sectionOrder: ["activities", "approvals", "files"],
      headline: "editing files",
      anchorMessageId: lead,
      approvals: [{ kind: "checkpoint", key: "checkpoint:cp-1", parentMessageId: lead, meta: { checkpoint_id: "cp-1", kind: "tool_approval", status: "approved" } }],
      folds: paths.map((path) => {
        const snap = fileEditPreviewFixture({ path, before: "", after: "x" });
        return {
          path,
          key: `activity-group:${lead}\0${path}`,
          net: snap,
          steps: [{ key: `${lead}:0`, messageId: lead, toolCallId: lead, tool: "write", snapshot: snap }],
        };
      }),
      entries: entries.map((entry) => ({ kind: "index_warming", key: entry, meta: {} as never })),
    });

    const openKeys = new Set<string>([
      "activity-group-approvals:activity-group:call-b",
      "activity-group-files:activity-group:call-b",
      "activity-group-activities:activity-group:call-b",
      "diff-file:activity-group:call-b\0src/a.go",
    ]);
    let items: TranscriptItem[] = [groupItem("call-b", ["call-b", "call-c"], ["src/a.go"])];
    const [tick, setTick] = createSignal(0);
    const { resolve, dispose } = createRoot((dispose) => {
      const resolve = bindTranscriptSpanAnchors({
        items: () => {
          tick();
          return items;
        },
        isOpen: (key) => openKeys.has(key),
        rename: (from, to) => {
          if (openKeys.delete(from)) openKeys.add(to);
        },
      });
      return { resolve, dispose };
    });
    try {
      setTick(1);

      items = [groupItem("call-a", ["call-a", "call-b", "call-c"], ["src/a.go"])];
      expect(resolve("activity-group:call-b")).toMatchObject({
        rowKey: "activity-group:call-a",
        offsetPx: 42,
      });
      expect([...openKeys].sort()).toEqual([
        "activity-group-activities:activity-group:call-a",
        "activity-group-approvals:activity-group:call-a",
        "activity-group-files:activity-group:call-a",
        "diff-file:activity-group:call-a\0src/a.go",
      ]);

      items = [groupItem("call-b", ["call-b", "call-c"], ["src/a.go"])];
      expect(resolve("activity-group:call-a")).toEqual({
        rowKey: "activity-group:call-b",
        offsetPx: -42,
      });
      expect(openKeys.has("diff-file:activity-group:call-b\0src/a.go")).toBe(true);
    } finally {
      dispose();
    }
  });

  it("prefers the path-matching command card and Activities disclosure shell in transcriptToolTarget", () => {
    const root = document.createElement("div");
    root.innerHTML = `
      <div data-msg-id="activity-group:c1" data-tool-call-ids="c1">
        <div data-activity-group-section="approvals">
          <div class="den-transcript-disclosure-card" data-transcript-disclosure="">Approvals</div>
        </div>
        <div data-activity-group-section="activities">
          <div id="act-shell" data-tool-call-ids="c1" data-transcript-disclosure="">Activities</div>
        </div>
      </div>
    `;
    expect(transcriptToolTarget(root, "c1")?.id).toBe("act-shell");

    const openRoot = document.createElement("div");
    openRoot.innerHTML = `
      <div class="den-tool-part" data-tool-call-id="cmd-348" data-activity-mutate-path="a.go">Write a.go and pkg/b_test.go and data.go</div>
      <div id="target-b" class="den-tool-part" data-tool-call-id="cmd-348" data-activity-mutate-path="pkg/b_test.go">Write b_test.go</div>
    `;
    expect(transcriptToolTarget(openRoot, "cmd-348", "pkg/b_test.go")?.id).toBe("target-b");
    expect(transcriptToolTarget(openRoot, "cmd-348", "data.go")).toBeNull();
    expect(transcriptToolTarget(openRoot, "unknown", "a.go")).toBeNull();
  });
});


it("keeps the scroll anchor on a regrouped command or checkpoint", () => {
  const root = document.createElement("div");
  root.innerHTML = `
    <div data-msg-id="activity-group:command">
      <div data-testid="activity-group-card">
        <section data-activity-group-section="activities">
          <div data-activity-entry-key="first"></div>
          <div data-activity-entry-key="second"></div>
        </section>
        <section data-activity-group-section="approvals">
          <div data-checkpoint-id="review"></div>
        </section>
      </div>
    </div>
  `;
  const tops = [
    ["[data-msg-id]", 100],
    ['[data-testid="activity-group-card"]', 110],
    ['[data-activity-group-section="activities"]', 135],
    ['[data-activity-entry-key="first"]', 150],
    ['[data-activity-entry-key="second"]', 174],
    ['[data-activity-group-section="approvals"]', 210],
  ] as const;
  for (const [selector, top] of tops) {
    root.querySelector(selector)!.getBoundingClientRect = () => ({ top }) as DOMRect;
  }
  const key = "activity-group:command";
  expect(measureActivityGroupMemberOffsetPx(root, key, "second", true, true, true)).toBe(59);
  expect(measureActivityGroupMemberOffsetPx(root, key, "second", false, true, true)).toBe(35);
  expect(measureActivityGroupMemberOffsetPx(root, key, "first", true, false, true)).toBe(50);
  expect(measureActivityGroupMemberOffsetPx(root, key, "checkpoint:review", true, true, false)).toBe(100);
  expect(measureActivityGroupMemberOffsetPx(root, key, "missing", true, true, false)).toBeUndefined();
});
