import { describe, expect, it } from "vitest";
import { readSSE, type ParsedSSEMessage } from "./events-sse.ts";

/** One event as its lines on the wire, and what a reader makes of it. */
const EVENTS: { lines: string[]; message?: ParsedSSEMessage }[] = [
  { lines: [": connected"], message: { comment: "connected", data: undefined } },
  { lines: ['data: {"token":"Grüße, 世界 🌍"}'], message: { comment: undefined, data: '{"token":"Grüße, 世界 🌍"}' } },
  { lines: ["data:no space"], message: { comment: undefined, data: "no space" } },
  { lines: ["data: first", "data", "data:   indented"], message: { comment: undefined, data: "first\n\n  indented" } },
  { lines: ["id: 7", "event: update", "data: with other fields", "retry: 10"], message: { comment: undefined, data: "with other fields" } },
  { lines: ["id: only"] },
  { lines: [": ping", "data: with a comment"], message: { comment: "ping", data: "with a comment" } },
  { lines: ['data: {"done":true}'], message: { comment: undefined, data: '{"done":true}' } },
];
const EXPECTED = EVENTS.flatMap(({ message }) => message ? [message] : []);

const LINE_ENDS = { LF: ["\n"], CRLF: ["\r\n"], CR: ["\r"], mixed: ["\r\n", "\n", "\r"] } as const;
const LAST_EVENT = ["closed", "without its blank line", "without its line end"] as const;

function encode(lineEnds: readonly string[], last: (typeof LAST_EVENT)[number]): Uint8Array {
  const lines = EVENTS.flatMap(({ lines: own }) => [...own, ""]);
  if (last !== "closed") lines.pop();
  // A CR followed by LF is one line end, so a mixed stream never puts them side by side.
  let text = "\uFEFF";
  for (const [index, line] of lines.entries()) {
    const wanted = lineEnds[index % lineEnds.length]!;
    const end = line === "" && wanted === "\n" && text.endsWith("\r") ? "\r\n" : wanted;
    text += line + (last === "without its line end" && index === lines.length - 1 ? "" : end);
  }
  return new TextEncoder().encode(text);
}

async function decode(reads: readonly Uint8Array[]): Promise<ParsedSSEMessage[]> {
  const body = new ReadableStream<Uint8Array>({
    start(controller) {
      for (const bytes of reads) controller.enqueue(bytes);
      controller.close();
    },
  });
  const messages: ParsedSSEMessage[] = [];
  for await (const message of readSSE(body)) messages.push(message);
  return messages;
}

describe("readSSE", () => {
  const forms = Object.entries(LINE_ENDS).flatMap(([name, lineEnds]) =>
    LAST_EVENT.map((last) => ({ name, lineEnds, last })));

  it.each(forms)("gives the same events wherever the reads are cut: $name, last event $last", async ({ lineEnds, last }) => {
    const bytes = encode(lineEnds, last);
    expect(await decode([...bytes].map((byte) => Uint8Array.of(byte)))).toEqual(EXPECTED);
    for (let cut = 0; cut <= bytes.length; cut++) {
      expect(await decode([bytes.slice(0, cut), bytes.slice(cut)]), `cut at ${cut}`).toEqual(EXPECTED);
    }
  });
});
