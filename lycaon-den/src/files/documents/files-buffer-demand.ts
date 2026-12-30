import { isWorkerFileBuffer } from "./project-files-buffer-kind.ts";
import { createEffect, createMemo, untrack } from "solid-js";
import { filesBufferNeedsBody, type FileBuffer } from "./files-buffer-state.ts";
import { markFilesBufferLoading } from "./project-files-buffer-io.ts";
import { presentFilesBufferVersion } from "./project-files-buffers.ts";
import { scheduleFilesHotExitPersist } from "./files-hot-exit.ts";
import { bufferRequestIdentity, sharedBufferLoadRequests } from "./files-buffer-request-tracking.ts";
import { parseFilesPaneKey } from "../components/files-pane-key.ts";
import {
  filesPresentationLivenessViolation,
  reportFilesPresentationLivenessViolation,
} from "../components/files-presentation-liveness.ts";
import type { FilesScope } from "../components/files-scope.ts";

type BufferDemandOptions = Pick<FilesScope, "projectId" | "state" | "live" | "aimedKey" | "versionForBuffer" |
  "editorPresentationPending"> & {
  workspaceSettled: () => boolean;
  loadBuffer: (buffer: FileBuffer) => void;
  displayedPane: () => string | null;
  pendingPreparation: (buffer: FileBuffer | undefined) => string[];
};

export function observeFilesBufferDemand(options: BufferDemandOptions) {
  const { projectId, state, live, aimedKey, versionForBuffer, workspaceSettled, loadBuffer,
    displayedPane, editorPresentationPending, pendingPreparation } = options;
  let hotExitPresentationKey = "";
  let hotExitActiveKey = "";
  createEffect(() => {
    const s = state();
    const aimed = aimedKey();
    const active = aimed ? s.byKey[aimed] : undefined;
    const durable: string[] = [];
    for (const key of s.order) {
      const buf = s.byKey[key];
      if (!buf || buf.preview || buf.source || isWorkerFileBuffer(buf)) continue;
      durable.push([
        buf.rootId,
        buf.rootLabel,
        buf.path,
        buf.kind,
        buf.encoding ?? "",
        buf.pinned ? "pinned" : "",
      ].join("\0"));
    }
    return { id: projectId(), activeKey: active && !active.preview && !active.source && !isWorkerFileBuffer(active) ? active.key : undefined, durable };
  }, ({ id, activeKey, durable }) => {
    if (activeKey) hotExitActiveKey = activeKey;
    const next = [hotExitActiveKey, ...durable].join("\x01");
    if (next === hotExitPresentationKey) return;
    hotExitPresentationKey = next;
    scheduleFilesHotExitPersist(id);
  });

  // File loading retains the displayed editor.
  createEffect(() => {
    if (!live()) return;
    const key = aimedKey();
    const buf = key ? state().byKey[key] : undefined;
    if (!buf) return;
    const historical = Boolean(versionForBuffer(buf));
    const id = projectId();
    if (buf.content.state === "suspended" && !buf.loading && !buf.loadError && !historical) {
      return { id, key: buf.key, action: "wake" } as const;
    }
    if (!buf.loading) return;
    if (historical) return { id, key: buf.key, action: "show-version" } as const;
    if (isWorkerFileBuffer(buf) || workspaceSettled()) return { id, buf, action: "load" } as const;
  }, (demand) => {
    if (!demand) return;
    const { id, action } = demand;
    if (action === "wake") markFilesBufferLoading(id, demand.key);
    // A past version is its own content; the working file is read on return.
    if (action === "show-version") presentFilesBufferVersion(id, demand.key);
    if (action === "load") untrack(() => loadBuffer(demand.buf), false);
  });

  // A selection warms each neighbour once; eviction does not renew speculative demand.
  let prefetchedAim: string | null = null;
  const prefetchedNeighbors = new Set<string>();
  createEffect(() => {
    if (!live()) return;
    const key = aimedKey();
    const s = state();
    const index = key ? s.order.indexOf(key) : -1;
    const requested = key ? s.byKey[key] : undefined;
    const ready = requested?.loading === false && !requested.editorOpening;
    const neighbors = [s.order[index - 1], s.order[index + 1]].flatMap((neighbor) => {
      const buf = neighbor ? s.byKey[neighbor] : undefined;
      if (!buf) return [];
      const eligible = ready && !buf.loadError && !versionForBuffer(buf) && (isWorkerFileBuffer(buf) || workspaceSettled());
      return [{
        buf,
        key: buf.key,
        needsBody: filesBufferNeedsBody(buf),
        suspended: buf.content.state === "suspended",
        loading: buf.loading,
        eligible,
      }];
    });
    return { id: projectId(), key, neighbors };
  }, (demand) => {
    if (!demand) return;
    const { id, key, neighbors } = demand;
    if (prefetchedAim !== key) {
      prefetchedAim = key;
      prefetchedNeighbors.clear();
      for (const neighbor of neighbors) {
        if (!neighbor.needsBody) prefetchedNeighbors.add(neighbor.key);
      }
    }
    if (!key) return;
    for (const neighbor of neighbors) {
      if (!neighbor.eligible || prefetchedNeighbors.has(neighbor.key)) continue;
      prefetchedNeighbors.add(neighbor.key);
      if (neighbor.suspended && !neighbor.loading) markFilesBufferLoading(id, neighbor.key);
      if (neighbor.loading || untrack(() => neighbor.buf.loading, false)) untrack(() => loadBuffer(neighbor.buf), false);
    }
  });

  // An idle stage keeps its aim cold, so only a live stage owes a presentation.
  const presentationAim = createMemo(() => ({ key: aimedKey(), revision: state().aimRevision,
    pane: displayedPane(), pending: editorPresentationPending() && live() }),
    { equals: (a, b) => !!a && a.key === b.key && a.revision === b.revision && a.pane === b.pane && a.pending === b.pending });
  createEffect(presentationAim, ({ key, revision, pane, pending }) => {
    if (!key || !pending) return;
    const started = Date.now();
    const inspect = () => {
      if (state().aimRevision !== revision || aimedKey() !== key || !editorPresentationPending() || !live()) return;
      const buf = state().byKey[key];
      const violation = filesPresentationLivenessViolation({
        projectId: projectId(), requestedKey: key, presentationPending: editorPresentationPending(),
        displayedKey: pane ? parseFilesPaneKey(pane)?.key ?? null : null,
        readInFlight: !!buf && sharedBufferLoadRequests.inFlight(bufferRequestIdentity(projectId(), buf)),
        workspaceResolving: !isWorkerFileBuffer(buf) && !workspaceSettled(),
        preparing: pendingPreparation(buf),
        elapsedMs: Date.now() - started,
      });
      if (violation) reportFilesPresentationLivenessViolation(violation);
    };
    const paintCheck = setTimeout(inspect, 300);
    const delayedCheck = setTimeout(inspect, 10_000);
    return () => { clearTimeout(paintCheck); clearTimeout(delayedCheck); };
  });

}
