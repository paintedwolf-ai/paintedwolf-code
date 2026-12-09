import { readFileSync } from "node:fs";

import type { EventEnvelope, Message } from "../api/types.ts";

/** One request the host's conformance sweep sent and the answer it got. */
export interface CorpusExchange {
  operation: string;
  method: string;
  path: string;
  params?: Record<string, string>;
  status: number;
  body?: unknown;
}

/** What the host's conformance sweep observed it answer and publish. */
export interface HostCorpus {
  exchanges: CorpusExchange[];
  events: EventEnvelope[];
}

/** The corpus `TestAPIConformance` records; tests replay it into Den. */
export function readHostCorpus(): HostCorpus {
  return JSON.parse(readFileSync(new URL("../api/testdata/host-corpus.json", import.meta.url), "utf8")) as HostCorpus;
}

/** Every message row the host answered in a transcript or published in a message event. */
export function readHostCorpusMessages(): Message[] {
  const corpus = readHostCorpus();
  const rows: Message[] = [];
  for (const exchange of corpus.exchanges) {
    const transcript = (exchange.body as { transcript?: { messages?: Message[] } } | undefined)?.transcript;
    rows.push(...(transcript?.messages ?? []));
  }
  for (const envelope of corpus.events) {
    if (envelope.topic === "message") rows.push(envelope.data.message);
  }
  return rows;
}
