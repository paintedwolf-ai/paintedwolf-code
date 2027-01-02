import type {
  WorkerWorkspaceChangeKind,
  WorkerWorkspaceChangeSummary,
  WorkerWorkspaceState,
} from "../../api/types.ts";

export const FILES_TREE_ROW_HEIGHT_PX = 26;

export type FlatTreeRow = {
  key: string;
  rootId: string;
  rootLabel: string;
  path: string;
  name: string;
  depth: number;
  isDir: boolean;
  isRoot: boolean;
  expanded?: boolean;
  /** Absent from the listing; drawn from the current comparison. */
  deleted?: boolean;
  /** Worker workspace key for a workspace row or any descendant inside a worker workspace. */
  workspaceKey?: string;
  /** True when this row represents a worker workspace top-level node. */
  isWorkspace?: boolean;
  /** Lifecycle state of a worker workspace row. */
  workspaceState?: WorkerWorkspaceState;
  /** True when a worker row holds the worker's scratch, which opens whatever the state of its project copy. */
  holdsScratch?: boolean;
  /** Current opaque incarnation token for a ready worker workspace. */
  incarnation?: string;
  /** Change summary counts on a disclosed worker workspace row. */
  changeSummary?: WorkerWorkspaceChangeSummary;
  /** True when structured change marks could not be computed for a disclosed worker workspace. */
  changesUnavailable?: boolean;
  /** Structured change kind for a file inside a worker workspace. */
  workerChange?: WorkerWorkspaceChangeKind;
  /** Previous root-relative path when workerChange is renamed and known. */
  renamedFrom?: string;
  /** True on ancestor directories inside a worker workspace containing changed files. */
  containsChanges?: boolean;
};
