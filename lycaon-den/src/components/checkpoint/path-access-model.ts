import type { ApprovalOptionRung, ApprovalPathSubject } from "../../api/types.ts";
import { APPROVAL_PATH_ACCESS } from "../../api/vocab.generated.ts";

/** Split a canonical POSIX path into selectable segments, starting with "/". */
export function splitCanonicalPath(canonical: string): string[] {
  const trimmed = canonical.trim();
  if (!trimmed || trimmed === "/") return ["/"];
  const parts = trimmed.replace(/^\/+/, "").split("/").filter(Boolean);
  return ["/", ...parts];
}

/** Join segments[0..upToIndex] back into a canonical path string. */
export function joinPathSegments(segments: readonly string[], upToIndex: number): string {
  if (segments.length === 0 || upToIndex <= 0) return "/";
  const end = Math.min(upToIndex, segments.length - 1);
  return "/" + segments.slice(1, end + 1).join("/");
}

/** Convert a rung (0 = requested path, N = "/") to its index in segments. */
export function rungToSegmentIndex(segments: readonly string[], rung: number): number {
  const last = Math.max(0, segments.length - 1);
  const clampedRung = Math.max(0, Math.min(last, Math.trunc(rung)));
  return last - clampedRung;
}

/** Convert a segment index back to its rung (0 = requested path, N = "/"). */
export function segmentIndexToRung(segments: readonly string[], segmentIndex: number): number {
  const last = Math.max(0, segments.length - 1);
  const clamped = Math.max(0, Math.min(last, Math.trunc(segmentIndex)));
  return last - clamped;
}

/** Shorten a long segment name in the middle; full path stays in accessible name. */
function middleTruncate(name: string, max = 26): string {
  if (name.length <= max) return name;
  const keep = Math.max(4, Math.floor((max - 2) / 2));
  return `${name.slice(0, keep)}…${name.slice(-keep)}`;
}

/** Display label for one segment button inside the path box. */
export function segmentButtonLabel(
  segments: readonly string[],
  index: number,
  isFolder: boolean,
): string {
  const seg = segments[index] ?? "/";
  if (seg === "/") return "/";
  const isLast = index === segments.length - 1;
  const display = middleTruncate(seg);
  return !isLast || isFolder ? `${display}/` : display;
}

/** Current scope in words for the "Allow" row. */
export function pathScopeWords(subject: ApprovalPathSubject, rung: number): string {
  const segments = splitCanonicalPath(subject.path);
  const pick = rungToSegmentIndex(segments, rung);
  const last = segments.length - 1;
  const seg = segments[pick] ?? "/";
  if (pick === last) {
    if (seg === "/") return "/";
    return subject.folder ? `${middleTruncate(seg)}/` : `${middleTruncate(seg)} only`;
  }
  return seg === "/" ? "everything in /" : `everything in ${middleTruncate(seg)}/`;
}

/** Truncate a long canonical path at the start so the allowed end stays visible. */
function truncatePathStart(path: string, maxChars = 32): string {
  if (path.length <= maxChars) return path;
  const trailingSlash = path.length > 1 && path.endsWith("/");
  const trimmed = trailingSlash ? path.slice(0, -1) : path;
  const parts = trimmed.replace(/^\/+/, "").split("/").filter(Boolean);
  if (parts.length === 0) return path;
  const tail: string[] = [];
  const suffix = trailingSlash ? "/" : "";
  for (let i = parts.length - 1; i >= 0; i--) {
    const seg = parts[i] ?? "";
    const candidate = `…/${[seg, ...tail].join("/")}${suffix}`;
    if (tail.length > 0 && candidate.length > maxChars) break;
    tail.unshift(seg);
  }
  const joined = `…/${tail.join("/")}${suffix}`;
  if (joined.length <= maxChars) return joined;
  const last = tail[tail.length - 1] ?? "";
  return `…/${middleTruncate(last, Math.max(12, maxChars - 2 - suffix.length))}${suffix}`;
}

/** Describe what approving one subject at the chosen rung allows. */
function pathScopeSummary(subject: ApprovalPathSubject, rung: number): string {
  const segments = splitCanonicalPath(subject.path);
  const pick = rungToSegmentIndex(segments, rung);
  const last = segments.length - 1;
  const verb = subject.access === APPROVAL_PATH_ACCESS.READ ? "reads" : "writes";
  const chosenPath = joinPathSegments(segments, pick);
  const hasCreate = (subject.create?.length ?? 0) > 0;
  if (pick === last && !subject.folder) {
    const shown = truncatePathStart(chosenPath);
    if (subject.access === APPROVAL_PATH_ACCESS.READ) {
      return hasCreate
        ? `creates and reads \`${shown}\` only`
        : `reads \`${shown}\` only`;
    }
    return hasCreate
      ? `creates and writes to \`${shown}\` only`
      : `writes to \`${shown}\` only`;
  }
  const folderPath = chosenPath === "/" ? "/" : `${chosenPath}/`;
  const shownFolder = truncatePathStart(folderPath);
  if (pick === last && subject.folder && hasCreate) {
    return `creates \`${shownFolder}\`; ${verb} anything in it`;
  }
  return `${verb} anything in \`${shownFolder}\``;
}

/** Combined coverage summary across all path_subjects at their chosen rungs. */
export function pathSubjectsSummary(
  subjects: readonly ApprovalPathSubject[],
  rungs: readonly number[],
): string {
  return subjects
    .map((subject, index) => pathScopeSummary(subject, rungs[index] ?? 0))
    .join(" · ");
}

/** Primary button label naming the chosen scope for single-subject path cards. */
export function pathPrimaryButtonLabel(
  subjects: readonly ApprovalPathSubject[],
  rungs: readonly number[],
  optionTitle: string,
  _optionRung?: ApprovalOptionRung,
): string {
  if (subjects.length !== 1) return optionTitle;
  const subject = subjects[0];
  if (!subject) return optionTitle;
  const segments = splitCanonicalPath(subject.path);
  const rung = rungs[0] ?? 0;
  const pick = rungToSegmentIndex(segments, rung);
  const last = segments.length - 1;
  const seg = segments[pick] ?? "/";
  const what =
    seg === "/"
      ? "/"
      : pick === last && !subject.folder
        ? middleTruncate(seg)
        : `${middleTruncate(seg)}/`;
  return optionTitle.replace(/^Allow\b/, `Allow ${what}`);
}
