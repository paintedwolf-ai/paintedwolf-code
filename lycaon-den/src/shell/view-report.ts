import { createEffect, createRoot, createSignal, onCleanup, type Accessor } from "solid-js";
import type { LycaonClient } from "../api/client.ts";
import type { ReplaceProjectViewRequest } from "../api/types.ts";
import { getLycaonClient } from "../platform/connection/app-connection.ts";
import { clientIdentity } from "../platform/connection/client-identity.ts";
import { useResidentPresence } from "../ui/resident-presence-context.tsx";

/** What one stage surface shows of its project. */
export type ViewFacet = Partial<Pick<ReplaceProjectViewRequest, "editor" | "preview" | "diff" | "folder" | "search" | "findings">>;

type Offer = { projectId: Accessor<string | undefined>; facet: Accessor<ViewFacet | null> };

/** Renewal stays well inside the host's one-minute expiry. */
export const VIEW_RENEW_MS = 25_000;
const SEND_DELAY_MS = 150;

const [offers, setOffers] = createSignal<readonly Offer[]>([]);
const [stageShown, setStageShownSignal] = createSignal(false);

/** The window shows its stage column; a hidden split pane hides every stage surface. */
export function setStageShown(shown: boolean): void {
  setStageShownSignal(shown);
}

/** Offers a stage surface's view while that surface is the one presented. */
export function offerViewFacet(projectId: Accessor<string | undefined>, facet: Accessor<ViewFacet | null>): void {
  const presence = useResidentPresence();
  const offer: Offer = { projectId, facet: () => (presence() === "active" && stageShown() ? facet() : null) };
  createEffect(() => offer, (entry) => {
    setOffers((all) => [...all, entry]);
    return () => setOffers((all) => all.filter((item) => item !== entry));
  });
}

/** Each project's merged view; later offers fill only what earlier ones left out. */
export function composeViews(entries: readonly Offer[]): Map<string, ViewFacet> {
  const views = new Map<string, ViewFacet>();
  for (const entry of entries) {
    const projectId = entry.projectId()?.trim();
    const facet = entry.facet();
    if (!projectId || !facet) continue;
    const view = views.get(projectId) ?? {};
    for (const key of ["editor", "preview", "diff", "folder", "search", "findings"] as const) {
      const value = facet[key];
      if (value === undefined || view[key] !== undefined) continue;
      if (Array.isArray(value) && value.length === 0) continue;
      Object.assign(view, { [key]: value });
    }
    views.set(projectId, view);
  }
  return views;
}

function windowVisibility(): { visible: Accessor<boolean>; focused: Accessor<boolean> } {
  const [visible, setVisible] = createSignal(document.visibilityState === "visible");
  const [focused, setFocused] = createSignal(document.hasFocus());
  const onVisibility = () => setVisible(document.visibilityState === "visible");
  const onFocus = () => setFocused(true);
  const onBlur = () => setFocused(false);
  document.addEventListener("visibilitychange", onVisibility);
  window.addEventListener("focus", onFocus);
  window.addEventListener("blur", onBlur);
  onCleanup(() => {
    document.removeEventListener("visibilitychange", onVisibility);
    window.removeEventListener("focus", onFocus);
    window.removeEventListener("blur", onBlur);
  });
  return { visible, focused };
}

type ProjectReportState =
  | { kind: "shown"; signature: string; attempt: number }
  | { kind: "withdrawing"; attempt: number }
  | { kind: "retry"; attempt: number };

/**
 * Reports what this window shows of each project, renewing while it holds and
 * withdrawing a project once nothing of it is in view. Returns a stop function.
 */
export function startViewReporter(client: Accessor<LycaonClient | null> = () => getLycaonClient() ?? null): () => void {
  return createRoot((dispose) => {
    const { visible, focused } = windowVisibility();
    const tracked = new Map<string, ProjectReportState>();
    const inFlight = new Set<string>();
    const pendingResend = new Map<string, boolean>();
    let nextAttempt = 0;
    let timer: ReturnType<typeof setTimeout> | undefined;
    let closing = false;
    const sendProject = (connected: LycaonClient, projectId: string, view: ViewFacet, renew: boolean) => {
      if (inFlight.has(projectId) && !closing) {
        pendingResend.set(projectId, Boolean(pendingResend.get(projectId)) || renew);
        return;
      }
      const report: ReplaceProjectViewRequest = {
        client_id: clientIdentity(), focused: focused(),
        editor: view.editor ?? null, preview: view.preview ?? null, diff: view.diff ?? null, folder: view.folder ?? null,
        search: view.search ?? null, findings: view.findings ?? [],
      };
      const current = tracked.get(projectId);
      const finish = () => {
        inFlight.delete(projectId);
        const queuedRenew = pendingResend.get(projectId);
        if (queuedRenew !== undefined) {
          pendingResend.delete(projectId);
          send(queuedRenew);
        }
      };
      if (Object.keys(view).length === 0) {
        if (!current) return;
        if (current.kind === "withdrawing" && !renew) return;
        const attempt = ++nextAttempt;
        tracked.set(projectId, { kind: "withdrawing", attempt });
        inFlight.add(projectId);
        void connected.replaceProjectView(projectId, report).then(() => {
          if (tracked.get(projectId)?.attempt === attempt) tracked.delete(projectId);
        }, () => {
          // Keep tracking so the next change or renewal retries the withdraw.
          if (tracked.get(projectId)?.attempt === attempt) tracked.set(projectId, { kind: "retry", attempt });
        }).finally(finish);
        return;
      }
      const signature = JSON.stringify(report);
      if (current?.kind === "shown" && current.signature === signature && !renew) return;
      const attempt = ++nextAttempt;
      tracked.set(projectId, { kind: "shown", signature, attempt });
      inFlight.add(projectId);
      void connected.replaceProjectView(projectId, report).catch(() => {
        // Keep tracking so a retry or subsequent withdrawal still runs when no newer attempt superseded this one.
        if (tracked.get(projectId)?.attempt === attempt) tracked.set(projectId, { kind: "retry", attempt });
      }).finally(finish);
    };
    const send = (renew: boolean) => {
      const connected = client();
      if (!connected) return;
      const views = visible() && !closing ? composeViews(offers()) : new Map<string, ViewFacet>();
      for (const projectId of new Set([...tracked.keys(), ...views.keys()])) {
        sendProject(connected, projectId, views.get(projectId) ?? {}, renew);
      }
    };
    const onPageHide = () => {
      closing = true;
      send(false);
    };
    window.addEventListener("pagehide", onPageHide);
    createEffect(() => {
      const isVisible = visible();
      const isFocused = focused();
      const views = composeViews(offers());
      return { isVisible, isFocused, views };
    }, () => {
      clearTimeout(timer);
      timer = setTimeout(() => send(false), SEND_DELAY_MS);
    });
    const renewal = setInterval(() => send(true), VIEW_RENEW_MS);
    onCleanup(() => {
      clearTimeout(timer);
      clearInterval(renewal);
      window.removeEventListener("pagehide", onPageHide);
    });
    return dispose;
  });
}
