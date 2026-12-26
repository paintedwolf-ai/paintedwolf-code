/** Project typed message parts into prose and attachment chips. */

import type { AttachmentKind, MessageContentPart } from "../../../api/types.ts";
import {
  displaySourcePath,
  exactAddressFromQualifiedWirePath,
  type ResolveProjectRoot,
  type SourcePathAddress,
} from "../../../api/project-path.ts";
import type { ComposerPendingKind } from "../../composer/composer-attachments.ts";
import { attachmentKindGlyph, formatAttachmentBytes } from "../../composer/composer-attachments.ts";
import { normalizeLineRange } from "../../composer/path-file-ref.ts";
import { CONTENT_AUTHORITY, MESSAGE_ORIGIN, MESSAGE_REFERENCE_KIND } from "../../../api/vocab.generated.ts";

export type TranscriptAttachmentChip = {
  id: string;
  /** `attachment` is a payload whose family the host did not record. */
  kind:
    | Extract<
      ComposerPendingKind,
      "image" | "text" | "document" | "video" | "path-file" | "path-folder" | "external-file" | "external-folder" | "search-hit"
    >
    | "attachment";
  /** Chip label (basename or ranged basename). */
  label: string;
  /** Optional muted detail beside the label. */
  detail: string;
  /** Project-relative path for path-* chips (no line range). */
  path?: string;
  /** Attached root the path resolves under; the host stamps it at ingest. */
  rootId?: string;
  startLine?: number;
  endLine?: number;
  mime?: string;
  blobId?: string;
  byteLength?: number;
  artifactId?: string;
  /** Search-hit identity. */
  sourceRef?: string;
  hitKind?: string;
  sourceSessionId?: string;
};

/** Where opening a chip lands. */
export type TranscriptChipTarget = {
  address: SourcePathAddress;
  entryKind: "file" | "folder";
  startLine?: number;
  endLine?: number;
};

/** Only path chips have file destinations; payloads and search hits have no read route. */
export function transcriptChipTarget(
  chip: TranscriptAttachmentChip,
  roots: readonly ResolveProjectRoot[] = [],
  activeRootId?: string,
): TranscriptChipTarget | null {
  const path = chip.path;
  if (!path) return null;
  const address = chip.rootId
    ? exactAddressFromQualifiedWirePath(chip.rootId, path, roots)
    : displaySourcePath(path, activeRootId);
  if (!address) return null;
  if (chip.kind === "path-file") {
    return {
      address,
      entryKind: "file",
      startLine: chip.startLine,
      endLine: chip.endLine,
    };
  }
  if (chip.kind === "path-folder") {
    return { address, entryKind: "folder" };
  }
  return null;
}

export type UserMessageProjection = {
  prose: string;
  chips: TranscriptAttachmentChip[];
  /** Clipboard / Copy text matching what the bubble shows. */
  copyText: string;
};

function basename(path: string): string {
  const parts = path.replace(/\\/g, "/").split("/").filter(Boolean);
  return parts[parts.length - 1] || path || "file";
}

const ATTACHMENT_CHIP_KIND = {
  image: "image",
  text: "text",
  document: "document",
  video: "video",
} as const satisfies Record<AttachmentKind, TranscriptAttachmentChip["kind"]>;

/** A payload of unrecorded family shows the plain file glyph. */
export function transcriptChipGlyph(kind: TranscriptAttachmentChip["kind"]): string {
  return kind === "attachment" ? attachmentKindGlyph("path-file") : attachmentKindGlyph(kind);
}

function labelForPath(path: string, startLine?: number, endLine?: number): string {
  const base = basename(path);
  const range = normalizeLineRange(startLine, endLine);
  if (!range) return base;
  if (range.startLine === range.endLine) return `${base}:${range.startLine}`;
  return `${base}:${range.startLine}–${range.endLine}`;
}

function retrievalKind(
  part: MessageContentPart,
): "path-file" | "path-folder" | "external-file" | "external-folder" | "search-hit" | null {
  switch (part.reference_kind) {
    case MESSAGE_REFERENCE_KIND.EXTERNAL_FILE:
      return "external-file";
    case MESSAGE_REFERENCE_KIND.EXTERNAL_FOLDER:
      return "external-folder";
    case MESSAGE_REFERENCE_KIND.PATH_FILE:
      return "path-file";
    case MESSAGE_REFERENCE_KIND.PATH_FOLDER:
      return "path-folder";
    case MESSAGE_REFERENCE_KIND.SEARCH_HIT:
      return "search-hit";
    default:
      return null;
  }
}

function chipFromPart(part: MessageContentPart, index: number): TranscriptAttachmentChip | null {
  const origin = part.origin;
  if (origin === MESSAGE_ORIGIN.ATTACHMENT) {
    const source = part.source?.trim();
    const mime = part.media_type?.trim();
    const blobId = part.blob_id?.trim();
    const byteLength = part.size_bytes;
    if (
      !source ||
      !mime ||
      !blobId ||
      byteLength == null ||
      !Number.isFinite(byteLength) ||
      byteLength <= 0
    ) {
      return null;
    }
    const recorded = part.attachment_kind;
    const kind = recorded !== undefined && Object.hasOwn(ATTACHMENT_CHIP_KIND, recorded) ? ATTACHMENT_CHIP_KIND[recorded] : "attachment";
    return {
      id: `part-${index}`,
      kind,
      label: source,
      detail: formatAttachmentBytes(byteLength),
      mime,
      blobId,
      byteLength,
      artifactId: part.artifact_id,
    };
  }
  if (origin === MESSAGE_ORIGIN.RETRIEVAL) {
    const kind = retrievalKind(part);
    if (!kind) return null;
    const mime = part.media_type?.trim();
    if (kind === "path-folder" || kind === "external-folder") {
      const source = part.path;
      if (!source) return null;
      return {
        id: `part-${index}`,
        kind,
        label: basename(source),
        detail: source.includes("/") || source.includes("\\") ? source : "",
        path: source,
        rootId: part.root_id?.trim() || undefined,
        mime,
      };
    }
    if (kind === "search-hit") {
      const sourceRef = part.source_ref?.trim();
      const hitKind = part.hit_kind?.trim();
      if (!sourceRef || !hitKind) return null;
      return {
        id: `part-${index}`,
        kind: "search-hit",
        label: basename(sourceRef),
        detail: hitKind,
        sourceRef,
        hitKind,
        sourceSessionId: part.source_session_id?.trim() || undefined,
        mime,
      };
    }
    const source = part.path;
    if (!source) return null;
    const range = normalizeLineRange(part.start_line, part.end_line);
    return {
      id: `part-${index}`,
      kind,
      artifactId: part.artifact_id,
      label: labelForPath(source, range?.startLine, range?.endLine),
      detail: source.includes("/") || source.includes("\\") ? source : "",
      path: source,
      rootId: part.root_id?.trim() || undefined,
      startLine: range?.startLine,
      endLine: range?.endLine,
      mime,
    };
  }
  return null;
}

/** Project mixed-origin parts for a user bubble. */
export function projectUserMessageParts(
  content: string,
  parts: readonly MessageContentPart[] | null | undefined,
): UserMessageProjection {
  if (!parts || parts.length === 0) {
    const prose = content;
    return { prose, chips: [], copyText: prose };
  }
  const proseParts: string[] = [];
  const chips: TranscriptAttachmentChip[] = [];
  parts.forEach((part, index) => {
    if (part.origin === MESSAGE_ORIGIN.USER && part.authority === CONTENT_AUTHORITY.USER) {
      const text = part.content;
      if (text.trim()) proseParts.push(text);
      return;
    }
    const chip = chipFromPart(part, index);
    if (chip) chips.push(chip);
  });
  const prose = proseParts.join("\n\n");
  const attachLines = chips.map((c) => `Attached: ${c.label}`);
  const copyText = [prose, ...attachLines].filter((s) => s.trim()).join("\n");
  return { prose, chips, copyText };
}
