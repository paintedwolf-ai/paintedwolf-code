import type { LaunchBlocker } from "./home-launch-state.ts";
import { API_ERROR_RECOVERY } from "../../api/api-error-recovery.generated.ts";
import type { LycaonClient } from "../../api/client.ts";
import { isApiErrorCode, LycaonApiError } from "../../api/http.ts";
import { isApiErrorCodeHomePromptRefresh, isApiErrorCodeHomeReplacementRefresh } from "../../api/vocab-groups.generated.ts";
import type { HomeStart, PromptAttachmentPart, PromptReferencePart } from "../../api/types.ts";
import { attachmentReceiptToPending, attachmentRejectCode, fileToComposerAttachment, isSendablePendingAttachment, mediaMimeFromPath, nativeProjectionMimeFromPath, rejectMessageForCode, type ComposerPendingAttachment } from "../../chat/composer/composer-attachments.ts";
import { promptPartsFromPendingAttachments } from "../../chat/composer/prompt-parts.ts";
import { PromptReceiptMismatchError, sendPromptWithReceiptRetry } from "../../chat/send/prompt-receipt-retry.ts";
import { importExternalAttachment } from "../../platform/files/external-attachment-import.ts";
import {
  boundChat,
  firstPromptAdmitted,
  sameHost,
  type FirstPromptRequest,
  type LaunchChip,
  type LaunchRecord,
} from "./home-launch-model.ts";
import {
  applyHostState,
  clearLaunchBlocker,
  fingerprintPath,
  homeLaunches,
  launchAttachmentBlockers,
  readLaunchBytes,
  rememberHost,
  setLaunchRuntime,
  updateLaunch,
  waitForHomeSubmission,
} from "./home-launches.ts";
import { noteLaunchFailure } from "./home-launch-diagnostics.ts";
import { API_ERROR_CODE, ATTACHMENT_KIND, SESSION_STATUS } from "../../api/vocab.generated.ts";

type LaunchDriverDeps = {
  /** The connected client, or null while the engine is unreachable. */
  client: () => LycaonClient | null;
  /** Calls listener whenever the connection changes. */
  onConnectionChange: (listener: () => void) => () => void;
  /** Opens the bound chat once its first turn is admitted. */
  handoff: (launchId: string, chat: { projectId: string; sessionId: string }, followUp?: string) => void;
  sleep?: (ms: number, signal: AbortSignal) => Promise<void>;
};

const RETRY_DELAYS_MS = [1_000, 2_000, 4_000];
const POLL_START_MS = 100;
const POLL_CAP_MS = 5_000;
/** A wait this long is worth mentioning in the chat. */
const SLOW_AFTER_MS = 4_000;

type WakeReason = "action" | "connection";
type Driver = {
  controller: AbortController;
  wake: (reason: WakeReason) => void;
  done: Promise<void>;
};
const drivers = new Map<string, Driver>();
let deps: LaunchDriverDeps | undefined;
let unsubscribeConnection: (() => void) | undefined;

/** Blockers that may resolve automatically when the engine connection changes. */
const CONNECTION_WAKE_BLOCKERS = new Set<LaunchBlocker["code"]>([
  "engine_offline",
  "transport_failed",
  "host_outdated",
  "destination_changed",
]);

export function configureLaunchDriver(next: LaunchDriverDeps): void {
  deps = next;
  unsubscribeConnection?.();
  unsubscribeConnection = next.onConnectionChange(() => {
    for (const driver of drivers.values()) driver.wake("connection");
  });
}

/** Starts the launch's driver unless one is already running, returning its completion promise. */
export function driveLaunch(launchId: string): Promise<void> {
  const existing = drivers.get(launchId);
  if (existing) return existing.done;
  if (!deps) return Promise.resolve();
  const controller = new AbortController();
  let wakeWaiter: ((reason: WakeReason) => void) | undefined;
  const driver: Driver = {
    controller,
    wake: (reason) => { wakeWaiter?.(reason); },
    done: Promise.resolve(),
  };
  drivers.set(launchId, driver);
  const isCurrent = () => !controller.signal.aborted && drivers.get(launchId) === driver;
  const waitForWake = (blockerCode: LaunchBlocker["code"]) => new Promise<void>((resolve) => {
    if (controller.signal.aborted) { resolve(); return; }
    const finish = () => {
      wakeWaiter = undefined;
      controller.signal.removeEventListener("abort", finish);
      resolve();
    };
    wakeWaiter = (reason) => {
      if (reason === "connection" && !CONNECTION_WAKE_BLOCKERS.has(blockerCode)) return;
      finish();
    };
    controller.signal.addEventListener("abort", finish, { once: true });
  });
  const done = runLaunch(launchId, deps, controller.signal, isCurrent, waitForWake)
    .catch((error: unknown) => {
      if (!isCurrent() || error instanceof DriverCancelled) return;
      const message = error instanceof Error ? error.message : String(error);
      noteLaunchFailure(launchId, "driver");
      setLaunchRuntime(launchId, { blocker: { code: "unknown", message } });
    })
    .finally(() => {
      if (drivers.get(launchId) === driver) drivers.delete(launchId);
    });
  driver.done = done;
  return done;
}

/** Re-runs a launch after the person acted on its blocker. */
export function wakeLaunch(launchId: string): void {
  const driver = drivers.get(launchId);
  if (driver) driver.wake("action");
  else void driveLaunch(launchId);
}

/** Cancels the launch's transport; its saved intent decides what follows. */
export function haltLaunch(launchId: string): void {
  drivers.get(launchId)?.controller.abort();
  drivers.delete(launchId);
}

function defaultSleep(ms: number, signal: AbortSignal): Promise<void> {
  if (signal.aborted) return Promise.resolve();
  return new Promise((resolve) => {
    const onAbort = () => {
      clearTimeout(timer);
      resolve();
    };
    const timer = setTimeout(() => {
      signal.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    signal.addEventListener("abort", onAbort, { once: true });
  });
}

class Offline extends Error {}
class ClientChanged extends Error {}
class DriverCancelled extends Error {}

/** Captures the user-authored prompt inputs so mid-preparation edits invalidate stale work. */
function promptInputKey(record: LaunchRecord): string {
  return JSON.stringify({
    text: record.text,
    mode: record.mode,
    chips: record.chips,
  });
}

/** Network failures and gateway refusals that a repeat can fix. */
function transient(error: unknown): boolean {
  if (error instanceof LycaonApiError) return error.retryable === true;
  if (error instanceof PromptReceiptMismatchError) return false;
  return !(error instanceof DOMException && error.name === "AbortError");
}

async function runLaunch(
  launchId: string,
  deps: LaunchDriverDeps,
  signal: AbortSignal,
  isCurrent: () => boolean,
  waitForWake: (blockerCode: LaunchBlocker["code"]) => Promise<void>,
): Promise<void> {
  if (!isCurrent()) return;
  const submission = waitForHomeSubmission(launchId);
  if (submission) await submission;
  if (!isCurrent()) return;
  const sleep = (ms: number) => (deps.sleep ?? defaultSleep)(ms, signal);
  const record = () => homeLaunches.record(launchId);
  const block = async (blocker: LaunchBlocker) => {
    if (!isCurrent()) return;
    noteLaunchFailure(launchId, blocker.code);
    setLaunchRuntime(launchId, { blocker });
    await waitForWake(blocker.code);
    if (!isCurrent()) return;
    clearLaunchBlocker(launchId);
  };
  const connected = (): LycaonClient => {
    const client = deps.client();
    if (!client) throw new Offline();
    return client;
  };
  const assertSameClient = (boundClient: LycaonClient): void => {
    if (!isCurrent()) throw new DriverCancelled();
    if (deps.client() !== boundClient) throw new ClientChanged();
  };
  /** One request bound to a validated client; a connection swap re-runs host binding. */
  const requestFor = (boundClient: LycaonClient) => async <T>(call: (client: LycaonClient) => Promise<T>): Promise<T> => {
    for (let attempt = 0; ; attempt++) {
      assertSameClient(boundClient);
      try {
        const result = await call(boundClient);
        assertSameClient(boundClient);
        return result;
      } catch (error) {
        if (!isCurrent()) throw new DriverCancelled();
        if (error instanceof ClientChanged) throw error;
        assertSameClient(boundClient);
        if (!transient(error)) throw error;
        const delay = RETRY_DELAYS_MS[attempt];
        if (delay === undefined) {
          await block({ code: "transport_failed", message: error instanceof Error ? error.message : String(error) });
          assertSameClient(boundClient);
          attempt = -1;
          continue;
        }
        await sleep(delay);
        if (!isCurrent()) throw new DriverCancelled();
      }
    }
  };
  /** Polls until the host view changes or stops waiting, at most one read at a time. */
  const follow = async (
    request: <T>(call: (client: LycaonClient) => Promise<T>) => Promise<T>,
    until: (state: HomeStart) => boolean,
  ) => {
    const started = Date.now();
    let delay = POLL_START_MS;
    for (;;) {
      const state = await request((client) => client.getHomeStart(launchId));
      if (!isCurrent()) return;
      applyHostState(launchId, state);
      if (until(state)) {
        setLaunchRuntime(launchId, { slow: false });
        return;
      }
      setLaunchRuntime(launchId, { slow: Date.now() - started >= SLOW_AFTER_MS });
      await sleep(delay);
      if (!isCurrent()) return;
      delay = Math.min(delay * 2, POLL_CAP_MS);
    }
  };

  while (isCurrent()) {
    const current = record();
    if (!current || current.intent === "discard") return;
    try {
      const client = connected();
      const isSameClient = () => isCurrent() && deps.client() === client;
      if (!(await bindHost(launchId, client, isCurrent, isSameClient, block))) continue;
      if (!isCurrent()) return;
      const request = requestFor(client);
      if (current.intent === "stop") {
        const stopped = await request((c) => c.stopHomeStart(launchId));
        if (!isCurrent()) return;
        applyHostState(launchId, stopped);
        const after = record();
        if (after && firstPromptAdmitted(after)) {
          if (!isCurrent()) return;
          return handoff(after, deps);
        }
        await block({ code: "stopped" });
        continue;
      }
      const hostState = record()?.hostState;
      if (!hostState) {
        setLaunchRuntime(launchId, { step: "creating" });
        const reserved = await request((c) => c.reserveHomeStart(launchId, { choices: { mode: current.mode } }));
        if (!isCurrent()) return;
        applyHostState(launchId, reserved);
      }
      const reserved = record()?.hostState;
      if (!reserved || !isCurrent()) continue;
      if (reserved.phase === "stopped") { await block({ code: "stopped" }); continue; }
      if (reserved.phase === "retired") { await block({ code: "retired" }); continue; }
      if (reserved.phase === "failed") {
        await block({ code: "host_failed", failure: reserved.failure?.code ?? "unknown", resumable: reserved.failure?.resumable ?? false });
        if (isCurrent() && reserved.failure?.resumable) updateLaunch(launchId, (r) => ({ ...r, hostState: undefined }));
        continue;
      }
      if (reserved.phase !== "session_bound") {
        setLaunchRuntime(launchId, { step: "creating" });
        await follow(request, (state) => state.phase !== "reserved" && state.phase !== "project_created");
        continue;
      }
      if (reserved.session_status === SESSION_STATUS.PREPARING) {
        setLaunchRuntime(launchId, { step: "preparing" });
        await follow(request, (state) => state.session_status !== SESSION_STATUS.PREPARING || state.phase !== "session_bound");
        continue;
      }
      const bound = record();
      if (!bound || !isCurrent()) return;
      if (firstPromptAdmitted(bound)) return handoff(bound, deps);
      const chat = boundChat(bound);
      if (!chat || reserved.session_status === SESSION_STATUS.ERROR) { await block({ code: "chat_failed" }); continue; }
      if (bound.proposedText !== undefined && bound.sendAttempted) {
        await replaceFirstPrompt(launchId, request, isCurrent);
        continue;
      }
      if (launchAttachmentBlockers(bound).length > 0) {
        await block({ code: "attachments", chips: launchAttachmentBlockers(bound) });
        continue;
      }
      if (!bound.firstPrompt) {
        setLaunchRuntime(launchId, { step: "attaching" });
        const inputKey = promptInputKey(bound);
        let prepared: Prepared;
        try {
          prepared = await prepareFirstPrompt(bound, chat, client, isCurrent, isSameClient);
        } catch (error) {
          if (!isCurrent() || error instanceof DriverCancelled) return;
          if (error instanceof ClientChanged) throw error;
          const latest = record();
          if (!latest || latest.intent !== "send" || promptInputKey(latest) !== inputKey) continue;
          throw error;
        }
        assertSameClient(client);
        const latest = record();
        if (!latest || latest.intent !== "send" || promptInputKey(latest) !== inputKey) continue;
        if (prepared.blocked) {
          if (Object.keys(prepared.changed).length > 0) {
            updateLaunch(launchId, (r) => ({
              ...r,
              chips: r.chips.map((chip) => prepared.changed[chip.itemId] ?? chip),
            }));
          }
          if (prepared.blocker) await block(prepared.blocker);
          continue;
        }
        updateLaunch(launchId, (r) => ({ ...r, firstPrompt: prepared.request }));
        continue;
      }
      setLaunchRuntime(launchId, { step: "sending" });
      if (bound.sendAttempted) {
        const known = await request((c) => c.getHomeStart(launchId));
        if (!isCurrent()) return;
        applyHostState(launchId, known);
        const latest = record();
        if (latest && firstPromptAdmitted(latest)) return handoff(latest, deps);
      }
      const ready = record();
      if (!isCurrent() || !ready || ready.intent !== "send" || !ready.firstPrompt) continue;
      updateLaunch(launchId, (r) => ({ ...r, sendAttempted: true }));
      const prompt = ready.firstPrompt;
      try {
        await request((c) => sendPromptWithReceiptRetry(
          () => c.sendPrompt(chat.sessionId, {
            operation_id: ready.promptOperationId,
            mode: ready.mode,
            text: prompt.text,
            ...(prompt.attachments.length ? { attachments: prompt.attachments as PromptAttachmentPart[] } : {}),
            ...(prompt.references.length ? { references: prompt.references as PromptReferencePart[] } : {}),
          }),
          ready.promptOperationId,
          () => isCurrent() && deps.client() === c,
        ));
      } catch (error) {
        if (!isCurrent() || error instanceof DriverCancelled) return;
        if (isApiErrorCode(error, ["session_preparing"])) { await sleep(POLL_START_MS); continue; }
        if (error instanceof LycaonApiError && isApiErrorCodeHomePromptRefresh(error.code)) {
          const refreshed = await request((c) => c.getHomeStart(launchId));
          if (!isCurrent()) return;
          applyHostState(launchId, refreshed);
          continue;
        }
        throw error;
      }
      if (!isCurrent()) return;
      setLaunchRuntime(launchId, { step: "sent" });
      await follow(request, (state) => state.first_prompt.admitted || state.phase !== "session_bound");
    } catch (error) {
      if (!isCurrent() || error instanceof DriverCancelled) return;
      if (error instanceof ClientChanged) continue;
      if (error instanceof Offline) {
        await block({ code: "engine_offline" });
        continue;
      }
      if (error instanceof LycaonApiError) {
        if (API_ERROR_RECOVERY[error.code] === "provider_setup") {
          await block({ code: "provider", message: error.message });
          continue;
        }
        await block({ code: "send_refused", message: error.message });
        continue;
      }
      throw error;
    }
  }
}

/**
 * Binds the launch to the host it reaches first. A launch never replays into
 * another store or person; one composed for a different host waits for the
 * person to send it here.
 */
async function bindHost(
  launchId: string,
  client: LycaonClient,
  isCurrent: () => boolean,
  isSameClient: () => boolean,
  block: (blocker: LaunchBlocker) => Promise<void>,
): Promise<boolean> {
  if (!isCurrent()) return false;
  let capabilities;
  try {
    capabilities = await client.getHomeStartCapabilities();
  } catch (error) {
    if (!isCurrent()) return false;
    if (!isSameClient()) throw new ClientChanged();
    if (isApiErrorCode(error, ["not_found"])) {
      await block({ code: "host_outdated" });
      return false;
    }
    throw error;
  }
  if (!isCurrent()) return false;
  if (!isSameClient()) throw new ClientChanged();
  const host = { storeId: capabilities.store_id, personId: capabilities.person_id };
  rememberHost(host);
  const record = homeLaunches.record(launchId);
  if (!record) return false;
  if (record.host) {
    if (sameHost(record.host, host)) return true;
    await block({ code: "destination_changed" });
    return false;
  }
  if (record.expectedHost && !sameHost(record.expectedHost, host) && !record.destinationAccepted) {
    await block({ code: "destination_changed" });
    return false;
  }
  updateLaunch(launchId, (r) => ({ ...r, host }));
  return true;
}

async function replaceFirstPrompt(
  launchId: string,
  request: <T>(call: (client: LycaonClient) => Promise<T>) => Promise<T>,
  isCurrent: () => boolean,
): Promise<void> {
  const record = homeLaunches.record(launchId);
  if (!isCurrent() || !record?.hostState || record.proposedText === undefined) return;
  const replacement = crypto.randomUUID();
  try {
    const replaced = await request((c) => c.reissueHomeStartFirstPrompt(launchId, {
      expected_revision: record.hostState!.revision,
      operation_id: record.promptOperationId,
      replacement_operation_id: replacement,
    }));
    if (!isCurrent()) return;
    updateLaunch(launchId, (r) => ({
      ...r,
      hostState: replaced,
      promptOperationId: replaced.first_prompt.operation_id,
      text: r.proposedText ?? r.text,
      proposedText: undefined,
      firstPrompt: undefined,
      sendAttempted: false,
    }));
  } catch (error) {
    if (!isCurrent() || error instanceof DriverCancelled) return;
    if (error instanceof LycaonApiError && isApiErrorCodeHomeReplacementRefresh(error.code)) {
      const refreshed = await request((c) => c.getHomeStart(launchId));
      if (!isCurrent()) return;
      applyHostState(launchId, refreshed);
      return;
    }
    throw error;
  }
}

function handoff(record: LaunchRecord, deps: LaunchDriverDeps): void {
  const chat = boundChat(record);
  if (!chat) return;
  deps.handoff(record.launchId, chat, record.proposedText);
}

type Prepared =
  | { blocked: false; request: FirstPromptRequest }
  | { blocked: true; changed: Partial<Record<string, LaunchChip>>; blocker?: LaunchBlocker };

/**
 * Uploads the launch's attachments and captures the exact first prompt. A chip
 * whose bytes are gone or whose source changed blocks the send until the
 * person chooses again; unaffected chips and text are kept.
 */
async function prepareFirstPrompt(
  record: LaunchRecord,
  chat: { projectId: string; sessionId: string },
  client: LycaonClient,
  isCurrent: () => boolean,
  isSameClient: () => boolean,
): Promise<Prepared> {
  const staged: ComposerPendingAttachment[] = [];
  const changed: Partial<Record<string, LaunchChip>> = {};
  for (const chip of record.chips) {
    if (!isCurrent()) throw new DriverCancelled();
    if (!isSameClient()) throw new ClientChanged();
    if (chip.kind === "reject") continue;
    if (chip.kind === "bytes") {
      const bytes = await readLaunchBytes(chip.itemId);
      if (!isCurrent()) throw new DriverCancelled();
      if (!isSameClient()) throw new ClientChanged();
      if (!bytes) { changed[chip.itemId] = { ...chip, snapshot: "missing" }; continue; }
      const file = new File([bytes], chip.name, { type: chip.mime });
      const pending = await fileToComposerAttachment(file, chat.projectId, client);
      if (!isCurrent()) throw new DriverCancelled();
      if (!isSameClient()) throw new ClientChanged();
      if (!isSendablePendingAttachment(pending)) {
        if (pending.kind === "reject" && pending.rejectCode === API_ERROR_CODE.ATTACHMENT_UNAVAILABLE) {
          return {
            blocked: true,
            changed,
            blocker: {
              code: "transport_failed",
              message: pending.rejectMessage ?? "Connection lost while uploading attachment.",
            },
          };
        }
        changed[chip.itemId] = {
          kind: "reject",
          itemId: chip.itemId,
          name: chip.name,
          reason: pending.kind === "reject" && pending.rejectMessage
            ? pending.rejectMessage
            : "This file could not be attached.",
        };
      }
      staged.push(pending);
      continue;
    }
    if (chip.fingerprint) {
      const now = await fingerprintPath(chip.absolutePath);
      if (!isCurrent()) throw new DriverCancelled();
      if (!isSameClient()) throw new ClientChanged();
      if (!now) { changed[chip.itemId] = { ...chip, snapshot: "missing" }; continue; }
      if (now.size !== chip.fingerprint.size || now.modifiedMs !== chip.fingerprint.modifiedMs) {
        changed[chip.itemId] = { ...chip, snapshot: "changed" };
        continue;
      }
    }
    const reference: ComposerPendingAttachment = {
      id: chip.itemId, kind: "external-file", projectId: chat.projectId,
      path: chip.absolutePath, name: chip.name, mediaType: mediaMimeFromPath(chip.absolutePath),
    };
    if (!nativeProjectionMimeFromPath(chip.absolutePath)) { staged.push(reference); continue; }
    try {
      const receipt = await importExternalAttachment(chat.projectId, chip.absolutePath);
      if (!isCurrent()) throw new DriverCancelled();
      if (!isSameClient()) throw new ClientChanged();
      reference.mediaType = receipt.mime;
      const payload = attachmentReceiptToPending(receipt, { importedCopy: true });
      staged.push(...(receipt.kind === ATTACHMENT_KIND.DOCUMENT || receipt.kind === ATTACHMENT_KIND.VIDEO ? [payload, reference] : [reference]));
    } catch (error) {
      if (!isCurrent()) throw new DriverCancelled();
      if (error instanceof ClientChanged || !isSameClient()) throw new ClientChanged();
      const code = attachmentRejectCode(error);
      changed[chip.itemId] = { ...chip, snapshot: code === "attachment_unavailable" ? "missing" : "changed" };
      noteLaunchFailure(record.launchId, rejectMessageForCode(code) ? code : "attachment_import");
    }
  }
  if (!isCurrent()) throw new DriverCancelled();
  if (!isSameClient()) throw new ClientChanged();
  const refusals = staged.filter((attachment) => !isSendablePendingAttachment(attachment));
  if (Object.keys(changed).length > 0 || refusals.length > 0) {
    return {
      blocked: true,
      changed,
      ...(refusals.length > 0
        ? { blocker: { code: "send_refused", message: refusals.map((attachment) => attachment.name).join(", ") } }
        : {}),
    };
  }
  const parts = promptPartsFromPendingAttachments(staged);
  return {
    blocked: false,
    request: {
      text: record.text,
      attachmentLabels: staged.map((attachment) => attachment.name),
      attachments: (parts.attachments ?? []) as FirstPromptRequest["attachments"],
      references: (parts.references ?? []) as FirstPromptRequest["references"],
    },
  };
}
