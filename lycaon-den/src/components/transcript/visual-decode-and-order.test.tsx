import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { Message } from "../../api/types.ts";
import { ArtifactDedupProvider } from "../../chat/visual/artifact-dedup-context.tsx";
import { buildCanonicalArtifactPlacement } from "../../chat/visual/visual-artifact-canonical.ts";
import { resetVisualArtifactSessionMemoryForTests } from "../../chat/visual/visual-artifact-reveal.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { TranscriptVisualArtifact } from "./TranscriptVisualArtifact.tsx";
import { VisualPresentBlock } from "./VisualPresentBlock.tsx";

function pngBlob(): Blob {
  const bytes = Uint8Array.from([
    0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d, 0x49,
    0x48, 0x44, 0x52, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01, 0x08, 0x02,
    0x00, 0x00, 0x00, 0x90, 0x77, 0x53, 0xde, 0x00, 0x00, 0x00, 0x0c, 0x49, 0x44,
    0x41, 0x54, 0x08, 0xd7, 0x63, 0xf8, 0xcf, 0xc0, 0x00, 0x00, 0x00, 0x03, 0x00,
    0x01, 0x00, 0x05, 0xfe, 0xd4, 0xef, 0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4e,
    0x44, 0xae, 0x42, 0x60, 0x82,
  ]);
  return new Blob([bytes], { type: "image/png" });
}

afterEach(() => {
  cleanup();
  resetVisualArtifactSessionMemoryForTests();
  vi.restoreAllMocks();
});

describe("TranscriptVisualArtifact decode failure, recovery, and VisualPresentBlock order", () => {
  it("clears aria-busy and shows local error on image decode failure, then recovers on replacement", async () => {
    let urlSeq = 0;
    vi.spyOn(URL, "createObjectURL").mockImplementation(() => `blob:img-${++urlSeq}`);
    vi.spyOn(URL, "revokeObjectURL").mockImplementation(() => {});

    const client = stubClient({
      getSessionArtifact: vi.fn(async (_sid: string, id: string) => {
        if (id === "art-net-fail") throw new Error("network down");
        return id === "art-corrupt"
          ? new Blob(["not-a-valid-png"], { type: "image/png" })
          : pngBlob();
      }),
    });

    const [artifactId, setArtifactId] = createSignal("art-corrupt");
    const view = render(() => (
      <TranscriptVisualArtifact
        artifact={{ id: artifactId(), mime: "image/png", source: "capture", caption: "Shot" }}
        sessionId="sess-decode"
        client={client}
      />
    ));

    const corruptImg = await waitFor(() => {
      const el = view.container.querySelector("img");
      if (!el) throw new Error("waiting for img");
      return el;
    });

    // Simulate decode failure on current image.
    flush(() => fireEvent.error(corruptImg));
    const frameBtn = screen.getByTestId("transcript-visual-artifact-enlarge") as HTMLButtonElement;
    expect(frameBtn.getAttribute("aria-busy")).toBe("false");
    expect(frameBtn.disabled).toBe(true);
    expect(screen.getByTestId("transcript-visual-error")).not.toBeNull();

    // Contrast: network fetch failure also settles with local error.
    flush(() => setArtifactId("art-net-fail"));
    await waitFor(() => expect(screen.getByTestId("transcript-visual-error")).not.toBeNull());
    expect(frameBtn.getAttribute("aria-busy")).toBe("false");
    expect(frameBtn.disabled).toBe(true);

    // Live recovery: switch to a decodable image.
    flush(() => setArtifactId("art-good"));
    const goodImg = await waitFor(() => {
      const el = view.container.querySelector("img");
      if (!el) throw new Error("waiting for good img");
      return el;
    });
    flush(() => fireEvent.load(goodImg));
    expect(frameBtn.getAttribute("aria-busy")).toBe("false");
    expect(frameBtn.disabled).toBe(false);
    expect(screen.queryByTestId("transcript-visual-error")).toBeNull();

    // Guard against obsolete image error event after replacement.
    flush(() => fireEvent.error(corruptImg));
    expect(frameBtn.disabled).toBe(false);
    expect(screen.queryByTestId("transcript-visual-error")).toBeNull();
  });

  it("preserves declared artifactIds order across unrecorded chips and full slots in VisualPresentBlock", async () => {
    vi.spyOn(URL, "createObjectURL").mockReturnValue("blob:known-1");
    vi.spyOn(URL, "revokeObjectURL").mockImplementation(() => {});
    const client = stubClient({ getSessionArtifact: vi.fn(async () => pngBlob()) });

    const messages: Message[] = [
      {
        id: "tool-known",
        role: "tool",
        origin: "tool" as const,
        authority: "none" as const,
        trust_tier: "untrusted" as const,
        content: "ok",
        ord: 1,
        created_at: "t",
        tool_result: {
          content: "ok",
          visual: { id: "art-known", mime: "image/png", source: "capture", caption: "Known" },
        },
      },
      {
        id: "asst-2",
        role: "assistant",
        origin: "model" as const,
        authority: "none" as const,
        trust_tier: "trusted" as const,
        content: "see",
        ord: 2,
        created_at: "t",
        artifact_ids: ["art-missing-meta", "art-known"],
      },
    ];

    const placement = buildCanonicalArtifactPlacement(messages);
    const view = render(() => (
      <ArtifactDedupProvider placements={() => placement}>
        <VisualPresentBlock
          artifactIds={["art-missing-meta", "art-known"]}
          sessionId="sess-order"
          client={client}
          rowKey="asst-2"
        />
      </ArtifactDedupProvider>
    ));

    await waitFor(() =>
      expect(view.container.querySelector('[data-testid="transcript-visual-artifact-enlarge"]')).not.toBeNull(),
    );
    const chip = screen.getByTestId("artifact-reference-chip");
    const full = screen.getByTestId("transcript-visual-artifact-enlarge");
    // Declared order ["art-missing-meta", "art-known"]: chip MUST precede full slot in DOM order.
    const pos = chip.compareDocumentPosition(full);
    expect(Boolean(pos & Node.DOCUMENT_POSITION_FOLLOWING)).toBe(true);
  });
});
