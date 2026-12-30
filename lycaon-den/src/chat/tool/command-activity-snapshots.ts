import { createEffect, createMemo, createSignal } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type { CommandProgramReceipt } from "../../api/types.ts";
import { isCommandProgramStateActive } from "../../api/vocab-groups.generated.ts";
import type { ActivitySpanEntry } from "../transcript/projection/transcript-item-model.ts";
import type { ToolPartView } from "./tool-part-model.ts";
import { liveCommandProgram } from "./command-activity-live.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { ByteCache, retainedValueBytes } from "../../utils/byte-cache.ts";

const COMMAND_ACTIVITY_SUMMARY_CACHE_MAX_ENTRIES = 32;
const COMMAND_ACTIVITY_SUMMARY_CACHE_MAX_BYTES = 512 * 1024;

type ClientSnapshotCache = {
  inFlight: Map<string, Promise<CommandProgramReceipt>>;
  settled: ByteCache<string, CommandProgramReceipt>;
};

type SnapshotBatch = {
  session: string;
  client: LycaonClient;
  results: Map<string, CommandProgramReceipt>;
  failedKeys: Set<string>;
};

const clientCaches = new WeakMap<LycaonClient, ClientSnapshotCache>();

function cacheForClient(client: LycaonClient): ClientSnapshotCache {
  let cache = clientCaches.get(client);
  if (!cache) {
    cache = {
      inFlight: new Map(),
      settled: new ByteCache(
        COMMAND_ACTIVITY_SUMMARY_CACHE_MAX_BYTES,
        COMMAND_ACTIVITY_SUMMARY_CACHE_MAX_ENTRIES,
      ),
    };
    clientCaches.set(client, cache);
  }
  return cache;
}

function summaryCacheKey(sessionId: string, programId: string, revision: number | undefined): string {
  return `${sessionId}\0${programId}\0${revision ?? "none"}`;
}

function fetchSharedSummary(
  client: LycaonClient,
  session: string,
  program: CommandProgramReceipt,
): Promise<CommandProgramReceipt> {
  const cache = cacheForClient(client);
  const key = summaryCacheKey(session, program.id, program.activity_revision);
  const warm = cache.settled.get(key);
  if (warm) return Promise.resolve(warm);
  const pending = cache.inFlight.get(key);
  if (pending) return pending;

  const request = client
    .getCommandProgramReceipt(session, program.id, { limit: 1 })
    .then((page) => {
      const receipt: CommandProgramReceipt = { ...page.program, activities: page.activities };
      const requestedRev = program.activity_revision;
      const returnedRev = receipt.activity_revision;
      const staleForRequest =
        requestedRev !== undefined && (returnedRev ?? 0) < requestedRev;
      if (!commandProgramActive(receipt) && !staleForRequest) {
        const bytes = retainedValueBytes(receipt) + key.length * 2;
        cache.settled.set(key, receipt, bytes);
        if (returnedRev !== undefined && returnedRev !== requestedRev) {
          const revKey = summaryCacheKey(session, program.id, returnedRev);
          cache.settled.set(revKey, receipt, retainedValueBytes(receipt) + revKey.length * 2);
        }
      }
      cache.inFlight.delete(key);
      return receipt;
    })
    .catch((err) => {
      cache.inFlight.delete(key);
      throw err;
    });

  cache.inFlight.set(key, request);
  return request;
}

export function commandProgramActive(program: CommandProgramReceipt): boolean {
  return isCommandProgramStateActive(program.state);
}

/** The newer of the persisted program and an observed one; ties go to the observation. */
export function preferredCommandProgram(canonical: CommandProgramReceipt | null | undefined, observed: CommandProgramReceipt | undefined): CommandProgramReceipt | undefined {
  if (!observed) return canonical ?? undefined;
  if (!canonical) return observed;
  return (observed.activity_revision ?? 0) >= (canonical.activity_revision ?? 0) ? observed : canonical;
}

// Progress lacks the result links. It bridges an active call, then only a
// later revision can supersede a settled result or prevent its receipt read.
function currentProgress(session: string | undefined, part: ToolPartView, receipt?: CommandProgramReceipt) {
  const live = liveCommandProgram(session, part.toolCallId);
  const saved = preferredCommandProgram(part.commandProgram, receipt);
  if (!live || !saved) return live;
  if (saved.id !== live.id) return undefined;
  const delta = (live.activity_revision ?? 0) - (saved.activity_revision ?? 0);
  return delta > 0 || (delta === 0 && commandProgramActive(saved)) ? live : undefined;
}

async function loadSnapshotBatch(
  session: string,
  client: LycaonClient,
  programs: readonly CommandProgramReceipt[],
): Promise<SnapshotBatch> {
  const results = new Map<string, CommandProgramReceipt>();
  const failedKeys = new Set<string>();
  for (let offset = 0; offset < programs.length; offset += 2) {
    await Promise.allSettled(programs.slice(offset, offset + 2).map(async program => {
      try {
        const receipt = await fetchSharedSummary(client, session, program);
        results.set(program.id, receipt);
      } catch {
        failedKeys.add(summaryCacheKey(session, program.id, program.activity_revision));
      }
    }));
  }
  return { session, client, results, failedKeys };
}

/**
 * Retained transcripts resolve their activity projection before mounting its rows.
 * A persisted program needs the host's receipt unless a live event already
 * supersedes it, a settled snapshot is cached, or it settled with its steps recorded.
 */
export function useCommandActivitySnapshots(entries: () => readonly ActivitySpanEntry[], sessionId: () => string | undefined) {
  const requests = createMemo(() => {
    const session = sessionId();
    const client = getLycaonClient();
    if (!session || !client) return undefined;
    const cache = clientCaches.get(client);
    const byId = new Map<string, CommandProgramReceipt>();
    for (const entry of entries()) {
      if (entry.kind !== "tool") continue;
      const program = entry.part.commandProgram;
      if (!program || currentProgress(session, entry.part)) continue;
      if (!commandProgramActive(program) && program.activities?.some(fact => fact.steps !== undefined)) continue;
      if (cache?.settled.get(summaryCacheKey(session, program.id, program.activity_revision))) continue;
      const previous = byId.get(program.id);
      byId.set(program.id, previous ? preferredCommandProgram(previous, program) ?? program : program);
    }
    const programs = [...byId.values()];
    if (!programs.length) return undefined;
    const key = programs.map(program => `${program.id}@${program.activity_revision ?? 0}:${program.state}`).join("|");
    return { session, client, programs, key };
  }, { equals: (a, b) => a?.session === b?.session && a?.client === b?.client && a?.key === b?.key });
  const [settled, setSettled] = createSignal<SnapshotBatch>();
  createEffect(requests, request => {
    if (!request) return;
    let current = true;
    void loadSnapshotBatch(request.session, request.client, request.programs).then(
      batch => { if (current) setSettled(batch); },
    );
    // Shared reads may finish for another consumer. Only this consumer's publication stops.
    return () => { current = false; };
  });
  return (part: ToolPartView): CommandProgramReceipt | undefined => {
    const session = sessionId();
    const program = part.commandProgram;
    if (!program) return currentProgress(session, part);
    const client = getLycaonClient();
    const warm = session && client
      ? cacheForClient(client).settled.get(summaryCacheKey(session, program.id, program.activity_revision))
      : undefined;
    const latest = settled();
    const sameBatch = latest !== undefined && latest.session === session && latest.client === client;
    const fetched = sameBatch ? latest.results.get(program.id) : undefined;
    const retained = preferredCommandProgram(fetched, warm);
    const live = currentProgress(session, part, retained);
    if (live) return live;
    if (retained) {
      if (program.activity_revision !== undefined && (retained.activity_revision ?? 0) < program.activity_revision) {
        return { ...program, activities: program.activities };
      }
      return retained;
    }
    if (
      session &&
      sameBatch &&
      latest.failedKeys.has(summaryCacheKey(session, program.id, program.activity_revision))
    ) {
      return { ...program, activities: undefined };
    }
    const request = requests();
    if (!request?.programs.some(value => value.id === program.id)) return undefined;
    // An unsettled program keeps its recorded rows until the receipt arrives.
    return commandProgramActive(program) ? program : { ...program, activities: [] };
  };
}
