import type { ViewContext, ViewLocation, ViewSelection } from "../../api/types.ts";
import { basenameOfPath } from "../../api/project-path.ts";
import type { IconSlot } from "../../contributions/theme-vocabulary.generated.ts";

export type ViewPlaceTarget = {
  rootId: string;
  path: string;
  /** Opens a file beyond every attached folder. */
  fileId?: string;
  /** Worker workspace key when the place belongs to a private worker working lane (D16). */
  workspaceKey?: string;
  /** Worker session name captured in the view snapshot. */
  workerName?: string;
  entryKind: "file" | "folder";
  startLine?: number;
  endLine?: number;
};

/** One thing the sender had in view. */
export type ViewPlace = {
  icon: IconSlot;
  name: string;
  /** Selected lines, shown after the name. */
  lines?: string;
  /** Where it is and its state, without the name. */
  detail: string;
  /** The full path and state. */
  tip: string;
  /** Absent when it names nothing that can be opened. */
  target?: ViewPlaceTarget;
};

/** The agent is shown absolute paths only for files beyond every attached folder. */
const isOutside = (displayPath: string) => displayPath.startsWith("/");

function folderOf(displayPath: string): string {
  if (isOutside(displayPath)) return "outside the project";
  return displayPath.includes("/") ? displayPath.slice(0, displayPath.lastIndexOf("/")) : "";
}

function selectionText(selection: ViewSelection | undefined): string {
  if (!selection) return "";
  if (selection.cursor) return `cursor on line ${selection.start_line}`;
  if (selection.start_line === selection.end_line) return `line ${selection.start_line} selected`;
  return `lines ${selection.start_line}–${selection.end_line} selected`;
}

function selectedLines(selection: ViewSelection | undefined): string | undefined {
  if (!selection || selection.cursor) return undefined;
  if (selection.start_line === selection.end_line) return `:${selection.start_line}`;
  return `:${selection.start_line}–${selection.end_line}`;
}

const join = (...parts: string[]) => parts.filter(Boolean).join(", ");
const upperFirst = (text: string) => text.charAt(0).toUpperCase() + text.slice(1);
const lowerFirst = (text: string) => text.charAt(0).toLowerCase() + text.slice(1);

/** `states` follow the folder, so a place without one starts with a capital. */
function describe(displayPath: string, ...states: string[]): string {
  const folder = folderOf(displayPath);
  const text = join(folder, ...states);
  return folder && !isOutside(displayPath) ? text : upperFirst(text);
}

function tipFor(displayPath: string, ...states: string[]): string {
  return isOutside(displayPath)
    ? join(basenameOfPath(displayPath), "outside the project", ...states)
    : join(displayPath, ...states);
}

type PathRef = { root_id: string; path: string; display_path: string; file_id?: string };

/** A path alone does not open a file beyond every attached folder. */
function targetOf(ref: PathRef, entryKind: "file" | "folder", startLine?: number, endLine?: number): ViewPlaceTarget | undefined {
  if (isOutside(ref.display_path) && !ref.file_id) return undefined;
  return { rootId: ref.root_id, path: ref.path, fileId: ref.file_id, entryKind, startLine, endLine };
}

function pathPlace(ref: PathRef, entryKind: "file" | "folder", states: string[], rest: Partial<ViewPlace> = {}): ViewPlace {
  return {
    icon: entryKind,
    name: basenameOfPath(ref.display_path),
    detail: describe(ref.display_path, ...states),
    tip: tipFor(ref.display_path, ...states),
    target: targetOf(ref, entryKind),
    ...rest,
  };
}

function locationDetail(kind: string, location: ViewLocation | undefined): Pick<ViewPlace, "detail" | "target"> {
  if (!location) return { detail: kind };
  return {
    detail: join(kind, tipFor(location.display_path, location.line ? `line ${location.line}` : "")),
    target: targetOf(location, "file", location.line),
  };
}

/** Everything the sender had in view, in the order the agent is told. */
export function viewPlaces(view: ViewContext): ViewPlace[] {
  const places = view.editors.map((editor) => {
    const { selection } = editor;
    return pathPlace(editor, "file", [editor.unsaved ? "unsaved" : "", selectionText(selection)], {
      lines: selectedLines(selection),
      target: targetOf(editor, "file", selection?.start_line, selection?.cursor ? undefined : selection?.end_line),
    });
  });
  for (const workerFile of view.worker_files ?? []) {
    const { selection } = workerFile;
    const label = `${workerFile.worker_name} · ${workerFile.display_path}`;
    const sel = selectionText(selection);
    places.push({
      icon: "file",
      name: label,
      lines: selectedLines(selection),
      detail: join("Worker copy", sel),
      tip: join(label, "read-only worker copy", sel),
      target: {
        rootId: workerFile.root_id,
        path: workerFile.path,
        workspaceKey: workerFile.workspace_key,
        workerName: workerFile.worker_name,
        entryKind: "file",
        startLine: selection?.start_line,
        endLine: selection?.cursor ? undefined : selection?.end_line,
      },
    });
  }
  for (const diff of view.diffs) places.push(pathPlace(diff, "file", ["diff"], { icon: "diff" }));
  if (view.folder) {
    if (view.folder.workspace_key && view.folder.worker_name) {
      const label = `${view.folder.worker_name} · ${view.folder.display_path}`;
      places.push({
        icon: "folder",
        name: label,
        detail: "Worker folder",
        tip: join(label, "worker folder"),
        target: {
          rootId: view.folder.root_id,
          path: view.folder.path,
          workspaceKey: view.folder.workspace_key,
          workerName: view.folder.worker_name,
          entryKind: "folder",
        },
      });
    } else {
      places.push(pathPlace(view.folder, "folder", ["folder"]));
    }
  }
  if (view.search) {
    const name = `“${view.search.query}”`;
    const where = locationDetail("Search", view.search.hit);
    places.push({ icon: "search", name, ...where, tip: join(name, lowerFirst(where.detail)) });
  }
  for (const finding of view.findings) {
    const where = locationDetail("Security finding", finding.location);
    places.push({ icon: "shield", name: finding.rule_id, ...where, tip: join(finding.rule_id, lowerFirst(where.detail)) });
  }
  return places;
}

/** The ending that tells similar files apart: up to two extensions, or the last characters. */
function nameEnding(name: string): string {
  const extensions = /(?:\.[^.]{1,8}){1,2}$/.exec(name)?.[0];
  return extensions ? extensions.slice(1) : name.slice(-8);
}

/** Cuts the middle of `name` so it fits `width` and keeps its ending. */
export function fitName(name: string, width: number, measure: (text: string) => number): string {
  if (measure(name) <= width) return name;
  const ending = nameEnding(name);
  let low = 1;
  let high = Math.max(1, name.length - ending.length);
  while (low < high) {
    const middle = Math.ceil((low + high) / 2);
    if (measure(`${name.slice(0, middle)}…${ending}`) <= width) low = middle;
    else high = middle - 1;
  }
  return `${name.slice(0, low).replace(/(?<=.)[-._]+$/, "")}…${ending}`;
}
