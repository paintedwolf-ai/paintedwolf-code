import { describe, expect, it } from "vitest";
import { readSSE, type ParsedSSEMessage } from "./events-sse.ts";

const EVENTS: ParsedSSEMessage[] = [
  { comment: "connected", data: undefined },
  { comment: undefined, data: '{"token":"Grüße, 世界 🌍"}' },
  { comment: undefined, data: "first line\n\n  indented third line" },
  { comment: "ping", data: "with a comment" },
  { comment: undefined, data: '{"done":true}' },
];

function encode(events: readonly ParsedSSEMessage[], lineEnd: string, closed: boolean): Uint8Array {
  const blocks = events.map(({ comment, data }) => [
    ...(comment === undefined ? [] : [`: ${comment}`]),
    ...(data === undefined ? [] : data.split("\n").map((line) => `data: ${line}`)),
  ].join(lineEnd));
  return new TextEncoder().encode(blocks.join(lineEnd + lineEnd) + (closed ? lineEnd + lineEnd : ""));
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
  const forms = [["LF", "\n"], ["CRLF", "\r\n"], ["CR", "\r"]].flatMap(([name, lineEnd]) =>
    [true, false].map((closed) => ({ name, lineEnd: lineEnd!, closed })));

  it.each(forms)("gives the same events wherever the reads are cut: $name, last event closed: $closed", async ({ lineEnd, closed }) => {
    const bytes = encode(EVENTS, lineEnd, closed);
    expect(await decode([...bytes].map((byte) => Uint8Array.of(byte)))).toEqual(EVENTS);
    for (let cut = 0; cut <= bytes.length; cut++) {
      expect(await decode([bytes.slice(0, cut), bytes.slice(cut)]), `cut at ${cut}`).toEqual(EVENTS);
    }
  });
});
