import { createEffect, createMemo, createSignal, onCleanup, untrack } from "solid-js";
import { DEFAULT_SESSION_TITLE, type RecentSession } from "../../../shared/app-state-types.ts";
import { stageComposerMutation } from "../../chat/composer/composer-document-store.ts";
import { recordCreatedSessionInRecents } from "../../chat/session/session-lifecycle.ts";
import { launchChipsFromIdea } from "../../home/idea-attachments.ts";
import type { FrozenComposition } from "../../home/home-composition.ts";
import type { SessionMode } from "../../api/types.ts";
import { configureLaunchDriver, driveLaunch, haltLaunch, wakeLaunch } from "../../home/launch/home-launch-driver.ts";
import {
  clearLaunchBlocker,
  fingerprintPath,
  forgetLaunch,
  homeLaunches,
  loadHomeLaunches,
  persistLaunch,
  refreshHomeLaunches,
  replaceHomeLaunch,
  restoreLaunchToComposition,
  setForegroundLaunch,
  setLaunchRuntime,
  stageLaunchBytes,
  submitHomeLaunch,
  updateLaunch,
} from "../../home/launch/home-launches.ts";
import { boundChat, firstPromptAdmitted, sameHost, type LaunchRecord } from "../../home/launch/home-launch-model.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import type { RecentsStore } from "../../store/recents-store.ts";
import type { ShellStore } from "../../store/shell-store.ts";
import type { CompositionRecord } from "../../home/launch/home-launch-model.ts";

type Options = {
  shell: ShellStore;
  appStore: AppStore;
  recents: RecentsStore;
  showProjects: () => void;
  resumeSession: (row: RecentSession) => Promise<void>;
};

export type HomeLaunchController = ReturnType<typeof createHomeLaunchController>;

/**
 * Owns Home submissions in this window: it shows a submitted idea as its chat
 * at once, drives the host protocol behind it, and hands the conversation to
 * the bound chat when its first turn is admitted.
 */
export function createHomeLaunchController(options: Options) {
  const [compositionView, publishComposition] = createSignal<CompositionRecord>();
  let currentComposition: CompositionRecord | undefined;
  const restoredComposition = () => {
    void compositionView();
    return currentComposition;
  };
  const setRestoredComposition = (composition: CompositionRecord | undefined) => {
    currentComposition = composition;
    publishComposition(composition);
  };

  let loaded: Promise<void> | undefined;
  const pendingFollowUpStages = new Map<string, Promise<boolean>>();

  /**
   * Stages a launch follow-up into the bound chat's composer and forgets the
   * launch only once the prefill is actually applied. If staging fails or the
   * composer already has a draft, the launch stays durable for retry/reload.
   */
  const stageFollowUp = (
    launchId: string,
    chat: { projectId: string; sessionId: string },
    followUp: string,
    opts?: { bindIfShowing?: boolean },
  ): Promise<boolean> => {
    const existing = pendingFollowUpStages.get(launchId);
    if (existing) return existing;
    const task = (async () => {
      let applied = false;
      let refusalMessage: string | undefined;
      try {
        const result = await stageComposerMutation(chat, [], followUp);
        if (result.ok && result.draftPrefillApplied === true) {
          applied = true;
        } else {
          refusalMessage = result.ok
            ? "The chat already has a draft. Clear it to stage your follow-up, or open the chat."
            : result.reason;
        }
      } catch (err: unknown) {
        refusalMessage = err instanceof Error ? err.message : "Could not stage follow-up in that chat.";
      }
      // If the launch was discarded or its proposedText/destination changed while staging was in flight,
      // never forget newer outbox content and never record a stale blocker on the replacement.
      const latest = homeLaunches.record(launchId);
      if (!latest) return applied;
      const latestChat = boundChat(latest);
      if (
        latest.proposedText !== followUp ||
        latestChat?.projectId !== chat.projectId ||
        latestChat?.sessionId !== chat.sessionId
      ) {
        return false;
      }
      if (applied) {
        clearLaunchBlocker(launchId);
        forgetLaunch(launchId);
        if (opts?.bindIfShowing && options.shell.state.launch?.launchId === launchId) {
          options.shell.bindLaunch(launchId, chat);
          void options.resumeSession({ ...chat, title: DEFAULT_SESSION_TITLE });
        }
        return true;
      }
      setLaunchRuntime(launchId, {
        blocker: {
          code: "send_refused",
          message: refusalMessage ?? "Could not stage follow-up in that chat.",
        },
      });
      return false;
    })().finally(() => {
      if (pendingFollowUpStages.get(launchId) === task) {
        pendingFollowUpStages.delete(launchId);
      }
    });
    pendingFollowUpStages.set(launchId, task);
    return task;
  };

  configureLaunchDriver({
    client: () => options.appStore.state.sidecarStatus === "connected" ? getLycaonClient() : null,
    onConnectionChange: (listener) => {
      let disposed = false;
      let listening = false;
      createEffect(() => options.appStore.state.sidecarStatus, () => {
        if (listening && !disposed) untrack(listener);
        listening = true;
      }, { schedule: true });
      return () => { disposed = true; };
    },
    handoff: (launchId, chat, followUp) => {
      const showing = options.shell.state.launch?.launchId === launchId;
      haltLaunch(launchId);
      void recordCreatedSessionInRecents(options.recents, chat).catch(() => undefined);
      if (followUp) {
        void stageFollowUp(launchId, chat, followUp, { bindIfShowing: showing });
        return;
      }
      forgetLaunch(launchId);
      // Completion never takes focus from where the person went meanwhile.
      if (!showing) return;
      options.shell.bindLaunch(launchId, chat);
      void options.resumeSession({ ...chat, title: DEFAULT_SESSION_TITLE });
    },
  });

  // A launch left for other work stays reachable from Home; relaunch reopens
  // the one that was showing.
  const visibleLaunch = createMemo(() => options.shell.state.launch?.launchId);
  let observingLaunch = false;
  createEffect(visibleLaunch, (launchId) => {
    if (observingLaunch) setForegroundLaunch(launchId);
    observingLaunch = true;
  }, { schedule: true });

  const load = () => {
    loaded ??= loadHomeLaunches().then(({ composition, foregroundLaunchId }) => {
      setRestoredComposition(composition);
      if (
        foregroundLaunchId && homeLaunches.record(foregroundLaunchId) &&
        !options.shell.state.activeProjectId && !options.shell.state.launch
      ) {
        options.shell.openLaunch(foregroundLaunchId);
      }
      for (const record of homeLaunches.pending()) {
        if (record.intent === "discard") continue;
        const chat = firstPromptAdmitted(record) ? boundChat(record) : null;
        if (chat && record.proposedText) {
          void stageFollowUp(record.launchId, chat, record.proposedText, {
            bindIfShowing: options.shell.state.launch?.launchId === record.launchId,
          });
          continue;
        }
        void driveLaunch(record.launchId);
      }
    }, () => undefined);
    return loaded;
  };

  /** Turns the Home buffer into a foreground chat in one reactive update. */
  const submit = (draft: FrozenComposition & { mode: SessionMode }): string => {
    const byteFiles = draft.attachments.filter(
      (item): item is Extract<typeof item, { kind: "web-file" }> => item.kind === "web-file",
    );
    const launchId = submitHomeLaunch(
      {
        text: draft.text,
        mode: draft.mode,
        chips: launchChipsFromIdea(draft.attachments),
        compositionId: draft.compositionId,
        compositionRevision: draft.compositionRevision,
      },
      (winner) => {
        if (winner !== launchId && options.shell.state.launch?.launchId === launchId) {
          options.shell.openLaunch(winner);
        }
        const pendingFiles = byteFiles.filter((item) =>
          homeLaunches
            .record(winner)
            ?.chips.some((chip) => chip.kind === "bytes" && chip.itemId === item.id && chip.snapshot !== "ready"),
        );
        if (pendingFiles.length > 0) {
          void Promise.all(
            pendingFiles.map((item) => stageLaunchBytes(item.id, item.file).catch(() => undefined)),
          ).then(() => driveLaunch(winner));
          return;
        }
        void driveLaunch(winner);
      },
    );
    options.showProjects();
    options.shell.openLaunch(launchId);
    return launchId;
  };

  const open = (launchId: string) => {
    options.showProjects();
    options.shell.openLaunch(launchId);
    wakeLaunch(launchId);
  };

  /** Records Stop before canceling the transport. */
  const stop = (launchId: string) => {
    updateLaunch(launchId, (record) => ({ ...record, intent: "stop" }));
    haltLaunch(launchId);
    void driveLaunch(launchId);
  };

  /** Sends stop only when the currently connected engine matches the launch's bound host. */
  const stopBoundLaunchOnHost = (record: LaunchRecord) => {
    if (!record.hostState || !record.host) return;
    if (options.appStore.state.sidecarStatus !== "connected") return;
    const client = getLycaonClient();
    if (!client) return;
    const expectedHost = record.host;
    void client.getHomeStartCapabilities()
      .then((capabilities) => {
        if (options.appStore.state.sidecarStatus !== "connected" || getLycaonClient() !== client) return;
        const currentHost = { storeId: capabilities.store_id, personId: capabilities.person_id };
        if (!sameHost(expectedHost, currentHost)) return;
        return client.stopHomeStart(record.launchId);
      })
      .catch(() => undefined);
  };

  /** Removes the idea. A chat the host already created keeps its project. */
  const discard = (launchId: string) => {
    const record = homeLaunches.record(launchId);
    if (!record) return;
    haltLaunch(launchId);
    stopBoundLaunchOnHost(record);
    forgetLaunch(launchId);
    options.shell.closeLaunch(launchId);
  };

  /** Puts the idea back on Home as an editable composition and removes the launch. */
  const editOnHome = (launchId: string) => {
    const record = homeLaunches.record(launchId);
    if (!record) return;
    haltLaunch(launchId);
    stopBoundLaunchOnHost(record);
    const composition: CompositionRecord = {
      id: crypto.randomUUID(),
      revision: 1,
      text: record.proposedText ?? record.text,
      mode: record.mode,
      chips: record.chips,
      updatedAt: Date.now(),
    };
    void restoreLaunchToComposition(launchId, composition).then(
      (restored) => {
        if (!restored) return;
        options.shell.closeLaunch(launchId);
        setRestoredComposition(composition);
      },
      () => undefined,
    );
  };

  /** Sends the same idea as a new launch, leaving the old one behind. */
  const startAgain = (launchId: string) => {
    const record = homeLaunches.record(launchId);
    if (!record) return;
    haltLaunch(launchId);
    stopBoundLaunchOnHost(record);
    const next = replaceHomeLaunch(
      launchId,
      {
        text: record.proposedText ?? record.text,
        mode: record.mode,
        chips: record.chips,
        compositionId: crypto.randomUUID(),
        compositionRevision: 1,
      },
      (winner) => { void driveLaunch(winner); },
      (remaining) => {
        if (options.shell.state.launch?.launchId !== next) return;
        if (remaining && homeLaunches.record(remaining)) {
          options.shell.openLaunch(remaining);
        } else {
          options.shell.closeLaunch(next);
        }
      },
    );
    options.shell.openLaunch(next);
  };

  /** Edits the unsent idea; after an uncertain send the host fences the old one first. */
  const edit = (launchId: string, text: string) => {
    const existing = homeLaunches.record(launchId);
    const admitted = Boolean(existing && firstPromptAdmitted(existing));
    updateLaunch(launchId, (record) => record.sendAttempted || firstPromptAdmitted(record)
      ? { ...record, proposedText: text }
      : { ...record, text, firstPrompt: undefined });
    if (admitted) {
      clearLaunchBlocker(launchId);
      const latest = homeLaunches.record(launchId);
      const chat = latest ? boundChat(latest) : null;
      if (chat && text) {
        const inFlight = pendingFollowUpStages.get(launchId);
        const stageEdited = () => {
          const current = homeLaunches.record(launchId);
          const currentChat = current && firstPromptAdmitted(current) ? boundChat(current) : null;
          if (!current || !currentChat || current.proposedText !== text) return;
          void stageFollowUp(launchId, currentChat, text, {
            bindIfShowing: options.shell.state.launch?.launchId === launchId,
          });
        };
        if (inFlight) {
          void inFlight.then(() => stageEdited());
        } else {
          stageEdited();
        }
      }
      return;
    }
    wakeLaunch(launchId);
  };

  const editChips = (launchId: string, change: (chips: LaunchRecord["chips"]) => LaunchRecord["chips"]) => {
    updateLaunch(launchId, (record) => ({ ...record, chips: change(record.chips), firstPrompt: undefined }));
    wakeLaunch(launchId);
  };

  const replaceChip = (launchId: string, itemId: string, file: File) => {
    const replacement = crypto.randomUUID();
    editChips(launchId, (chips) => chips.map((chip) => chip.itemId === itemId
      ? { kind: "bytes", itemId: replacement, name: file.name || chip.name, mime: file.type || "application/octet-stream", byteLength: file.size, snapshot: "pending" }
      : chip));
    void stageLaunchBytes(replacement, file).catch(() => undefined);
  };

  const acceptChangedFile = (launchId: string, itemId: string) => {
    const chip = homeLaunches.record(launchId)?.chips.find((c) => c.itemId === itemId);
    if (chip?.kind !== "path") return;
    void fingerprintPath(chip.absolutePath).then((fingerprint) => {
      editChips(launchId, (chips) => chips.map((c) => c.itemId === itemId && c.kind === "path"
        ? { ...c, ...(fingerprint ? { fingerprint } : {}), snapshot: "ready" }
        : c));
    });
  };

  const removeChip = (launchId: string, itemId: string) =>
    editChips(launchId, (chips) => chips.filter((chip) => chip.itemId !== itemId));

  /** Sends to the engine connected now; only before any host has seen the launch. */
  const sendHere = (launchId: string) => {
    const record = homeLaunches.record(launchId);
    if (!record) return;
    if (record.hostState) {
      startAgain(launchId);
      return;
    }
    updateLaunch(launchId, (r) => ({ ...r, destinationAccepted: true, host: undefined }));
    wakeLaunch(launchId);
  };

  const openChat = (launchId: string) => {
    const record = homeLaunches.record(launchId);
    const chat = record ? boundChat(record) : null;
    if (!chat) return;
    haltLaunch(launchId);
    if (record?.proposedText) {
      void stageFollowUp(launchId, chat, record.proposedText);
    } else {
      forgetLaunch(launchId);
    }
    void options.resumeSession({ ...chat, title: DEFAULT_SESSION_TITLE });
  };

  const retry = (launchId: string) => {
    const record = homeLaunches.record(launchId);
    const chat = record && firstPromptAdmitted(record) ? boundChat(record) : null;
    if (record && chat && record.proposedText) {
      const inFlight = pendingFollowUpStages.get(launchId);
      const attempt = () => {
        const latest = homeLaunches.record(launchId);
        const latestChat = latest && firstPromptAdmitted(latest) ? boundChat(latest) : null;
        if (!latest || !latestChat || !latest.proposedText) return;
        void stageFollowUp(launchId, latestChat, latest.proposedText, {
          bindIfShowing: options.shell.state.launch?.launchId === launchId,
        });
      };
      if (inFlight) {
        void inFlight.then((applied) => {
          if (!applied) attempt();
        });
      } else {
        attempt();
      }
      return;
    }
    wakeLaunch(launchId);
  };

  const refresh = () => { void refreshHomeLaunches().catch(() => undefined); };
  if (typeof window !== "undefined") {
    window.addEventListener("focus", refresh);
    onCleanup(() => window.removeEventListener("focus", refresh));
  }

  onCleanup(() => {
    for (const record of homeLaunches.pending()) haltLaunch(record.launchId);
  });

  return {
    load,
    restoredComposition,
    submit,
    open,
    stop,
    discard,
    retry,
    retrySaving: persistLaunch,
    edit,
    editOnHome,
    startAgain,
    replaceChip,
    acceptChangedFile,
    removeChip,
    sendHere,
    openChat,
  };
}
