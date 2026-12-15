import { describe, expect, it } from "vitest";
import type { Message } from "../api/types.ts";
import {
  draftPromoteFirstTurnComplete,
  rememberDraftProjectExchange,
  shouldShowDraftPromoteBanner,
} from "./draft-promote.ts";

function message(over: Partial<Message> & Pick<Message, "role" | "origin">): Message {
  return {
    id: `${over.role}-${over.origin}-${over.visibility ?? "visible"}`,
    content: "text",
    authority: "user",
    trust_tier: "trusted",
    created_at: "2026-01-01T00:00:00Z",
    ...over,
  };
}

const PROMPT = message({ role: "user", origin: "user" });
const REPLY = message({ role: "assistant", origin: "model" });
const HOST_USER_ROW = message({ role: "user", origin: "host", visibility: "internal" });
const HOST_ASSISTANT_ROW = message({ role: "assistant", origin: "host", visibility: "internal" });

describe("draftPromoteFirstTurnComplete", () => {
  it("completes only on a settled person's prompt and visible reply", () => {
    const prompts = [[], [PROMPT], [HOST_USER_ROW]] as const;
    const replies = [[], [REPLY], [HOST_ASSISTANT_ROW]] as const;
    for (const prompt of prompts) {
      for (const reply of replies) {
        for (const live of [false, true]) {
          expect(
            draftPromoteFirstTurnComplete({ messages: [...prompt, ...reply], live }),
          ).toBe(!live && prompt[0] === PROMPT && reply[0] === REPLY);
        }
      }
    }
  });
});

describe("rememberDraftProjectExchange", () => {
  it("records a project once and reuses the set when unchanged", () => {
    const first = rememberDraftProjectExchange(new Set(), "p1");
    expect(first.has("p1")).toBe(true);
    expect(rememberDraftProjectExchange(first, "p1")).toBe(first);
  });
});

describe("shouldShowDraftPromoteBanner", () => {
  const ready = {
    isDraft: true,
    projectHasExchange: true,
    dismissed: false,
    promotePending: false,
    saveActionVisible: false,
  };

  it("never prompts for a non-draft project", () => {
    expect(shouldShowDraftPromoteBanner({ ...ready, isDraft: false })).toBe(false);
  });

  it("offers one save action as navigation collapses and expands", () => {
    expect(shouldShowDraftPromoteBanner({ ...ready, saveActionVisible: true })).toBe(false);
    expect(shouldShowDraftPromoteBanner({ ...ready, saveActionVisible: false })).toBe(true);
  });

  it("shows on any session once the project has had an exchange", () => {
    expect(shouldShowDraftPromoteBanner(ready)).toBe(true);
  });

  it("hides after project-level dismiss", () => {
    expect(shouldShowDraftPromoteBanner({ ...ready, dismissed: true })).toBe(false);
  });

  it("waits until the project has an exchange", () => {
    expect(
      shouldShowDraftPromoteBanner({ ...ready, projectHasExchange: false }),
    ).toBe(false);
  });

  it("stays quiet while a folder pick is queued", () => {
    expect(shouldShowDraftPromoteBanner({ ...ready, promotePending: true })).toBe(
      false,
    );
  });
});
