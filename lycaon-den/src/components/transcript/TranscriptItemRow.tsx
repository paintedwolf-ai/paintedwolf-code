import { Match, Show, Switch, createMemo } from "solid-js";
import type { Message } from "../../api/types.ts";
import { type DisplayTranscriptItem } from "../../chat/transcript/projection/transcript-item-model.ts";
import { WorkflowFeedbackCard } from "../workflow/WorkflowFeedbackCard.tsx";
import { WorkflowExplainChicklet } from "../workflow/WorkflowExplainChicklet.tsx";
import { WorkflowBoundaryCard } from "../workflow/WorkflowBoundaryCard.tsx";
import { DraftRail } from "./DraftRail.tsx";
import { AssistantChatTurn } from "./AssistantChatTurn.tsx";
import { BlueprintCard } from "../blueprint/BlueprintCard.tsx";
import type { ChatBlueprintState } from "../blueprint/chat-blueprint-state.ts";
import { HostNoticeRow, hostNoticeItem } from "./HostNoticeRow.tsx";
import type { CitationExploreContext } from "../citation/CitationGroundingPanel.tsx";
import { ProgressSnapshot } from "./ProgressSnapshot.tsx";
import { TranscriptTimeMarker, TranscriptUnreadMarker, TurnTail } from "./TranscriptTimeRows.tsx";
import { TurnWalkCard } from "./TurnWalkCard.tsx";
import { type MessageRecoveryHandlers, UserBubble } from "./UserBubble.tsx";
import { ActivityGroupCard } from "./activity-group/ActivityGroupCard.tsx";
import { ActivityToolEntry } from "./ActivityToolEntry.tsx";
import { TranscriptDiffGroup } from "./TranscriptDiffGroup.tsx";
import type { WorkerRoundJoin } from "../../chat/worker/worker-round-join.ts";
import { MESSAGE_LIVE_STATUS } from "../../api/vocab.generated.ts";

function activityGroupItem(
  item: DisplayTranscriptItem,
): Extract<DisplayTranscriptItem, { kind: "activity_group" }> | null {
  return item.kind === "activity_group" ? item : null;
}

function toolItem(
  item: DisplayTranscriptItem,
): Extract<DisplayTranscriptItem, { kind: "tool" }> | null {
  return item.kind === "tool" ? item : null;
}

function workerFileEditItem(
  item: DisplayTranscriptItem,
): Extract<DisplayTranscriptItem, { kind: "worker_file_edit" }> | null {
  return item.kind === "worker_file_edit" ? item : null;
}

function progressCompleteItem(
  item: DisplayTranscriptItem,
): Extract<DisplayTranscriptItem, { kind: "progress_complete" }> | null {
  return item.kind === "progress_complete" ? item : null;
}

function progressUpdateItem(
  item: DisplayTranscriptItem,
): Extract<DisplayTranscriptItem, { kind: "progress_update" }> | null {
  return item.kind === "progress_update" ? item : null;
}

function workflowFeedbackItem(
  item: DisplayTranscriptItem,
): Extract<DisplayTranscriptItem, { kind: "workflow_feedback" }> | null {
  return item.kind === "workflow_feedback" ? item : null;
}

function workflowExplainItem(
  item: DisplayTranscriptItem,
): Extract<DisplayTranscriptItem, { kind: "workflow_explain" }> | null {
  return item.kind === "workflow_explain" ? item : null;
}

function draftChatItem(
  item: DisplayTranscriptItem,
): Extract<DisplayTranscriptItem, { kind: "draft" }> | null {
  return item.kind === "draft" ? item : null;
}

function assistantChatItem(
  item: DisplayTranscriptItem,
): Extract<DisplayTranscriptItem, { kind: "assistant" }> | null {
  return item.kind === "assistant" ? item : null;
}

function userChatItem(
  item: DisplayTranscriptItem,
): Extract<DisplayTranscriptItem, { kind: "user" | "pending_user" }> | null {
  return item.kind === "user" || item.kind === "pending_user" ? item : null;
}

function blueprintCardItem(
  item: DisplayTranscriptItem,
): Extract<DisplayTranscriptItem, { kind: "blueprint_card" }> | null {
  return item.kind === "blueprint_card" ? item : null;
}

function TranscriptBlueprintRow(props: {
  blueprintItem: Extract<DisplayTranscriptItem, { kind: "blueprint_card" }>;
  sessionId?: string | null;
  projectId?: string;
  blueprint?: ChatBlueprintState;
  onBlueprintRevise?: (blueprintPath: string, text: string) => void;
}) {
  const blueprintPath = () => props.blueprintItem.meta.blueprint_path;
  const content = createMemo(() =>
    props.blueprint?.blueprintContentFor(blueprintPath()) ??
      (props.blueprint && props.blueprintItem.view.canApprove ? null : props.blueprintItem.content),
  );
  const approval = () => props.blueprint?.inlineApprovalFor(blueprintPath());
  return (
    <BlueprintCard
      anchorId={props.blueprintItem.key}
      sessionId={props.sessionId}
      entryKey={props.blueprintItem.key}
      view={props.blueprintItem.view}
      blueprintName={props.blueprint?.blueprintTitleFor(blueprintPath()) ?? props.blueprintItem.meta.blueprint_title}
      content={content()}
      displayContent={props.blueprint?.blueprintDisplayContentFor(blueprintPath()) ?? null}
      tasks={props.blueprint?.blueprintTasksFor(blueprintPath()) ?? null}
      tasksError={props.blueprint?.blueprintTasksErrorFor(blueprintPath()) ?? null}
      tasksMissing={props.blueprint?.blueprintTasksMissingFor(blueprintPath()) ?? false}
      loading={props.blueprint?.blueprintLoadingFor(blueprintPath()) ?? false}
      warning={props.blueprint?.blueprintWarningFor(blueprintPath()) ?? null}
      projectId={props.projectId}
      onRevise={(text) => {
        props.blueprint?.bindBlueprintPath(blueprintPath());
        props.onBlueprintRevise?.(blueprintPath(), text);
      }}
      choiceTransitions={props.blueprint?.choiceTransitions() ?? []}
      onOpen={() => {
        props.blueprint?.bindBlueprintPath(blueprintPath());
        props.blueprint?.openReview({ blueprintPath: blueprintPath() });
      }}
      onApprove={approval() === "ready"
        ? () => props.blueprint?.approve(blueprintPath(), { reviewedContent: content() })
        : undefined}
      onRetry={approval() === "failed"
        ? () => props.blueprint?.retryBlueprint(blueprintPath())
        : undefined}
      onReject={() => {
        props.blueprint?.bindBlueprintPath(blueprintPath());
        props.blueprint?.reject();
      }}
      onChoiceTransition={(id) => {
        props.blueprint?.bindBlueprintPath(blueprintPath());
        props.blueprint?.fireChoiceTransition(id);
      }}
    />
  );
}

function workflowBoundaryItem(
  item: DisplayTranscriptItem,
): Extract<DisplayTranscriptItem, { kind: "workflow_boundary" }> | null {
  return item.kind === "workflow_boundary" ? item : null;
}

function fallbackItem(
  item: DisplayTranscriptItem,
): Extract<DisplayTranscriptItem, { kind: "fallback" }> | null {
  return item.kind === "fallback" ? item : null;
}

function timeMarkerItem(
  item: DisplayTranscriptItem,
): Extract<DisplayTranscriptItem, { kind: "time_marker" }> | null {
  return item.kind === "time_marker" ? item : null;
}

function unreadMarkerItem(
  item: DisplayTranscriptItem,
): Extract<DisplayTranscriptItem, { kind: "unread_marker" }> | null {
  return item.kind === "unread_marker" ? item : null;
}

function turnTailItem(
  item: DisplayTranscriptItem,
): Extract<DisplayTranscriptItem, { kind: "turn_tail" }> | null {
  return item.kind === "turn_tail" ? item : null;
}

export function TranscriptItemRow(props: {
  item: () => DisplayTranscriptItem;
  messages: Message[];
  /** A row reads its own host message by id; the table is rebuilt once per update. */
  messageById: () => ReadonlyMap<string, Message>;
  /** Opening user message per terminal assistant row, resolved once per update. */
  reviewTurns: () => ReadonlyMap<string, string>;
  visibleTurnActive: boolean;
  sessionId?: string | null;
  checkpointClient?: import("../../api/client.ts").LycaonClient | null;
  checkpointAppStore?: import("../../store/app-state-model.ts").AppStore;
  projectId?: string;
  rootRefs?: readonly import("../../api/project-path.ts").ResolveProjectRoot[];
  /** Session's active root; bare paths in this row resolve against it. */
  activeRootId?: string;
  branchJobId?: string;
  projectDir?: string;
  exploreContext?: CitationExploreContext;
  revealSessionId?: string;
  onExploreInSearch?: (query: string) => void;
  blueprint?: ChatBlueprintState;
  onBlueprintRevise?: (blueprintPath: string, text: string) => void;
  activePendingPhaseId?: string | null;
  recovery?: MessageRecoveryHandlers;
  /** A worker's rounds, joined to its assignment and answer rows by job ID. */
  workerRounds?: WorkerRoundJoin;
}) {
  const item = () => props.item();
  // Keyed host lookups stay memoized in the component body so a streaming
  // update that leaves this row's message unchanged does not re-render it.
  const chatKey = createMemo(() => (assistantChatItem(item()) ?? userChatItem(item()))?.key);
  const wireRow = createMemo(() => {
    const key = chatKey();
    return key === undefined ? undefined : props.messageById().get(key);
  });
  // An accepted close-out is the round's answer; the round's audit stands in for evidence it lacks.
  const roundGrounding = createMemo(() => {
    const row = wireRow();
    return row?.tool_result?.worker_report ? props.workerRounds?.roundGrounding(row.worker_id) : undefined;
  });
  const reviewTurn = createMemo(() => {
    const key = chatKey();
    return key === undefined ? null : props.reviewTurns().get(key) ?? null;
  });
  return (
    <Switch>
      <Match when={draftChatItem(item())}>
        {(draft) => (
          <DraftRail
            sessionId={props.sessionId}
            slotId={draft().key}
            body={draft().text}
            versionCount={draft().draftVersionCount ?? 1}
            live={draft().live ?? false}
            generatingTokens={draft().generatingTokens ?? 0}
            client={props.checkpointClient}
          />
        )}
      </Match>
      <Match when={assistantChatItem(item())}>
        {(assistant) => {
          return (
            <>
              <AssistantChatTurn
                item={assistant()}
                wireRow={wireRow}
                fallbackGrounding={roundGrounding()}
                sessionId={props.sessionId}
                projectId={props.projectId}
                rootRefs={props.rootRefs}
                activeRootId={props.activeRootId}
                streaming={wireRow()?.status === MESSAGE_LIVE_STATUS.STREAMING}
                client={props.checkpointClient}
                appStore={props.checkpointAppStore}
                exploreContext={props.exploreContext}
                revealSessionId={props.revealSessionId}
                onExploreInSearch={props.onExploreInSearch}
                onCopy={props.recovery?.onCopy}
              />
              <Show when={reviewTurn()} keyed>
                {(turn) => (
                  <TurnWalkCard
                    seam={props.recovery ? "message-reserved" : "message"}
                    projectId={props.projectId ?? ""}
                    sessionId={props.sessionId ?? ""}
                    messageId={turn}
                    client={props.checkpointClient}
                  />
                )}
              </Show>
            </>
          );
        }}
      </Match>
      <Match when={userChatItem(item())}>
        {(user) => {
          const wire = wireRow;
          const pending = () => {
            const row = user();
            return row.kind === "pending_user" ? row.pending : undefined;
          };
          const timestamp = () => {
            const entry = pending();
            return wire()?.created_at ?? (entry ? new Date(entry.createdAt).toISOString() : undefined);
          };
          const artifactIds = () => {
            const fromWire = (wire()?.artifact_ids ?? [])
              .map((id) => id.trim())
              .filter(Boolean);
            if (fromWire.length > 0) return fromWire;
            const row = user();
            return row.kind === "user" ? row.artifactIds ?? [] : [];
          };
          const fromCoordinator = () => {
            const row = user();
            return row.kind === "user" && row.from === "coordinator";
          };
          // The coordinator's own words come from the worker's record, not the model-facing row.
          const content = () =>
            fromCoordinator() ? props.workerRounds?.assignmentText(wire()?.worker_id) : user().text;
          return (
            <Show when={content() !== undefined}>
            <UserBubble
              attribution={fromCoordinator() ? "Coordinator" : undefined}
              content={content() ?? ""}
              pending={pending()}
              contentParts={fromCoordinator() ? undefined : wire()?.content_parts}
              redaction={fromCoordinator() ? undefined : wire()?.host_secret_redaction}
              artifactIds={artifactIds()}
              sessionId={props.sessionId}
              projectId={props.projectId}
              rootRefs={props.rootRefs}
              activeRootId={props.activeRootId}
              entryKey={user().key}
              rowId={wire()?.id ?? user().key}
              client={props.checkpointClient}
              recovery={pending() ? undefined : props.recovery}
              reserveActions={Boolean(props.recovery)}
              ts={timestamp()}
              viewContext={wire()?.source_context?.view}
            />
            </Show>
          );
        }}
      </Match>
      <Match when={toolItem(item())}>
        {(tool) => (
          <ActivityToolEntry
            part={tool().part}
            appStore={props.checkpointAppStore}
            messages={props.messages}
            sessionId={props.sessionId}
            projectId={props.projectId}
            rootRefs={props.rootRefs}
            client={props.checkpointClient}
          />
        )}
      </Match>
      <Match when={activityGroupItem(item())}>
        {(group) => (
          <ActivityGroupCard
            item={group()}
            appStore={props.checkpointAppStore}
            messages={props.messages}
            sessionId={props.sessionId}
            projectId={props.projectId}
            rootRefs={props.rootRefs}
            branchJobId={props.branchJobId}
            checkpointClient={props.checkpointClient}
          />
        )}
      </Match>
      <Match when={workerFileEditItem(item())}>
        {(editItem) => (
          <TranscriptDiffGroup
            folds={editItem().folds}
            sessionId={props.sessionId}
            projectId={props.projectId}
            rootRefs={props.rootRefs}
            jobId={null}
            entryKey={editItem().key}
          />
        )}
      </Match>
      <Match when={progressCompleteItem(item())}>
        {(progress) => (
          <ProgressSnapshot
            kind="completed"
            steps={progress().steps}
            sessionId={props.sessionId ?? undefined}
            entryKey={progress().key}
          />
        )}
      </Match>
      <Match when={progressUpdateItem(item())}>
        {(update) => (
          <Switch>
            <Match when={update().initial}>
              <ProgressSnapshot
                kind="created"
                steps={update().steps}
                summary={update().summary}
                sessionId={props.sessionId ?? undefined}
                entryKey={update().key}
              />
            </Match>
            <Match when={update().summary != null || update().changes.length > 0}>
              <ProgressSnapshot
                kind="updated"
                changes={update().changes}
                summary={update().summary}
                sessionId={props.sessionId ?? undefined}
                entryKey={update().key}
              />
            </Match>
          </Switch>
        )}
      </Match>
      {/* Submit state persists until the host stamp arrives. */}
      <Match when={workflowFeedbackItem(item())}>
        {(feedback) => (
          <WorkflowFeedbackCard
            meta={feedback().meta}
            runId={feedback().runId}
            sessionId={props.sessionId}
            entryKey={feedback().key}
            client={props.checkpointClient}
            appStore={props.checkpointAppStore}
            activePendingPhaseId={props.activePendingPhaseId}
          />
        )}
      </Match>
      <Match when={workflowExplainItem(item())}>
        {(explain) => (
          <WorkflowExplainChicklet
            meta={explain().meta}
            runId={explain().runId}
            sessionId={props.sessionId}
            entryKey={explain().key}
            client={props.checkpointClient}
            appStore={props.checkpointAppStore}
          />
        )}
      </Match>
      <Match when={blueprintCardItem(item())} keyed>
        {(blueprintItem) => (
          <TranscriptBlueprintRow
            blueprintItem={blueprintItem}
            sessionId={props.sessionId}
            projectId={props.projectId}
            blueprint={props.blueprint}
            onBlueprintRevise={props.onBlueprintRevise}
          />
        )}
      </Match>
      <Match when={workflowBoundaryItem(item())}>
        {(boundary) => (
          <WorkflowBoundaryCard
            boundary={{
              key: boundary().key,
              messageId: boundary().key,
              label: boundary().label,
            }}
            sessionId={props.sessionId}
          />
        )}
      </Match>
      <Match when={timeMarkerItem(item())}>
        {(marker) => <TranscriptTimeMarker item={marker()} />}
      </Match>
      <Match when={unreadMarkerItem(item())}>
        {(marker) => <TranscriptUnreadMarker item={marker()} />}
      </Match>
      <Match when={turnTailItem(item())}>
        {(tail) => <TurnTail item={tail()} />}
      </Match>
      <Match when={fallbackItem(item())}>
        {(fallback) => (
          <div
            class="den-transcript-fallback"
            data-msg-id={fallback().key}
            data-testid="transcript-fallback"
          >
            <strong>
              Unrecognized {fallback().messageKind ?? fallback().role} activity
            </strong>
            <Show when={fallback().text.trim()}>
              <pre>{fallback().text}</pre>
            </Show>
          </div>
        )}
      </Match>
      <Match when={hostNoticeItem(item())}>
        {(notice) => <HostNoticeRow item={notice()} sessionId={props.sessionId} />}
      </Match>
    </Switch>
  );
}
