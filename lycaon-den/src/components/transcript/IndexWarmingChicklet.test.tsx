import { flush } from "solid-js";
import { disclosureToggle, expectSameCollapsedFace, rowSpokenLabel, rowVisibleText } from "../../test/transcript-disclosure-fixture.ts";
import { fireEvent, render } from "@solidjs/testing-library";
import { describe, expect, it } from "vitest";
import { INDEX_WARMING_SKIP_KIND, INDEX_WARMING_TIER } from "../../api/vocab.generated.ts";
import type { IndexWarmingMeta } from "../../api/types.ts";
import {
  indexWarmingChickletTitle,
  indexWarmingSkipNote,
  indexWarmingStatsLine,
  indexWarmingTierDetail,
  indexWarmingToolName,
  indexWarmingTopicNote,
  indexWarmingTriggerDetail,
  indexWarmingTriggerPhrase,
} from "../../chat/transcript/projection/index-warming-copy.ts";
import { IndexWarmingChicklet } from "./IndexWarmingChicklet.tsx";

describe("IndexWarmingChicklet", () => {
  it("uses the tool chicklet shell for a completed activity", () => {
    const { container } = render(() => (
      <IndexWarmingChicklet
        meta={{
          trigger: "declared_url",
          tier: "crawl",
          topic: "docs.example",
          hosts: ["docs.example", "news.example"],
          pages: 3,
        }}
      />
    ));
    const chicklet = container.querySelector('[data-testid="index-warming-chicklet"]');
    expect(chicklet?.classList.contains("den-tool-part")).toBe(true);
    expect(container.querySelector(".den-tool-part-name")?.textContent).toBe(
      indexWarmingToolName,
    );
    expect(chicklet?.getAttribute("data-status")).toBe("done");
  });

  it("keeps the summary off the row and topic text out of the spoken label", () => {
    const meta: IndexWarmingMeta = { trigger: "search", tier: "crawl", topic: "tailwind dark mode", hosts: ["tailwindcss.com"], pages: 2 };
    const { container } = render(() => <IndexWarmingChicklet meta={meta} />);
    const card = container.querySelector('[data-testid="index-warming-chicklet"]');
    const title = rowSpokenLabel(card);
    expect(rowVisibleText(card)).not.toContain(indexWarmingChickletTitle(meta));
    expect(title).toContain(indexWarmingChickletTitle(meta));
    expect(title).toContain("after web_search");
    expect(title).toContain("1 host");
    expect(title).not.toContain("tailwind dark mode");
  });

  it("prefers crawl stats over seed skip_reason in the spoken label", () => {
    const { container } = render(() => (
      <IndexWarmingChicklet
        meta={{
          trigger: "declared_url",
          tier: "crawl",
          topic: "tailwind dark mode",
          hosts: ["tailwindcss.com"],
          pages: 2,
          skip_reason: "hourly seed cap", skip_kind: "hourly_seed_cap",
        }}
      />
    ));
    const card = container.querySelector('[data-testid="index-warming-chicklet"]');
    const title = rowSpokenLabel(card);
    expect(title).toContain("1 host");
    expect(title).not.toContain("hourly seed cap");
    expect(title).not.toContain("tailwind dark mode");
    flush(() => fireEvent.click(disclosureToggle(card)));
    expect(container.textContent).toContain(
      indexWarmingSkipNote("hourly seed cap", "hourly_seed_cap"),
    );
  });

  it("states its outcome on the row and leads the opened body with its counts", () => {
    const meta: IndexWarmingMeta = { trigger: "fetch", tier: "crawl", hosts: ["docs.example", "news.example"], pages: 3 };
    const finished = render(() => <IndexWarmingChicklet meta={meta} entryKey="warm-finished" sessionId="warming-test" />);
    const card = finished.container.querySelector('[data-testid="index-warming-chicklet"]');
    const outcome = card?.querySelector('[data-testid="tool-part-completion"]')?.textContent ?? "";
    expect(outcome).not.toBe("");
    expect(rowSpokenLabel(card)).toContain(outcome);
    flush(() => fireEvent.click(disclosureToggle(card)));
    expect(card?.querySelector(".den-tool-part-card-note")?.textContent).toBe(indexWarmingStatsLine(meta));
    const skipped = render(() => <IndexWarmingChicklet meta={{ ...meta, skip_reason: "discovery busy" }} />);
    expect(skipped.container.querySelector('[data-testid="tool-part-completion"]')?.textContent).not.toBe(outcome);
  });

  it("explains declared-URL warms and site topic in the expanded body", () => {
    const { container } = render(() => (
      <IndexWarmingChicklet
        meta={{
          trigger: "declared_url",
          tier: "crawl",
          topic: "widget frobnicator",
          pages: 1,
        }}
      />
    ));
    flush(() => fireEvent.click(
      disclosureToggle(container.querySelector('[data-testid="index-warming-chicklet"]')),
    ));
    expect(container.textContent).toContain(indexWarmingTriggerDetail("declared_url"));
    expect(container.textContent).toContain(
      indexWarmingTopicNote("widget frobnicator", "declared_url"),
    );
  });

  it("explains fetch-triggered warms in the expanded body", () => {
    const { container } = render(() => (
      <IndexWarmingChicklet
        meta={{
          trigger: "fetch",
          tier: "crawl",
          topic: "Widget guide",
          pages: 1,
        }}
      />
    ));
    flush(() => fireEvent.click(
      disclosureToggle(container.querySelector('[data-testid="index-warming-chicklet"]')),
    ));
    expect(container.textContent).toContain(indexWarmingTriggerDetail("fetch"));
  });
});

describe("indexWarmingChickletTitle", () => {
  it("covers all session warm triggers without topic snippets", () => {
    expect(indexWarmingTriggerPhrase("search")).toBe("after web_search");
    expect(indexWarmingTriggerPhrase("fetch")).toBe("after fetch_url");
    expect(indexWarmingTriggerPhrase("bootstrap")).toBe("background prefetch");
    expect(indexWarmingTriggerDetail("stack_warm")).toContain("Background work");
    expect(indexWarmingTopicNote("  docs.example  ", "history_rewarm")).toBe("docs.example");
    expect(
      indexWarmingChickletTitle({
        trigger: "fetch",
        pages: 1,
        topic: "Widget guide",
      }),
    ).toBe("after fetch_url · 0 hosts, 1 page");
  });

  it("distinguishes seeded tiers and keeps only the skip detail supplied by the host contract", () => {
    const crawl = indexWarmingTierDetail(INDEX_WARMING_TIER.CRAWL);
    const seed = indexWarmingTierDetail(INDEX_WARMING_TIER.SEED);
    const unknown = indexWarmingTierDetail("future_tier" as IndexWarmingMeta["tier"]);
    expect(indexWarmingTierDetail(undefined)).toBeNull();
    if (!crawl || !seed || !unknown) throw new Error("Warming evidence needs distinct visible detail");
    expect(new Set([crawl, seed, unknown]).size).toBe(3);
    expect(indexWarmingTierDetail(INDEX_WARMING_TIER.CRAWL_SEED)).toBe(seed);
    const kinds = Object.values(INDEX_WARMING_SKIP_KIND);
    const notes = new Set<string>();
    for (const kind of kinds) {
      const note = indexWarmingSkipNote("detail-one", kind);
      notes.add(note);
      if (kind === INDEX_WARMING_SKIP_KIND.SEED_FAILURE) {
        expect(note).toContain("detail-one");
        expect(note).toBe(indexWarmingSkipNote("detail-one", undefined));
      } else {
        expect(note).toBe(indexWarmingSkipNote("detail-two", kind));
        expect(note).not.toContain("detail-one");
      }
    }
    expect(notes.size).toBe(kinds.length);
    const { container } = render(() => (
      <IndexWarmingChicklet meta={{ trigger: "search", tier: "crawl+seed", skip_kind: "seed_failure", skip_reason: "detail-one" }} />
    ));
    const card = container.querySelector('[data-testid="index-warming-chicklet"]');
    flush(() => fireEvent.click(disclosureToggle(card)));
    expect(container.textContent).toContain(seed);
    expect(container.textContent).toContain("detail-one");
    expect(container.textContent).not.toContain(crawl);
  });

  it("keeps unrecognized runtime trigger, tier, and skip_kind visibly unknown", () => {
    const unknownTrigger = "future_trigger" as IndexWarmingMeta["trigger"];
    const unknownTier = "future_tier" as IndexWarmingMeta["tier"];
    const unknownSkipKind = "future_skip_kind" as IndexWarmingMeta["skip_kind"];

    expect(indexWarmingTriggerPhrase(unknownTrigger)).toBe("unknown prefetch trigger");
    expect(indexWarmingTriggerPhrase(unknownTrigger)).not.toBe("background prefetch");
    expect(indexWarmingTriggerDetail(unknownTrigger)).toContain("unrecognized trigger");
    expect(indexWarmingTriggerDetail(unknownTrigger)).not.toContain("Background work");
    expect(indexWarmingTopicNote("  docs.example  ", unknownTrigger)).toBe("docs.example");
    expect(indexWarmingTierDetail(unknownTier)).toContain("Unrecognized warming tier");
    expect(indexWarmingSkipNote("custom limit", unknownSkipKind)).toBe(
      "Skipped (unrecognized reason) — custom limit.",
    );

    const { container } = render(() => (
      <IndexWarmingChicklet
        meta={{
          trigger: unknownTrigger,
          tier: unknownTier,
          topic: "docs.example",
          pages: 1,
          skip_reason: "custom limit",
          skip_kind: unknownSkipKind,
        }}
      />
    ));
    const card = container.querySelector('[data-testid="index-warming-chicklet"]');
    expect(rowSpokenLabel(card)).toContain("unknown prefetch trigger");
    expect(rowSpokenLabel(card)).not.toContain("background prefetch");
    flush(() => fireEvent.click(disclosureToggle(card)));
    expect(container.textContent).toContain("unrecognized trigger");
    expect(container.textContent).toContain("Unrecognized warming tier");
    expect(container.textContent).toContain("Skipped (unrecognized reason) — custom limit.");
  });
});

describe("IndexWarmingChicklet under the WebKitGTK AT-SPI workaround", () => {
  it("shows the same collapsed card", async () => {
    await expectSameCollapsedFace(() => {
      const view = render(() => (
        <IndexWarmingChicklet
          meta={{ trigger: "declared_url", tier: "crawl", topic: "docs.example", hosts: ["docs.example", "news.example"], pages: 3, skip_reason: "hourly seed cap" }}
        />
      ));
      return { card: () => view.container.querySelector('[data-testid="index-warming-chicklet"]'), unmount: view.unmount };
    });
  });
});
