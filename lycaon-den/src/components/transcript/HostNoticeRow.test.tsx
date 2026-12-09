import { render, screen } from "@solidjs/testing-library";
import { For } from "solid-js";
import { describe, expect, it } from "vitest";
import type { Message } from "../../api/types.ts";
import { transcriptRowContentRevision } from "../../chat/transcript/layout/transcript-row-revision.ts";
import { createTranscriptDisplayProjector } from "../../chat/transcript/projection/transcript-display-projection.ts";
import { TranscriptItemRow } from "./TranscriptItemRow.tsx";

const notice = (content: string): Message => ({
  id: "notice-1",
  role: "system",
  origin: "host",
  authority: "system",
  trust_tier: "trusted",
  kind: "closeout_blocked",
  host_signal_id: "CLOSEOUT_CODE",
  visibility: "transcript",
  content,
  created_at: "2026-01-01T00:00:00Z",
});

describe("host notice row", () => {
  it("draws the row's catalog message as a note carrying its code", () => {
    const messages = [notice("Catalog message")];
    const items = createTranscriptDisplayProjector()(messages, undefined)[0]!;
    render(() => (
      <For each={items}>
        {(entry) => (
          <TranscriptItemRow
            item={() => entry}
            taskMatches={() => new Map()}
            workers={[]}
            messages={messages}
            messageById={() => new Map(messages.map((m) => [m.id, m]))}
            reviewTurns={() => new Map()}
            layout="chat"
            visibleTurnActive={false}
            sessionId="sess-1"
          />
        )}
      </For>
    ));
    const note = screen.getByRole("note");
    expect(note.textContent).toBe("Catalog message");
    expect(note.dataset.code).toBe("CLOSEOUT_CODE");
    expect(screen.queryByTestId("transcript-fallback")).toBeNull();
  });

  it("revises the row when its message changes", () => {
    const [before, after] = ["first", "second"].map((text) =>
      createTranscriptDisplayProjector()([notice(text)], undefined)[0]!.find((item) => item.kind === "host_notice")!,
    );
    expect(transcriptRowContentRevision(before!)).not.toBe(transcriptRowContentRevision(after!));
  });
});
