import { For, Show, createEffect, createMemo, createSignal } from "solid-js";
import type { ApprovalPathSubject } from "../../api/types.ts";
import { APPROVALS_COPY } from "../../settings/security/approvals-copy.ts";
import { DenButton } from "../primitives/DenButton.tsx";
import {
  joinPathSegments,
  pathScopeWords,
  rungToSegmentIndex,
  segmentButtonLabel,
  segmentIndexToRung,
  splitCanonicalPath,
} from "./path-access-model.ts";

export type PathAccessSubjectsProps = {
  subjects: readonly ApprovalPathSubject[];
  rungs: readonly number[];
  disabled?: boolean;
  onSelectRung: (subjectIndex: number, rung: number) => void;
};

export function PathAccessSubjects(props: PathAccessSubjectsProps) {
  const copy = APPROVALS_COPY.card.pathAccess;
  return (
    <div class="den-approval-path-list" data-testid="approval-path-subjects">
      <For each={props.subjects}>
        {(subject, index) => (
          <PathAccessRow
            subject={subject}
            index={index()}
            showAccessLabel={props.subjects.length > 1}
            rung={props.rungs[index()] ?? 0}
            disabled={props.disabled}
            exactNote={subject.folder ? copy.exactFolderNote : copy.exactNote}
            allowLabel={copy.allowLabel}
            widerLabel={copy.wider}
            narrowerLabel={copy.narrower}
            requestedAsLabel={copy.requestedAs}
            onSelectRung={(rung) => props.onSelectRung(index(), rung)}
          />
        )}
      </For>
    </div>
  );
}

function PathAccessRow(props: {
  subject: ApprovalPathSubject;
  index: number;
  showAccessLabel: boolean;
  rung: number;
  disabled?: boolean;
  exactNote: string;
  allowLabel: string;
  widerLabel: string;
  narrowerLabel: string;
  requestedAsLabel: string;
  onSelectRung: (rung: number) => void;
}) {
  const [boxEl, setBoxEl] = createSignal<HTMLDivElement | undefined>(undefined);
  const segments = createMemo(() => splitCanonicalPath(props.subject.path));
  const lastIndex = () => Math.max(0, segments().length - 1);
  const maxRung = () => lastIndex();
  const pickIndex = () =>
    props.subject.exact ? lastIndex() : rungToSegmentIndex(segments(), props.rung);
  const scopeWords = createMemo(() =>
    pathScopeWords(props.subject, props.subject.exact ? 0 : props.rung),
  );
  const showRequested = () =>
    Boolean(props.subject.requested && props.subject.requested !== props.subject.path);

  const scrollChosenIntoView = (el: HTMLDivElement, idx: number) => {
    const chosen = el.querySelector<HTMLButtonElement>(`[data-seg="${idx}"]`);
    if (!chosen) return;
    const elRect = el.getBoundingClientRect();
    const chosenRect = chosen.getBoundingClientRect();
    if (elRect.height <= 0 || chosenRect.height <= 0) {
      const target = Math.max(0, chosen.offsetTop - el.clientHeight / 2 + chosen.offsetHeight / 2);
      el.scrollTop = target;
      return;
    }
    const deltaTop = chosenRect.top - elRect.top;
    const target = el.scrollTop + deltaTop - (el.clientHeight - chosenRect.height) / 2;
    el.scrollTop = Math.max(0, Math.min(Math.max(0, el.scrollHeight - el.clientHeight), target));
  };

  createEffect(
    () => [boxEl(), pickIndex()] as const,
    ([el, idx]) => {
      if (!el) return;
      scrollChosenIntoView(el, idx);
      let raf2 = 0;
      const raf1 =
        typeof requestAnimationFrame === "function"
          ? requestAnimationFrame(() => {
              scrollChosenIntoView(el, idx);
              raf2 = requestAnimationFrame(() => scrollChosenIntoView(el, idx));
            })
          : 0;
      let observer: ResizeObserver | undefined;
      if (typeof ResizeObserver !== "undefined") {
        observer = new ResizeObserver(() => scrollChosenIntoView(el, idx));
        observer.observe(el);
      }
      return () => {
        if (raf1 && typeof cancelAnimationFrame === "function") cancelAnimationFrame(raf1);
        if (raf2 && typeof cancelAnimationFrame === "function") cancelAnimationFrame(raf2);
        observer?.disconnect();
      };
    },
  );

  return (
    <div class="den-approval-path-row" data-testid={`approval-path-subject-${props.index}`}>
      <Show when={props.showAccessLabel}>
        <span class="den-approval-path-access">
          {props.subject.access === "read" ? "Read" : "Write"}
        </span>
      </Show>
      <div
        ref={setBoxEl}
        class="den-approval-card-command den-approval-path-ladder"
        role="group"
        aria-label="Path"
        data-testid={`approval-path-ladder-${props.index}`}
      >
        <For each={segments()}>
          {(_, segIndex) => {
            const fullPath = () => joinPathSegments(segments(), segIndex());
            const inGrant = () => segIndex() <= pickIndex();
            const isPicked = () => segIndex() === pickIndex();
            const isLocked = () => Boolean(props.subject.exact && segIndex() !== lastIndex());
            const rungForSeg = () => segmentIndexToRung(segments(), segIndex());
            const label = () => segmentButtonLabel(segments(), segIndex(), Boolean(props.subject.folder));
            return (
              <button
                type="button"
                class={[
                  "den-approval-path-seg",
                  inGrant() ? "den-approval-path-seg--in" : "den-approval-path-seg--out",
                  isPicked() ? "den-approval-path-seg--pick" : "",
                  isLocked() ? "den-approval-path-seg--locked" : "",
                ]}
                data-path-index={props.index}
                data-seg={segIndex()}
                data-rung={rungForSeg()}
                aria-label={fullPath()}
                aria-pressed={isPicked() ? "true" : "false"}
                data-tip={fullPath()}
                disabled={props.disabled || isLocked()}
                onClick={() => props.onSelectRung(rungForSeg())}
              >
                {label()}
              </button>
            );
          }}
        </For>
      </div>
      <Show when={showRequested()}>
        <p class="den-approval-path-alias" data-testid={`approval-path-requested-${props.index}`}>
          {props.requestedAsLabel} <code>{props.subject.requested}</code>
        </p>
      </Show>
      <div class="den-approval-path-allow" data-testid={`approval-path-allow-${props.index}`}>
        <span class="den-approval-path-allow-label">{props.allowLabel}</span>
        <span
          class="den-approval-path-scope-now"
          data-testid={`approval-path-scope-${props.index}`}
        >
          {scopeWords()}
        </span>
        <Show
          when={!props.subject.exact}
          fallback={
            <span class="den-approval-path-note" data-testid={`approval-path-exact-note-${props.index}`}>
              {props.exactNote}
            </span>
          }
        >
          <span class="den-approval-path-steps">
            <DenButton
              variant="secondary"
              compact
              class="den-approval-path-step"
              data-testid={`approval-path-wider-${props.index}`}
              aria-keyshortcuts="Alt+ArrowUp"
              disabled={props.disabled || props.rung >= maxRung()}
              onClick={() => props.onSelectRung(Math.min(maxRung(), props.rung + 1))}
            >
              {props.widerLabel}
            </DenButton>
            <DenButton
              variant="secondary"
              compact
              class="den-approval-path-step"
              data-testid={`approval-path-narrower-${props.index}`}
              aria-keyshortcuts="Alt+ArrowDown"
              disabled={props.disabled || props.rung <= 0}
              onClick={() => props.onSelectRung(Math.max(0, props.rung - 1))}
            >
              {props.narrowerLabel}
            </DenButton>
          </span>
        </Show>
      </div>
    </div>
  );
}
