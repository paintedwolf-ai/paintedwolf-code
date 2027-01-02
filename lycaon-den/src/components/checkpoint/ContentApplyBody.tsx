import { GrantMenu } from "./GrantMenu.tsx";
import { For, Show, createSignal, untrack } from "solid-js";
import type { ContentReviewSkipDuration } from "../../api/types.ts";
import { CONTENT_REVIEW_SKIP_DURATION } from "../../api/vocab.generated.ts";
import { APPROVALS_COPY } from "../../settings/security/approvals-copy.ts";
import { formatBytes } from "../../format/format-bytes.ts";
import { DenButton } from "../primitives/DenButton.tsx";
import { DenCheckboxControl } from "../primitives/DenCheckbox.tsx";
import { openFilesSurface } from "../../platform/navigation/open-files-surface.ts";
import { resolveSourceRequest } from "../../platform/navigation/open-source.ts";
import { ActionsZone, approvalKeyHandler, RedirectRail, ShellCard, ShellHeader, ShellScroll, useApprovalCollapse } from "./ApprovalShell.tsx";
import { restoresVersion } from "../../chat/checkpoint/approval-display.ts";
import { checkpointRowLabel, contentApplyAction } from "./checkpoint-row-label.ts";
import type { ApprovalCardProps } from "./approval-card-types.ts";

const fileSize = (bytes: number) => formatBytes(bytes) || "0 B";

export function ContentApplyBody(props: ApprovalCardProps) {
  const copy = APPROVALS_COPY.card;
  const payload = () => props.checkpoint.content_apply;
  const collapse = useApprovalCollapse(props);
  const [skipOpen, setSkipOpen] = createSignal(false);
  const hunks = () => payload()?.hunks ?? [];
  let selection = untrack(() => new Set(hunks().map((hunk) => hunk.id)), false);
  const [selectedHunks, setSelectedHunks] = createSignal<ReadonlySet<string>>(selection);

  const requiredBy = () => {
    const workflow = payload()?.workflow;
    return workflow ? copy.requiredBy(workflow) : undefined;
  };
  // A skip answers the review rules, not a workflow's own review.
  const canSkip = () => Boolean(props.onSkipReviewPath) && !payload()?.workflow;
  const skipMeta: Record<ContentReviewSkipDuration, { title: string; meta: string }> = {
    [CONTENT_REVIEW_SKIP_DURATION.DAY]: { title: copy.grantMenu.skipDay, meta: copy.grantMenu.skipDayMeta },
    [CONTENT_REVIEW_SKIP_DURATION.ALWAYS]: { title: copy.grantMenu.skipAlways, meta: copy.grantMenu.skipAlwaysMeta },
  };
  const skipDurations: readonly ContentReviewSkipDuration[] = Object.values(CONTENT_REVIEW_SKIP_DURATION);

  const wholeOnly = () => payload()?.uncompared !== undefined;
  const hasHunks = () => hunks().length > 0;
  const idsForSelection = (ids: ReadonlySet<string>) => hunks().filter((hunk) => ids.has(hunk.id)).map((hunk) => hunk.id);
  const selectedCount = () => idsForSelection(selectedHunks()).length;

  const approve = () => {
    if (wholeOnly()) {
      props.onContentApply({ decision: "approve" });
      return;
    }
    const ids = idsForSelection(selection);
    if (ids.length === 0) return;
    if (ids.length < hunks().length) {
      props.onContentApply({ decision: "approve_partial", approvedHunks: ids });
    } else {
      props.onContentApply({ decision: "approve" });
    }
  };

  const no = (withGuidance: boolean) =>
    props.onContentApply({ decision: "reject", withGuidance });

  const openInFiles = () => {
    const p = payload();
    const projectId = props.projectId?.trim();
    const path = p?.path?.trim();
    if (!p || !projectId || !path) return;
    const resolved = resolveSourceRequest({
      projectId,
      path,
      intent: "transient",
    });
    const rootId = resolved.status === "resolved" ? resolved.request.rootId : "";
    openFilesSurface({
      kind: "file-change-preview",
      projectId,
      rootId,
      path,
      before: p.before ?? null,
      after: p.after,
      previewId: `${props.checkpoint.checkpointId}:${path}`,
      title: "Proposed file change",
      detail: path,
    });
  };

  const onCardKeyDown = approvalKeyHandler({
    enabled: () =>
      !props.resolving && !collapse.minimized() && (wholeOnly() || idsForSelection(selection).length > 0),
    onPrimary: approve,
    onNo: () => no(false),
    get onGrantMenu() { return canSkip() ? () => setSkipOpen(true) : undefined; },
  });

  return (
    <ShellCard
      testid="content-apply-card"
      cardId={props.checkpoint.checkpointId}
      onKeyDown={onCardKeyDown}
      projectId={props.projectId}
      sessionId={props.sessionId ?? props.checkpoint.sessionId}
      inert={props.inert}
      decisionNotice={props.decisionNotice}
      collapse={collapse}
      peek={checkpointRowLabel(props.checkpoint)}
      header={
        <ShellHeader
          state={restoresVersion(payload()?.tool) ? copy.state.needsApproval : copy.state.editReview}
          action={contentApplyAction(payload()?.tool)}
          reasonChip={requiredBy()}
          reasonChipTestid="content-apply-workflow"
          chip={payload()?.tool}
          path={payload()?.path}
        />
      }
    >
      <ShellScroll>
      <div class="den-approval-card-diff-zone">
        <div class="den-approval-card-diff-toolbar">
          <Show when={props.projectId && payload()?.path && !payload()?.uncompared}>
            <DenButton
              variant="ghost"
              compact
              data-testid="content-apply-review-in-files"
              onClick={openInFiles}
            >
              {copy.viewDiff}
            </DenButton>
          </Show>
          <span class="den-approval-card-actions-spacer" />
          <Show when={hasHunks()}>
            <span class="den-settings-hint">
              {selectedCount()} of {hunks().length} hunks
            </span>
          </Show>
        </div>
        <Show when={payload()?.uncompared}>{(change) => {
          const sizeText = () => {
            const before = change().before_bytes;
            return copy.sizeChange(
              before === undefined ? undefined : fileSize(before),
              fileSize(change().after_bytes),
            );
          };
          return (
            <p class="den-settings-hint" data-testid="content-apply-uncompared">
              {copy.uncompared[change().reason]} {sizeText()}
            </p>
          );
        }}</Show>
        <Show when={hasHunks()}>
          <ul class="den-checkpoint-card-hunks" data-testid="content-apply-hunks">
            <For each={hunks()}>{(hunk, index) => (
              <li>
                <label>
                  <DenCheckboxControl
                    checked={selectedHunks().has(hunk.id)}
                    onChange={(e) => {
                      selection = new Set(selection);
                      if (e.currentTarget.checked) selection.add(hunk.id);
                      else selection.delete(hunk.id);
                      setSelectedHunks(selection);
                    }}
                  />
                  {hunk.path} · Hunk {index() + 1}
                </label>
              </li>
            )}</For>
          </ul>
        </Show>
      </div>
      </ShellScroll>

      <ActionsZone
        sessionId={props.sessionId}
        resolving={props.resolving}
        no={{
          label: copy.no,
          onNo: no,
          testid: "content-apply-no",
        }}
        middle={
          <Show when={canSkip()}>
            <GrantMenu
              face={{ title: copy.grantMenu.applyAndSkip }}
              items={skipDurations.map((id) => ({ id, ...skipMeta[id] }))}
              disabled={props.resolving}
              open={skipOpen()}
              onOpenChange={setSkipOpen}
              onPick={(mode) => {
                const duration = skipDurations.find((d) => d === mode);
                if (duration) props.onSkipReviewPath?.(duration);
              }}
              testid="content-apply-skip-face"
            />
          </Show>
        }
        primary={{
          label: copy.apply,
          onPrimary: approve,
          disabled: !wholeOnly() && selectedCount() === 0,
          testid: "content-apply-approve",
        }}
      />
      <RedirectRail sessionId={props.sessionId} />
    </ShellCard>
  );
}
