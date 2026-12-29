import { createEffect, createMemo, createSignal, onCleanup, untrack } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { useResidentLive } from "../../ui/resident-activity.ts";
import type { FilesScope } from "../components/files-scope.ts";
import { setSourceRefresh, type SourceRefresh } from "../source/source-refresh.ts";
import { resolveScope, rebindScopeSubject, scopeContentEpoch, scopeMarksEpoch, setScopeResolver, subscribeResolvedScope } from "../tree/scope-resolution.ts";
import { getSidebarScope } from "./review-pane.ts";
import { chatIsTheQuestion, encodeEyeChoice, subjectAddress, type ScopeSubject } from "./review-model.ts";

/** Binds one Files stage to its project's resolved review comparison and the chat it follows. */
export function createFilesReviewScope(options: Pick<FilesScope, "projectId" | "client"> & {
  appStore: AppStore;
  /** The selected chat when it belongs to this project. */
  chatSessionId: () => string | undefined;
  /** Whether the chat's own worktree answers this project's reads. */
  sessionScoped: () => boolean;
  refreshWatchCoverage: () => Promise<unknown>;
}) {
  const { projectId, client, chatSessionId, sessionScoped } = options;
  const live = useResidentLive();
  /** Updates row decorations independently from tree structure. */
  const [scopeMarksVersion, setScopeMarksVersion] = createSignal(scopeMarksEpoch(projectId()));
  /** The resolved comparison behind review targets and tab labels. */
  const [scopeContentVersion, setScopeContentVersion] = createSignal(scopeContentEpoch(projectId()));
  onCleanup(
    subscribeResolvedScope((id) => {
      if (id !== projectId().trim()) return;
      // Untracked resolution preserves the caller's reactive dependencies.
      untrack(() => {
        setScopeMarksVersion(scopeMarksEpoch(id));
        setScopeContentVersion(scopeContentEpoch(id));
      });
    }),
  );

  /** Review comparisons follow the chat selected beside this project. */
  const scopeSubject = createMemo<ScopeSubject | null>(
    () => {
      const sessionId = chatSessionId();
      return sessionId
        ? { sessionId, title: options.appStore.state.currentSession?.title?.trim() ?? "", sessionScoped: sessionScoped() }
        : null;
    },
    { equals: (a, b) => a?.sessionId === b?.sessionId && a?.title === b?.title && a?.sessionScoped === b?.sessionScoped },
  );
  /** Turn scopes refresh when the selected chat advances. */
  const subjectTurn = () =>
    chatSessionId() ? options.appStore.state.currentSession?.current_turn ?? 0 : 0;
  let lastAsked: {
    project: string;
    client: LycaonClient | null;
    scopeKey: string;
    subject: ScopeSubject | null;
    turn: number;
  } | undefined;
  const recordAsked = (project: string, currentClient: LycaonClient | null, subject: ScopeSubject | null, turn: number) => {
    lastAsked = {
      project,
      client: currentClient,
      scopeKey: encodeEyeChoice(getSidebarScope(project)),
      subject,
      turn,
    };
  };
  const refreshScopeMarks = async () => {
    const project = projectId();
    const currentClient = client();
    const subject = untrack(scopeSubject);
    const turn = untrack(subjectTurn);
    recordAsked(project, currentClient, subject, turn);
    await resolveScope(project, currentClient, subject);
  };
  // Source batches can report restored watch coverage or a resync.
  const refreshSourcePresentation = async ({ watchCoverage }: SourceRefresh) => {
    await Promise.all([
      refreshScopeMarks(),
      watchCoverage ? options.refreshWatchCoverage().catch(() => undefined) : Promise.resolve(),
    ]);
  };
  createEffect(
    () => live() ? { project: projectId(), client: client(), subject: scopeSubject(), turn: subjectTurn() } : undefined,
    input => {
      if (!input) {
        lastAsked = undefined;
        return;
      }
      const scope = getSidebarScope(input.project);
      const scopeKey = encodeEyeChoice(scope);
      const sameQuestion = lastAsked !== undefined &&
        lastAsked.project === input.project &&
        lastAsked.client === input.client &&
        lastAsked.scopeKey === scopeKey &&
        subjectAddress(scope, lastAsked.subject) === subjectAddress(scope, input.subject) &&
        (!chatIsTheQuestion(scope) || lastAsked.turn === input.turn);
      if (sameQuestion) return;
      recordAsked(input.project, input.client, input.subject, input.turn);
      void resolveScope(input.project, input.client, input.subject);
    },
  );
  createEffect(
    () => live() ? { project: projectId(), subject: scopeSubject() } : undefined,
    input => {
      if (input) rebindScopeSubject(input.project, input.subject);
    },
  );
  createEffect(() => live() ? projectId() : undefined, project => {
    if (!project) return;
    setScopeResolver(project, () => void refreshScopeMarks());
    setSourceRefresh(project, refreshSourcePresentation);
    return () => {
      setScopeResolver(project, null);
      setSourceRefresh(project, null);
    };
  });
  return { scopeMarksVersion, scopeContentVersion, refreshScopeMarks };
}
