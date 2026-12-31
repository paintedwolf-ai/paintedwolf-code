/** One explicit destination boundary for Add-to-chat actions and chat drops. */

import { TAURI_PLATFORM } from "../../../shared/shell-vocabulary.generated.ts";
import { createSignal } from "solid-js";
import {
  byteAttachmentIntakeReject,
  fileToComposerAttachment,
  mediaMimeFromPath,
  nativeProjectionMimeFromPath,
  composerAttachmentCapabilities,
  attachmentReceiptToPending,
  attachmentRejectCode,
  isProjectedAttachmentKind,
  rejectMessageForCode,
  textToComposerAttachment,
  type ComposerPendingArtifact,
  type ComposerPendingAttachment,
  type ComposerPendingPathFile,
  type ComposerPendingPathFolder,
  type ComposerPendingExternalFile,
  type ComposerPendingExternalFolder,
  revokeComposerAttachment,
  type ComposerPendingSearchHit,
} from "./composer-attachments.ts";
import { pendingAttachmentsForSession } from "./composer-attachment-store.ts";
import { publishNotice } from "../../notices/notice-store.ts";
import { projectScope } from "../../notices/notice-scope.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { chooseChatDestination } from "./chat-destination.ts";
import { stageComposerMutation } from "./composer-document-store.ts";
import type { ComposerBlockReason } from "./composer-rules.ts";
import { normalizeLineRange, samePathFileRange } from "./path-file-ref.ts";
import {
  formatSelectedTextAttachmentBody,
  resolveSelectionProvenance,
  selectionAttachmentFilename,
  type SelectionProvenance,
} from "./selection-provenance.ts";
import type { ChatDestination } from "./shared-composer-document.ts";
import { classifyDroppedItem, type DropClassification, type DropEvent, type DroppedItem } from "../../platform/files/file-drop.ts";
import { basenameOfPath, relativeUnderRoot } from "../../api/project-path.ts";
import { pathKind } from "../../platform/files/path-kind.ts";
import { importPathKind, readPathBytes } from "../../platform/files/read-path-bytes.ts";
import { importExternalAttachment } from "../../platform/files/external-attachment-import.ts";
import {
  isAbsolutePath,
  normalizePathForJail,
  pathIsUnderProjectRoots,
} from "../../platform/files/reveal-in-file-manager.ts";
import { tauriPlatform } from "../../platform/runtime.ts";
import {
  longestMatchingRoot,
  resolveProjectFile,
  type ResolveProjectRoot,
} from "../../api/project-path.ts";

export type ChatAttachmentRef =
  | Omit<ComposerPendingPathFile, "id">
  | Omit<ComposerPendingPathFolder, "id">
  | Omit<ComposerPendingExternalFile, "id">
  | Omit<ComposerPendingExternalFolder, "id">
  | Omit<ComposerPendingArtifact, "id">
  | Omit<ComposerPendingSearchHit, "id">;

export type ComposerAttachmentSink = {
  sessionId: () => string;
  blockReason: () => ComposerBlockReason;
  projectId: () => string;
  projectRoots: () => readonly ResolveProjectRoot[];
  reveal: () => void;
};

export type AddToChatOptions = {
  /** Chat-scoped actions and drops provide this exact machine-state target. */
  destination?: ChatDestination;
  /** Compound editor actions apply this to the same destination when empty. */
  draftPrefill?: string;
  /** Project roots used to resolve whole-file paths outside the active chat sink. */
  roots?: readonly ResolveProjectRoot[];
  /** Pre-resolved absolute path supplied by a native drop. */
  absolutePath?: string;
  /** Pre-extracted project root paths supplied by a native drop. */
  rootPaths?: readonly string[];
};

export type AddToChatResult =
  | { ok: true; destination: ChatDestination }
  | { ok: false; reason: string; canceled?: true };

let attachmentSink: ComposerAttachmentSink | null = null;
const [attachFocusPulse, setAttachFocusPulse] = createSignal(0);

export function composerAttachFocusPulse(): number {
  return attachFocusPulse();
}

export function registerComposerAttachmentSink(
  sink: ComposerAttachmentSink,
): () => void {
  attachmentSink = sink;
  return () => {
    if (attachmentSink === sink) attachmentSink = null;
  };
}

function refuseForBlock(block: ComposerBlockReason): string | null {
  switch (block) {
    case "offline":
      return "Connect to the backend to attach files.";
    case "no_provider":
      return "Add a model provider before attaching.";
    case "no_session":
      return "Open or choose a chat to attach files.";
    // Soft send holds — stage chips into the draft; Send waits separately.
    case "session_preparing":
    case "workflow_paused":
    case null:
      return null;
  }
}

export function composerAttachBlockMessage(block: ComposerBlockReason): string {
  return refuseForBlock(block) ?? "Composer is unavailable.";
}

function sinkDestination(): ChatDestination | undefined {
  const projectId = attachmentSink?.projectId().trim() ?? "";
  const sessionId = attachmentSink?.sessionId().trim() ?? "";
  return projectId && sessionId ? { projectId, sessionId } : undefined;
}

async function resolveDestination(
  requiredProjectId: string | undefined,
  explicit: ChatDestination | undefined,
): Promise<ChatDestination | null> {
  if (explicit) return explicit;
  const candidate = sinkDestination();
  const suggested =
    candidate && (!requiredProjectId || candidate.projectId === requiredProjectId)
      ? candidate
      : undefined;
  return chooseChatDestination({ projectId: requiredProjectId, suggested });
}

function revealDestination(destination: ChatDestination): void {
  const local = sinkDestination();
  if (
    local?.projectId !== destination.projectId ||
    local.sessionId !== destination.sessionId
  ) {
    return;
  }
  attachmentSink?.reveal();
  setAttachFocusPulse((pulse) => pulse + 1);
}

function localRefusal(destination: ChatDestination): string | null {
  const local = sinkDestination();
  if (
    local?.projectId !== destination.projectId ||
    local.sessionId !== destination.sessionId
  ) {
    return null;
  }
  return refuseForBlock(attachmentSink?.blockReason() ?? null);
}

export async function addToChat(
  ref: ChatAttachmentRef,
  options: AddToChatOptions = {},
): Promise<AddToChatResult> {
  const destination = await resolveDestination(
    ref.projectId.trim(),
    options.destination,
  );
  if (!destination) return { ok: false, reason: "No chat chosen.", canceled: true };
  const refusal = localRefusal(destination);
  if (refusal) return { ok: false, reason: refusal };

  if (ref.kind === "path-file") {
    const range = normalizeLineRange(ref.startLine, ref.endLine);
    if (!range) {
      return stageProjectFile(ref, destination, options, "fail");
    }
  }

  let pending: ComposerPendingAttachment;
  if (ref.kind === "path-file" || ref.kind === "external-file") {
    const range = normalizeLineRange(ref.startLine, ref.endLine);
    const normalized = {
      ...ref,
      startLine: range?.startLine,
      endLine: range?.endLine,
    };
    if (
      pendingAttachmentsForSession(destination.sessionId).some(
        (attachment) =>
          attachment.kind === ref.kind &&
          (attachment.kind === "path-file" || attachment.kind === "external-file") &&
          samePathFileRange(attachment, normalized),
      )
    ) {
      revokeComposerAttachment({ id: "duplicate", ...normalized });
      revealDestination(destination);
      return { ok: true, destination };
    }
    pending = { ...normalized, id: crypto.randomUUID() };
  } else {
    pending = { ...ref, id: crypto.randomUUID() };
  }

  const result = await stageComposerMutation(
    destination,
    [pending],
    options.draftPrefill,
  );
  if (!result.ok) return result;
  revealDestination(destination);
  return { ok: true, destination };
}

/** Resolves a literal root-relative path against one selected root without `@label` parsing. */
function resolveLiteralRootFile(
  rootPath: string,
  relPath: string,
  platform = tauriPlatform(),
): { absolutePath: string; relPath: string } | null {
  if (relPath.trim() === "" || isAbsolutePath(relPath, platform) || relPath.startsWith("/") || relPath.startsWith("\\")) {
    return null;
  }
  const normalizedRel = relPath.replace(/\\/g, "/");
  if (normalizedRel.split("/").includes("..")) return null;
  const rootN = normalizePathForJail(rootPath, platform);
  if (!rootN || !isAbsolutePath(rootN, platform)) return null;
  const windows = platform === TAURI_PLATFORM.WINDOWS;
  const sep = windows ? "\\" : "/";
  const relOs = windows ? normalizedRel.replace(/\//g, "\\") : normalizedRel;
  const base = rootN.endsWith(sep) ? rootN.slice(0, -1) : rootN;
  const candidate = normalizePathForJail(`${base}${sep}${relOs}`, platform);
  const relative = relativeUnderRoot(candidate, rootN, platform);
  if (!relative || relative === ".") return null;
  return { absolutePath: candidate, relPath: relative };
}

/** One project-scoped whole-file intake path for Files actions and native drops. */
async function stageProjectFile(
  ref: Omit<ComposerPendingPathFile, "id">,
  destination: ChatDestination,
  options: AddToChatOptions,
  rejectionMode: "fail" | "chip",
): Promise<AddToChatResult> {
  const projectId = ref.projectId.trim();
  const destinationProjectId = destination.projectId.trim();
  if (!projectId || !destinationProjectId || projectId !== destinationProjectId) {
    return {
      ok: false,
      reason: "Choose a chat in the same project as this reference.",
    };
  }

  let relPath = ref.path.trim() === "" ? "" : ref.path;
  const sinkRoots =
    attachmentSink && attachmentSink.projectId().trim() === projectId
      ? attachmentSink.projectRoots()
      : [];
  const roots = options.roots ?? sinkRoots;
  const rootId = ref.rootId.trim();
  const selectedRoot = roots.find((root) => root.id === rootId && root.path.trim());

  let absolutePath =
    options.absolutePath && options.absolutePath.trim() !== ""
      ? options.absolutePath
      : undefined;
  if (!absolutePath && selectedRoot) {
    const resolved = resolveLiteralRootFile(selectedRoot.path, relPath);
    if (!resolved) {
      return { ok: false, reason: rejectMessageForCode("attachment_unavailable") };
    }
    absolutePath = resolved.absolutePath;
    relPath = resolved.relPath;
  }

  const rootPaths = (
    options.rootPaths ?? (selectedRoot ? [selectedRoot.path] : roots.map((root) => root.path))
  ).filter((path) => path.trim());

  const name = ref.name.trim() === "" ? basenameOfPath(relPath) : ref.name;
  const projectionMime = nativeProjectionMimeFromPath(absolutePath ?? relPath);
  if (projectionMime) {
    const rejectProjection = async (reason: string): Promise<AddToChatResult> => {
      if (rejectionMode === "chip") {
        const staged = await stageComposerMutation(
          destination,
          [rejectChip(reason, name)],
          options.draftPrefill,
        );
        if (!staged.ok) return staged;
        revealDestination(destination);
        return { ok: true, destination };
      }
      return { ok: false, reason };
    };

    if (!absolutePath || rootPaths.length === 0) {
      return rejectProjection(rejectMessageForCode("attachment_unavailable"));
    }

    try {
      const bytes = await readPathBytes(
        absolutePath,
        projectId,
        composerAttachmentCapabilities()?.max_upload_bytes ?? 0,
      );
      const file = new File([new Uint8Array(bytes)], name, { type: projectionMime });
      const payload = await stageFile(file, destination);
      if (payload.kind === "reject") {
        const reason =
          payload.rejectMessage ||
          rejectMessageForCode(payload.rejectCode ?? "attachment_unavailable");
        return rejectProjection(reason);
      }

      const reference: ComposerPendingPathFile = {
        id: crypto.randomUUID(),
        kind: "path-file",
        projectId,
        rootId,
        path: relPath,
        name,
        mediaType: "mime" in payload ? payload.mime : undefined,
      };
      const projected = isProjectedAttachmentKind(payload.kind);
      if (!projected) revokeComposerAttachment(payload);
      const hasReference = pendingAttachmentsForSession(destination.sessionId).some(
        (attachment) =>
          attachment.kind === "path-file" &&
          samePathFileRange(attachment, reference),
      );
      const additions: ComposerPendingAttachment[] = [];
      if (projected) additions.push(payload);
      if (!hasReference) additions.push(reference);
      if (additions.length === 0 && !options.draftPrefill) {
        revealDestination(destination);
        return { ok: true, destination };
      }
      const staged = await stageComposerMutation(
        destination,
        additions,
        options.draftPrefill,
      );
      if (!staged.ok) {
        if (projected) revokeComposerAttachment(payload);
        return staged;
      }
      revealDestination(destination);
      return { ok: true, destination };
    } catch (error) {
      return rejectProjection(rejectMessageForCode(attachmentRejectCode(error)));
    }
  }

  const mediaType = ref.mediaType ?? mediaMimeFromPath(relPath);
  let previewUrl = ref.previewUrl;
  if (!previewUrl && mediaType?.startsWith("image/") && absolutePath && rootPaths.length > 0) {
    try {
      // Root-relative coordinates stay authoritative; preview failure never loses the reference.
      const bytes = await readPathBytes(
        absolutePath,
        projectId,
        composerAttachmentCapabilities()?.max_image_bytes ?? 0,
      );
      previewUrl = URL.createObjectURL(new Blob([new Uint8Array(bytes)], { type: mediaType }));
    } catch { /* The host still reads and screens the original when sent. */ }
  }

  const normalized: Omit<ComposerPendingPathFile, "id"> = {
    kind: "path-file",
    projectId,
    rootId,
    path: relPath,
    name,
    startLine: undefined,
    endLine: undefined,
    ...(mediaType ? { mediaType } : {}),
    ...(previewUrl ? { previewUrl } : {}),
  };
  if (
    pendingAttachmentsForSession(destination.sessionId).some(
      (attachment) =>
        attachment.kind === "path-file" &&
        samePathFileRange(attachment, normalized),
    )
  ) {
    revokeComposerAttachment({ id: "duplicate", ...normalized });
    revealDestination(destination);
    return { ok: true, destination };
  }
  const pending: ComposerPendingPathFile = { ...normalized, id: crypto.randomUUID() };
  const staged = await stageComposerMutation(destination, [pending], options.draftPrefill);
  if (!staged.ok) {
    revokeComposerAttachment(pending);
    return staged;
  }
  revealDestination(destination);
  return { ok: true, destination };
}

/** Stages one text attachment at one chosen destination without changing the draft. */
export async function addTextAttachmentToChat(
  projectId: string,
  text: string,
  filename: string,
): Promise<AddToChatResult> {
  if (!text.trim()) return { ok: false, reason: "Nothing selected." };
  const destination = await resolveDestination(projectId.trim(), undefined);
  if (!destination) return { ok: false, reason: "No chat chosen." };
  const refusal = localRefusal(destination);
  if (refusal) return { ok: false, reason: refusal };
  const client = getLycaonClient();
  if (!client) return { ok: false, reason: "Not connected to the host." };
  const pending = await textToComposerAttachment(text, filename, destination.projectId, client);
  if (pending.kind === "reject") {
    return {
      ok: false,
      reason: pending.rejectMessage || rejectMessageForCode(pending.rejectCode ?? "attachment_unavailable"),
    };
  }
  const result = await stageComposerMutation(destination, [pending]);
  if (!result.ok) return result;
  revealDestination(destination);
  return { ok: true, destination };
}

/** Prefill the composer draft with no attachment. Never clobbers user text. */
export async function prefillComposerDraft(
  projectId: string,
  text: string,
): Promise<AddToChatResult> {
  const destination = await resolveDestination(projectId.trim(), undefined);
  if (!destination) return { ok: false, reason: "No chat chosen." };
  const refusal = localRefusal(destination);
  if (refusal) return { ok: false, reason: refusal };
  const result = await stageComposerMutation(destination, [], text);
  if (!result.ok) return result;
  revealDestination(destination);
  return { ok: true, destination };
}

/** Prefill failures surface as notices for the active project. */
export async function runComposerPrefillEffect(
  projectId: string | undefined | null,
  text: string,
): Promise<void> {
  if (!projectId) {
    publishNotice({ title: "Couldn't fill the composer", message: "No project is open." });
    return;
  }
  const result = await prefillComposerDraft(projectId, text);
  if (!result.ok) {
    publishNotice(
      { title: "Couldn't fill the composer", message: result.reason },
      projectScope(projectId),
    );
  }
}

export async function addSelectedTextToChat(
  text: string,
  target: EventTarget | null = null,
  provenance?: SelectionProvenance,
  options: AddToChatOptions = {},
): Promise<AddToChatResult> {
  const snippet = text.replace(/\s+$/u, "");
  if (snippet.trim().length === 0) {
    return { ok: false, reason: "Nothing selected." };
  }

  const prov = provenance ?? resolveSelectionProvenance(target, snippet);
  prov.text = snippet;
  const roots = attachmentSink?.projectRoots() ?? [];
  const sinkProjectId = attachmentSink?.projectId().trim() ?? "";
  if (prov.path && !prov.projectId && sinkProjectId) {
    prov.projectId = sinkProjectId;
  }
  if (prov.path && !prov.rootId && roots.length > 0) {
    const resolved = resolveProjectFile({ roots }, prov.path);
    if (!("error" in resolved)) {
      const containingRoot = longestMatchingRoot(resolved.absolutePath, roots);
      if (containingRoot) {
        prov.rootId = containingRoot.id;
        const relative = relativeUnderRoot(resolved.absolutePath, containingRoot.path);
        if (relative != null && relative !== ".") prov.path = relative;
      }
    }
  }

  const destination = await resolveDestination(
    prov.projectId?.trim() || undefined,
    options.destination ??
      (prov.projectId?.trim() && prov.sessionId?.trim()
        ? {
            projectId: prov.projectId.trim(),
            sessionId: prov.sessionId.trim(),
          }
        : undefined),
  );
  if (!destination) return { ok: false, reason: "No chat chosen." };
  const refusal = localRefusal(destination);
  if (refusal) return { ok: false, reason: refusal };

  // The body is stored against the chat it is going to, not against wherever
  // the text came from: ungrounded selections have no project of their own.
  const client = getLycaonClient();
  if (!client) {
    return { ok: false, reason: "Not connected to the host." };
  }
  const content = formatSelectedTextAttachmentBody(prov, snippet);
  const attachments: ComposerPendingAttachment[] = [
    await textToComposerAttachment(
      content,
      selectionAttachmentFilename(prov.path),
      destination.projectId,
      client,
    ),
  ];
  // The path reference stays keyed to where the text actually lives, which is
  // not necessarily the chat's project.
  const projectId = prov.projectId?.trim() ?? "";
  const rootId = prov.rootId?.trim() ?? "";
  const relativePath = prov.path && prov.path.trim() !== "" ? prov.path : "";
  if (projectId && rootId && relativePath) {
    attachments.push({
      id: crypto.randomUUID(),
      kind: "path-file",
      projectId,
      rootId,
      path: relativePath,
      name: basenameOfPath(relativePath),
    });
  }

  const result = await stageComposerMutation(
    destination,
    attachments,
    options.draftPrefill,
  );
  if (!result.ok) return result;
  revealDestination(destination);
  return { ok: true, destination };
}

function rejectChip(reason: string, name = "attachment"): ComposerPendingAttachment {
  return {
    id: crypto.randomUUID(),
    kind: "reject",
    name,
    mime: "application/octet-stream",
    byteLength: 0,
    rejectMessage: reason,
  };
}

/** Caps verdict against what this destination already has staged. */
function byteAttachmentPreflight(
  destination: ChatDestination,
  byteLength?: number,
  mime?: string,
): string | null {
  return byteAttachmentIntakeReject(
    pendingAttachmentsForSession(destination.sessionId),
    byteLength,
    mime,
  );
}

async function stageFile(
  file: File,
  destination: ChatDestination,
): Promise<ComposerPendingAttachment> {
  const preflight = byteAttachmentPreflight(destination, file.size, file.type);
  if (preflight) return rejectChip(preflight, file.name);
  const client = getLycaonClient();
  if (!client || !destination.projectId) {
    return rejectChip(rejectMessageForCode("attachment_unavailable"), file.name);
  }
  return fileToComposerAttachment(file, destination.projectId, client);
}

export async function ingestDropClassification(
  classification: DropClassification,
  destination: ChatDestination,
  rootPaths: readonly string[],
): Promise<{ ok: true } | { ok: false; reason: string }> {
  switch (classification.kind) {
    case "reject":
      return stageComposerMutation(destination, [rejectChip(classification.reason)]);
    case "path-file":
    case "projected-file": {
      const result = await stageProjectFile(
        {
          kind: "path-file",
          projectId: classification.projectId,
          rootId: classification.rootId,
          path: classification.path,
          name: basenameOfPath(classification.path),
        },
        destination,
        {
          destination,
          absolutePath: classification.absolutePath,
          rootPaths,
        },
        "chip",
      );
      return result.ok ? { ok: true } : result;
    }
    case "path-folder": {
      const result = await addToChat(
        {
          kind: "path-folder",
          projectId: classification.projectId,
          rootId: classification.rootId,
          path: classification.path,
          name: basenameOfPath(classification.path),
        },
        { destination },
      );
      return result.ok ? { ok: true } : result;
    }
    case "web-file": {
      const pending = await stageFile(classification.file, destination);
      return stageComposerMutation(destination, [pending]);
    }
    case "external-folder":
      return stageComposerMutation(destination, [{ id: crypto.randomUUID(), kind: "external-folder",
        projectId: destination.projectId, path: classification.absolutePath, name: basenameOfPath(classification.absolutePath) }]);
    case "external-file": {
      const mediaType = mediaMimeFromPath(classification.absolutePath);
      const reference: ComposerPendingExternalFile = { id: crypto.randomUUID(), kind: "external-file",
        projectId: destination.projectId, path: classification.absolutePath, name: basenameOfPath(classification.absolutePath), mediaType };
      if (!nativeProjectionMimeFromPath(classification.absolutePath)) {
        const result = await addToChat(reference, { destination });
        return result.ok ? { ok: true } : result;
      }
      try {
        const preflight = byteAttachmentPreflight(destination, undefined, mediaType);
        if (preflight) return stageComposerMutation(destination, [rejectChip(preflight, reference.name)]);
        const receipt = await importExternalAttachment(destination.projectId, classification.absolutePath);
        reference.mediaType = receipt.mime;
        const payload = attachmentReceiptToPending(receipt, { importedCopy: true });
        return stageComposerMutation(destination, isProjectedAttachmentKind(receipt.kind) ? [payload, reference] : [reference]);
      } catch (error) {
        return stageComposerMutation(destination, [rejectChip(rejectMessageForCode(attachmentRejectCode(error)), reference.name)]);
      }
    }
  }
}

export async function ingestChatDrop(event: DropEvent): Promise<{
  attached: number;
  refusedReason?: string;
}> {
  const sink = attachmentSink;
  if (!sink) return { attached: 0, refusedReason: "Composer is unavailable." };
  const block = sink.blockReason();
  if (block != null) {
    const refusal = refuseForBlock(block);
    if (refusal) return { attached: 0, refusedReason: refusal };
  }
  const destination = sinkDestination();
  if (!destination) {
    return { attached: 0, refusedReason: "Open a chat to attach files." };
  }
  const roots = sink.projectRoots();
  const rootPaths = roots.map((root) => root.path).filter((path) => path.trim());
  const platform = tauriPlatform();
  let attached = 0;
  let lastFail: string | undefined;
  for (const item of event.items) {
    const classification = await classifyDropItem(
      item,
      destination.projectId,
      roots,
      platform,
    );
    const result = await ingestDropClassification(
      classification,
      destination,
      rootPaths,
    );
    if (result.ok) attached += 1;
    else lastFail = result.reason;
  }
  return { attached, refusedReason: lastFail };
}

async function classifyDropItem(
  item: DroppedItem,
  projectId: string,
  roots: readonly ResolveProjectRoot[],
  platform: ReturnType<typeof tauriPlatform>,
): Promise<DropClassification> {
  if (item.source === "file") {
    return classifyDroppedItem(item, projectId, roots, null, platform);
  }
  const rootPaths = roots.map((root) => root.path).filter((path) => path.trim());
  const inProject = pathIsUnderProjectRoots(item.absolutePath, rootPaths, platform);
  let kind: "file" | "folder" | "missing" = "missing";
  try {
    kind = inProject
      ? await pathKind(item.absolutePath, projectId)
      : await importPathKind(item.absolutePath);
  } catch {
    kind = "missing";
  }
  return classifyDroppedItem(item, projectId, roots, kind, platform);
}

export type ResolvedProjectAttachmentPath = {
  rootId: string;
  relativePath: string;
  basename: string;
};

/** Resolve a raw path against attached project roots for Add-to-chat and merged-file actions. */
export function resolveProjectAttachmentPath(
  rawPath: string,
  roots: readonly ResolveProjectRoot[],
  activeRootId?: string,
): ResolvedProjectAttachmentPath | undefined {
  if (roots.length === 0) return undefined;
  const resolved = resolveProjectFile({ roots, activeRootId }, rawPath);
  if ("error" in resolved) return undefined;
  const root = longestMatchingRoot(resolved.absolutePath, roots);
  const rel = root ? relativeUnderRoot(resolved.absolutePath, root.path) : null;
  if (!root || rel == null) return undefined;
  return {
    rootId: root.id,
    relativePath: rel,
    basename: basenameOfPath(rel === "." ? root.path : rel),
  };
}

export function resetComposerAttachmentSinkForTests(): void {
  attachmentSink = null;
  setAttachFocusPulse(0);
}
