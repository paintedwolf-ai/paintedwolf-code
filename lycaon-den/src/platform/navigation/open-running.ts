/** Routes in-app links and watch actions to the Activity context stage. */

import { createSignal } from "solid-js";
import { navigateFromActivity } from "./activity-navigation.ts";
import { listenHostEvent } from "../windows/window-channel.ts";

type ActivityWatchPrefillIntent = {
  sessionId: string;
  handle: string;
  reviewChanges?: boolean;
};

export type OpenRunningRequest = {
  projectId?: string;
  watchId?: string;
  sessionId?: string;
  prefillFromWatch?: ActivityWatchPrefillIntent;
  createNew?: boolean;
};

type ActivityFocusRequest = OpenRunningRequest & {
  projectId: string;
  serial: number;
};

type OpenRunningSink = (req?: OpenRunningRequest) => void;

let activeProject: (() => string | null) | undefined;
let sink: OpenRunningSink | null = null;
let pending: OpenRunningRequest | undefined;
let hasPending = false;
let nextSerial = 0;

const [activityFocusRequest, setActivityFocusRequest] =
  createSignal<ActivityFocusRequest | null>(null);

export { activityFocusRequest };

export function clearActivityFocusRequest(serial: number): void {
  setActivityFocusRequest(current => current?.serial === serial ? null : current);
}

export function registerOpenRunningStageSink(next: OpenRunningSink, project?: () => string | null): () => void {
  sink = next;
  activeProject = project;
  if (hasPending) {
    const req = pending;
    pending = undefined;
    hasPending = false;
    if (activityFocusRequest()) next(req);
    else openRunningStage(req);
  }
  let disposed = false;
  let stopHostListener: (() => void) | undefined;
  void listenHostEvent<string>("app-exit-open-running", ({ payload }) => {
    const projectId =
      typeof payload === "string" && payload.trim() ? payload.trim() : undefined;
    openRunningStage(projectId ? { projectId } : undefined);
  }).then((unlisten) => {
    if (disposed) unlisten();
    else stopHostListener = unlisten;
  });
  return () => {
    disposed = true;
    stopHostListener?.();
    if (sink === next) {
      sink = null;
      activeProject = undefined;
      setActivityFocusRequest(null);
    }
  };
}

export function openRunningStage(req?: OpenRunningRequest, placement: "local" | "routed" = "routed"): void {
  const projectId = req?.projectId ?? activeProject?.() ?? undefined;
  const focus = req?.watchId || req?.sessionId || req?.prefillFromWatch || req?.createNew;
  void navigateFromActivity(() => {
    if (focus && projectId) {
      setActivityFocusRequest({ ...req, projectId, serial: ++nextSerial });
    } else if (projectId && activityFocusRequest()?.projectId !== projectId) {
      setActivityFocusRequest(null);
    }
    if (placement === "local") return;
    if (sink) sink(req);
    else {
      pending = req;
      hasPending = true;
    }
  }, focus ? undefined : projectId);
}

export function resetOpenRunningForTests(): void {
  sink = null;
  activeProject = undefined;
  pending = undefined;
  hasPending = false;
  nextSerial = 0;
  setActivityFocusRequest(null);
}
