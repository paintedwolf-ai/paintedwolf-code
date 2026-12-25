import { createMemo, For, Show } from "solid-js";
import type { BoardView, FindingsDigest, Finding, WorkerTask } from "../../api/types.ts";
import {
  findingAgentLabel,
  findingsByWorker,
  landingFor,
  reservationsFor,
  siblingNotesFor,
} from "../../chat/worker/worker-coordination-model.ts";
import { WorkerTranscriptSection } from "./WorkerTranscriptSection.tsx";

type Props = {
  worker: WorkerTask;
  findings?: FindingsDigest;
  board?: BoardView;
  workers?: readonly WorkerTask[];
  onSelect: () => void;
};

function FindingRows(props: {
  rows: Finding[];
  testId: string;
  workers?: readonly WorkerTask[];
  showAgent: boolean;
}) {
  return (
    <ul class="den-worker-transcript-coordination-list">
      <For each={props.rows}>
        {(finding) => {
          const agent = () =>
            props.showAgent ? findingAgentLabel(props.workers, finding.agent) : "";
          return (
            <li
              class="den-worker-transcript-coordination-finding"
              data-testid={props.testId}
            >
              <p class="den-worker-transcript-coordination-summary">
                {finding.summary}
              </p>
              <Show when={agent() || finding.ref}>
                <div class="den-worker-transcript-coordination-meta">
                  <Show when={agent()}>
                    {(label) => (
                      <span class="den-worker-transcript-coordination-agent">
                        {label()}
                      </span>
                    )}
                  </Show>
                  <Show when={finding.ref}>
                    <span class="den-worker-transcript-coordination-ref">
                      {finding.ref}
                    </span>
                  </Show>
                </div>
              </Show>
            </li>
          );
        }}
      </For>
    </ul>
  );
}

function PathGroup(props: { rows: string[]; heading: string; testId: string }) {
  return (
    <Show when={props.rows.length > 0}>
      <section class="den-worker-transcript-coordination-group">
        <h4 class="den-worker-transcript-coordination-heading">{props.heading}</h4>
        <ul class="den-worker-transcript-coordination-list">
          <For each={props.rows}>
            {(row) => (
              <li class="den-worker-transcript-coordination-path" data-testid={props.testId}>
                {row}
              </li>
            )}
          </For>
        </ul>
      </section>
    </Show>
  );
}

export function WorkerCoordinationSection(props: Props) {
  const jobId = () => props.worker.id;
  const posted = () => findingsByWorker(props.findings, jobId());
  const received = () =>
    siblingNotesFor(props.findings, jobId(), props.worker.created_at);
  const reserved = () => reservationsFor(props.board, props.worker);
  const landing = createMemo(() => landingFor(props.board, props.worker));
  const isEmpty = () =>
    posted().length === 0 && received().length === 0 && reserved().length === 0 &&
    landing().conflicts.length === 0 && landing().broken.length === 0 &&
    landing().after.length === 0 && !landing().unknown;

  return (
    <WorkerTranscriptSection
      title="Coordination"
      sectionKey="coordination"
      class="den-worker-transcript-coordination"
      data-testid="worker-coordination"
      status="complete"
      onSelect={() => props.onSelect()}
    >
      <Show
        when={!isEmpty()}
        fallback={
          <p class="den-worker-transcript-empty den-worker-transcript-empty--inline">
            No coordination activity yet — notes and reservations appear here.
          </p>
        }
      >
        <Show when={posted().length > 0}>
          <section class="den-worker-transcript-coordination-group">
            <h4 class="den-worker-transcript-coordination-heading">Notes posted</h4>
            <FindingRows
              rows={posted()}
              testId="worker-coordination-posted"
              showAgent={false}
            />
          </section>
        </Show>
        <Show when={received().length > 0}>
          <section class="den-worker-transcript-coordination-group">
            <h4 class="den-worker-transcript-coordination-heading">Notes received</h4>
            <FindingRows
              rows={received()}
              testId="worker-coordination-received"
              workers={props.workers}
              showAgent
            />
          </section>
        </Show>
        <PathGroup rows={reserved()} heading="Reservations" testId="worker-coordination-reservation" />
        <PathGroup rows={landing().conflicts} heading="Conflicts" testId="worker-coordination-conflict" />
        <PathGroup rows={landing().broken} heading="Syntax errors after merging" testId="worker-coordination-broken" />
        <Show when={landing().unknown}>
          <section class="den-worker-transcript-coordination-group">
            <h4 class="den-worker-transcript-coordination-heading">Conflicts</h4>
            <p class="den-worker-transcript-coordination-summary" data-testid="worker-coordination-merge-unknown">
              Could not check whether this result merges.
            </p>
          </section>
        </Show>
        <PathGroup rows={landing().after} heading="Lands after" testId="worker-coordination-lands-after" />
      </Show>
    </WorkerTranscriptSection>
  );
}
