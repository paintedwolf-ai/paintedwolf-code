import { For, Show, createSignal, onCleanup } from "solid-js";
import type { Accessor } from "solid-js";
import type { BoardView, WorkerTask } from "../../api/types.ts";
import type { PendingCheckpoint } from "../../chat/checkpoint/checkpoint-model.ts";
import {
  canCancelWorker,
  findSessionWorker,
  workerJobRef,
  sessionWorkerRows,
  workerDependencyLabel,
  workerRowAgentHeading,
  workerRowTitleDisambiguated,
} from "../../chat/worker/workers-model.ts";
import { pendingWorkerApprovalByJob } from "../../chat/worker/worker-approval-model.ts";
import {
  workerDispositionPresentation,
  workerFactActivityLine,
  workerMissingFactsLine,
  workerStateBadgeLabel,
  workerUnreadPresentation,
} from "../../chat/worker/worker-state-presentation.ts";
import { boardWorkerForTask } from "../../store/workers-board-sync.ts";
import { WorkerTurnsChip } from "./WorkerTurnsChip.tsx";
import { WorkerToolCallsChip } from "./WorkerToolCallsChip.tsx";
import { Scrollport } from "../primitives/Scrollport.tsx";
import { WORKER_STATE_REASON } from "../../api/vocab.generated.ts";

type Props = {
  workers: WorkerTask[];
  board?: BoardView;
  selectedId: string | null;
  onSelect: (id: string) => void;
  onCancel: (id: string) => void;
  pendingCheckpoints?: readonly PendingCheckpoint[];
  /** Worker with an in-flight cancel request. */
  busyWorkerId?: Accessor<string | null>;
};

const ACK_MS = 280;
const AWAITS_APPROVAL = "Waiting for your approval";

export function WorkersTab(props: Props) {
  const rows = () => sessionWorkerRows(props.workers);
  const pendingApprovals = () =>
    pendingWorkerApprovalByJob(props.workers, props.pendingCheckpoints ?? []);
  const busyWorkerId = () => props.busyWorkerId?.() ?? null;
  const resolvedSelectedId = () =>
    findSessionWorker(props.workers, workerJobRef(props.selectedId))?.id ?? props.selectedId;
  const [ackId, setAckId] = createSignal<string | null>(null);
  let ackTimer: ReturnType<typeof setTimeout> | undefined;

  const selectWorker = (id: string) => {
    if (ackTimer) clearTimeout(ackTimer);
    setAckId(id);
    props.onSelect(id);
    ackTimer = setTimeout(() => {
      setAckId(null);
      ackTimer = undefined;
    }, ACK_MS);
  };

  onCleanup(() => {
    if (ackTimer) clearTimeout(ackTimer);
  });

  const BOARD_STATE_SHOWS_DETAIL = {
    planned: false,
    waiting: false,
    working: false,
    asking: true,
    delivered: false,
    idle: false,
    failed: true,
    recovering: true,
    closed: false,
  } as const satisfies Record<NonNullable<ReturnType<typeof boardWorkerForTask>>["state"], boolean>;

  const rowStateDetail = (live: WorkerTask) => {
    const bw = boardWorkerForTask(props.board, live);
    if (!bw && !live.parked_reason) return undefined;
    if (
      (bw && BOARD_STATE_SHOWS_DETAIL[bw.state]) ||
      bw?.reason === WORKER_STATE_REASON.PARKED ||
      bw?.reason === WORKER_STATE_REASON.INSTRUCTIONS_UNREADABLE ||
      Boolean(live.parked_reason)
    ) {
      return workerFactActivityLine(live, bw) ?? workerStateBadgeLabel(live, bw);
    }
    return undefined;
  };

  return (
    <div class="den-workers-tab" data-testid="workers-tab">
      <Show
        when={rows().length > 0}
        fallback={
          <p class="den-workers-tab-empty" role="status" data-testid="workers-tab-empty">
            No workers in this session yet.
          </p>
        }
      >
        <Scrollport class="den-workers-tab-list" contentAs="ul" contentClass="den-workers-tab-list__content">
          <For each={rows()} keyed={(job) => job.id}>
            {(live) => {
              const bw = () => boardWorkerForTask(props.board, live());
              const disposition = () => workerDispositionPresentation(live(), bw());
              const unread = () => workerUnreadPresentation(bw());
              const heading = () => workerRowAgentHeading(live());
              const title = () => workerRowTitleDisambiguated(live(), props.workers);
              const awaitsApproval = () => pendingApprovals().has(live().id);
              const stateDetail = () => awaitsApproval() ? undefined : rowStateDetail(live());
              const missingFacts = () => workerMissingFactsLine(live(), bw());
              const fullLine = () => [heading(), title(), awaitsApproval() && AWAITS_APPROVAL, workerDependencyLabel(live()), stateDetail(), missingFacts()]
                .filter(Boolean).join(" · ");
              return (
                <li
                  class={["den-workers-tab-row", {
                    "den-workers-tab-row--ack": ackId() === live().id,
                    "den-workers-tab-row--approval": pendingApprovals().has(live().id),
                  }]}
                  data-testid="workers-tab-row"
                  data-job-id={live().id}
                >
                  <button
                    type="button"
                    class="den-workers-tab-select"
                    data-tip={fullLine()}
                    data-tip-when-clipped=".den-workers-tab-agent, .den-workers-tab-title, .den-workers-tab-approval"
                    aria-pressed={resolvedSelectedId() === live().id ? "true" : "false"}
                    onClick={() => selectWorker(live().id)}
                  >
                    <span class="den-workers-tab-agent">
                      {heading()}
                    </span>
                    <span class="den-workers-tab-title">
                      {title()}
                    </span>
                    <Show when={awaitsApproval()}>
                      <span
                        class="den-workers-tab-approval"
                        data-testid="workers-tab-approval"
                      >
                        {AWAITS_APPROVAL}
                      </span>
                    </Show>
                    <Show when={workerDependencyLabel(live())}>
                      {(label) => <span class="den-workers-tab-approval">{label()}</span>}
                    </Show>
                    <Show when={stateDetail()}>
                      {(detail) => (
                        <span
                          class="den-workers-tab-approval"
                          data-testid="workers-tab-state-detail"
                        >
                          {detail()}
                        </span>
                      )}
                    </Show>
                    <Show when={live().kept_workspace}>
                      <span class="den-worker-fact-badge" data-testid="worker-kept-changes">Changes not saved</span>
                    </Show>
                    <Show when={missingFacts()}>
                      {(line) => (
                        <span class="den-workers-tab-approval" data-testid="workers-tab-missing-facts">
                          {line()}
                        </span>
                      )}
                    </Show>
                    <Show when={disposition()} keyed>
                      {(disp) => (
                        <span
                          class="den-worker-fact-badge"
                          data-testid="worker-disposition-badge"
                          data-disposition={disp.disposition}
                        >
                          {disp.label}
                        </span>
                      )}
                    </Show>
                    <Show when={unread()} keyed>
                      {(u) => (
                        <span
                          class="den-worker-fact-badge"
                          data-testid="worker-unread-badge"
                          data-unread-count={u.count}
                        >
                          {u.label}
                        </span>
                      )}
                    </Show>
                    <WorkerTurnsChip worker={live} />
                    <WorkerToolCallsChip worker={live} />
                  </button>
                  <Show when={canCancelWorker(live())}>
                    <button
                      type="button"
                      class={["den-workers-tab-cancel", {
                        "den-workers-tab-cancel--busy": busyWorkerId() === live().id,
                      }]}
                      disabled={busyWorkerId() === live().id}
                      aria-label={`Cancel ${live().label} worker`}
                      data-testid={`workers-tab-cancel-${live().id}`}
                      onClick={() => props.onCancel(live().id)}
                    >
                      {busyWorkerId() === live().id ? "Cancelling…" : "Cancel"}
                    </button>
                  </Show>
                </li>
              );
            }}
          </For>
        </Scrollport>
      </Show>
    </div>
  );
}
