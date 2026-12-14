import { GrantMenu } from "./GrantMenu.tsx";
import { IgnoreSecretDialog } from "../source/secrets/IgnoreSecretDialog.tsx";
import { ShowLatest } from "../primitives/ShowLatest.tsx";
import { For, Show, createMemo, createSignal, createEffect } from "solid-js";
import type {
  ApprovalSecretDestinationKind,
  ApprovalSecretRecipient,
  ApprovalTarget,
} from "../../api/types.ts";
import { approvalArgsPreview, approvalCausingCommand } from "../../chat/checkpoint/approval-display.ts";
import { APPROVALS_COPY } from "../../settings/security/approvals-copy.ts";
import { DenButton } from "../primitives/DenButton.tsx";
import { PathAccessSubjects } from "./PathAccessSubjects.tsx";
import { openSourceLocation } from "../../platform/navigation/open-source.ts";
import { openRunningStage } from "../../platform/navigation/open-running.ts";
import { openChatDestination } from "../../chat/composer/chat-destination.ts";
import { openSessionFromNotification } from "../../notifications/notification-open.ts";
import { revealApprovalOrigin } from "../../chat/checkpoint/approval-reveal.ts";
import { approvalSlot } from "../../chat/checkpoint/approval-slots.ts";
import { ActionsZone, approvalKeyHandler, ContextZone, RedirectRail, ShellCard, ShellHeader, ShellScroll, SubjectBlock, SubjectFact, SubjectLocation, SubjectTargets, useApprovalCollapse } from "./ApprovalShell.tsx";
import { ApprovalContentLink } from "./ApprovalContentLink.tsx";
import { ApprovalFileChanges } from "./ApprovalFileChanges.tsx";
import { checkpointRowLabel } from "./checkpoint-row-label.ts";
import { approvalWaitLabel } from "../../chat/checkpoint/approval-wait.ts";
import { presenceAvailable } from "../../platform/presence.ts";
import { chatUnlocked } from "../../chat/vault/chat-vault-store.ts";
import type { ApprovalCardProps } from "./approval-card-types.ts";
import { effectiveConsequence, useHighRisk } from "./approval-consequence.ts";
import { useToolApprovalChoices } from "./tool-approval-choices.ts";
import { approvalEvidenceRows } from "./approval-evidence.ts";
import { formatLocalPortTarget } from "./local-port-format.ts";
import { APPROVAL_SECRET_ORIGIN_KIND, APPROVAL_SUBJECT_KIND } from "../../api/vocab.generated.ts";

function approvalLocationRows(loc: {
  destination: string;
  destination_kind?: ApprovalSecretDestinationKind;
  recipients: readonly ApprovalSecretRecipient[];
}): { label: string; kind?: ApprovalSecretDestinationKind }[] {
  const rows: { label: string; kind?: ApprovalSecretDestinationKind }[] = [
    { label: loc.destination, kind: loc.destination_kind },
  ];
  const seen = new Set<string>([`${loc.destination_kind ?? ""}\0${loc.destination.trim()}`]);
  for (const recipient of loc.recipients) {
    const label = recipient.label.trim();
    const key = `${recipient.kind ?? ""}\0${label}`;
    if (!label || seen.has(key)) continue;
    seen.add(key);
    rows.push({ label, kind: recipient.kind });
  }
  return rows;
}

export function ToolApprovalBody(props: ApprovalCardProps) {
  const [ignoreOpen, setIgnoreOpen] = createSignal(false);
  const [ignoreSaved, setIgnoreSaved] = createSignal(false);
  createEffect(() => props.checkpoint.checkpointId, () => {
    setIgnoreOpen(false);
    setIgnoreSaved(false);
  }, { defer: true });
  const copy = APPROVALS_COPY.card;
  const payload = () => props.checkpoint.tool_approval;
  const plan = () => payload()?.plan;
  const presentation = () => plan()?.presentation;
  const elevatedTip = createMemo(() => {
    const effects = plan()?.elevated_effects;
    return effects?.length ? copy.elevated.tooltip(effects) : undefined;
  });
  const ignoreReview = createMemo(() => {
    const client = props.client;
    const projectId = props.projectId;
    const candidateId = presentation()?.ignore_candidate_id;
    return client && projectId && candidateId ? { client, projectId, candidateId } : null;
  });
  const { highRisk, consequenceText, impactText, labelId, impactId, describedBy } =
    useHighRisk(
      () => effectiveConsequence(payload()),
      () => presentation()?.impact ?? "",
    );
  const collapse = useApprovalCollapse(props);
  const [optionsOpen, setOptionsOpen] = createSignal(false);

  const targets = createMemo(() => plan()?.subject.targets ?? []);
  const secretShape = createMemo(() => {
    if (plan()?.subject.kind !== APPROVAL_SUBJECT_KIND.SECRET) return "";
    const shape = targets()[0]?.details?.generic_shape;
    return typeof shape === "string" ? shape.trim() : "";
  });
  const causingCommand = createMemo(() => approvalCausingCommand(payload()));
  const location = createMemo(() => {
    const loc = presentation()?.location;
    const origin = loc?.origin?.trim() ?? "";
    const destination = loc?.destination?.trim() ?? "";
    if (!origin || !destination) return undefined;
    const kind = loc?.origin_kind;
    if (kind !== APPROVAL_SECRET_ORIGIN_KIND.FILE && kind !== "field") return undefined;
    return {
      origin,
      destination,
      originKind: kind,
      destination_kind: loc?.destination_kind,
      recipients: loc?.recipients ?? [],
      secretNames: loc?.secret_names ?? [],
      path: loc?.path?.trim() ?? "",
      line: loc?.line,
      revealToolCallId: loc?.reveal_tool_call_id?.trim() ?? "",
    };
  });
  const displayedTargets = createMemo(() => {
    const kind = plan()?.subject.kind;
    if (kind === APPROVAL_SUBJECT_KIND.LOCAL_PORT) {
      return targets().map((target) => ({ ...target, label: formatLocalPortTarget(target) }));
    }
    if (kind !== APPROVAL_SUBJECT_KIND.ACTION_SET || !location()?.secretNames.length) return targets();
    return targets().filter((target) => target.kind !== "secret");
  });
  const showInChat = (toolCallId: string) => {
    const id = toolCallId.trim();
    if (!id) return;
    if (props.onShowInChat) props.onShowInChat(id);
    else revealApprovalOrigin({ toolCallId: id, sessionId: props.sessionId ?? "" });
  };
  const onLocationOrigin = () => {
    const loc = location();
    if (!loc) return;
    if (loc.originKind === "file" && loc.path && props.projectId) {
      void openSourceLocation({
        projectId: props.projectId,
        path: loc.path,
        line: loc.line,
        intent: "permanent",
      });
      return;
    }
    if (loc.revealToolCallId) showInChat(loc.revealToolCallId);
  };
  const { pathSubjects, pathRungs, setPathRung, stepPathRungs, recommended, held, heldBlocked, heldReaders, recommendedDisabled, alternatives, grantMenuNote, optionMeta, primaryLabel, pickSlot, faceMeta, selectOption } = useToolApprovalChoices(props);
  const [nowMs, setNowMs] = createSignal(Date.now());
  createEffect(() => true, () => {
    const tick = setInterval(() => setNowMs(Date.now()), 30_000);
    return () => clearInterval(tick);
  });
  const waitLabel = createMemo(() => approvalWaitLabel(props.checkpoint.issuedAt, nowMs()));
  const packageIdentityFacts = (target: ApprovalTarget) => {
    const detail = target.details ?? {};
    const status = typeof detail.identity_status === "string"
      ? detail.identity_status
      : "unavailable";
    let identity: string = copy.packageIdentity.unavailable;
    if (status === "resolved") identity = copy.packageIdentity.resolved;
    else if (status === "not_found") identity = copy.packageIdentity.notFound;
    else if (status === "unsupported") identity = copy.packageIdentity.unsupported;
    const facts: string[] = [identity];
    if (typeof detail.age_days === "number" && detail.age_days >= 0) {
      facts.push(detail.age_days === 0
        ? copy.packageIdentity.publishedToday
        : copy.packageIdentity.publishedDaysAgo(detail.age_days));
    }
    if (detail.verified_attestation === true) {
      facts.push(copy.packageIdentity.verifiedSource);
    }
    return facts.join(" · ");
  };
  const allowedHosts = (target: ApprovalTarget) =>
    (Array.isArray(target.details?.allowed_hosts)
      ? target.details.allowed_hosts
          .filter((value): value is string => typeof value === "string")
          .map((value) => value.trim())
          .filter(Boolean)
      : []
    ).sort();
  const approvedReadPaths = (target: ApprovalTarget) =>
    (Array.isArray(target.details?.approved_read_paths)
      ? target.details.approved_read_paths.filter(
          (value): value is string => typeof value === "string" && value.trim().length > 0,
        )
      : []
    ).sort();
  // Equal host facts share one boundary description.
  const sharedRegistryHosts = createMemo(() => {
    if (plan()?.subject.kind !== APPROVAL_SUBJECT_KIND.PACKAGE_SET) return undefined;
    const members = targets();
    const [first] = members;
    if (!first || members.length < 2) return undefined;
    const keys = new Set(members.map((t) => JSON.stringify([allowedHosts(t), approvedReadPaths(t)])));
    return keys.size === 1 ? allowedHosts(first) : undefined;
  });
  const sharedPackageBoundary = createMemo(() => {
    const hosts = sharedRegistryHosts();
    const first = targets()[0];
    return hosts && first ? copy.packageIdentity.executionBoundary(hosts, approvedReadPaths(first)) : undefined;
  });
  const targetPreview = (target: ApprovalTarget) => {
    if (plan()?.subject.kind === APPROVAL_SUBJECT_KIND.PACKAGE_SET) {
      const facts = packageIdentityFacts(target);
      return sharedRegistryHosts()
        ? facts
        : `${facts}\n${copy.packageIdentity.executionBoundary(allowedHosts(target), approvedReadPaths(target))}`;
    }
    const args = target.details?.args;
    return args && typeof args === "object" && !Array.isArray(args)
      ? approvalArgsPreview(args as Record<string, unknown>)
      : "";
  };
  const directIPDeclaration = createMemo(() => {
    if (plan()?.subject.kind !== APPROVAL_SUBJECT_KIND.DIRECT_IP) return undefined;
    const raw = targets()[0]?.details?.declared_destinations;
    return Array.isArray(raw)
      ? raw
          .filter((value): value is string => typeof value === "string")
          .map((value) => value.trim())
          .filter(Boolean)
      : [];
  });
  const socketResolutions = createMemo(() => {
    if (plan()?.subject.kind !== APPROVAL_SUBJECT_KIND.SOCKET_SET) return [];
    return targets().flatMap((target) => {
      const resolved = target.details?.resolved_path;
      if (typeof resolved !== "string" || !resolved.trim()) return [];
      return [resolved.trim()];
    });
  });
  const agent = createMemo(() => {
    const p = payload();
    if (!p || (!p.ai_rationale?.trim() && !p.ai_rationale_pending)) return undefined;
    return {
      text: p.ai_rationale,
      pending: p.ai_rationale_pending,
      onceKey: p.ai_rationale_evidence_ref?.record_id ?? props.checkpoint.checkpointId,
      evidence: p.ai_rationale_evidence_ref,
    };
  });
  const detailRows = createMemo(() => approvalEvidenceRows(plan(), directIPDeclaration(), socketResolutions()));
  const otherSessionHolders = createMemo(() => {
    const seen = new Set<string>();
    const currentSessionId = (props.sessionId ?? props.checkpoint.sessionId ?? "").trim();
    const out: Array<{ sessionId: string; sessionTitle: string; projectId: string; projectName: string }> = [];
    for (const target of targets()) {
      const holders = target.details?.holders;
      if (!Array.isArray(holders)) continue;
      for (const raw of holders) {
        if (!raw || typeof raw !== "object") continue;
        const record = raw as Record<string, unknown>;
        const kind = typeof record.kind === "string" ? record.kind.trim() : "";
        const sessionId = typeof record.session_id === "string" ? record.session_id.trim() : "";
        if (!sessionId || seen.has(sessionId)) continue;
        if (kind !== "other_session" && sessionId === currentSessionId) continue;
        seen.add(sessionId);
        out.push({
          sessionId,
          sessionTitle: typeof record.session_title === "string" ? record.session_title.trim() : "",
          projectId: typeof record.project_id === "string" ? record.project_id.trim() : "",
          projectName: typeof record.project_name === "string" ? record.project_name.trim() : "",
        });
      }
    }
    return out;
  });
  const openHolderChat = (holder: { sessionId: string; projectId: string }) => {
    if (holder.projectId) {
      void openChatDestination({
        projectId: holder.projectId,
        sessionId: holder.sessionId,
      });
      return;
    }
    openSessionFromNotification(holder.sessionId);
  };
  const hasProjectBackgroundHolder = createMemo(() => {
    const currentProjectId = (props.projectId ?? "").trim();
    for (const target of targets()) {
      const holders = target.details?.holders;
      if (!Array.isArray(holders)) continue;
      for (const raw of holders) {
        if (!raw || typeof raw !== "object") continue;
        const record = raw as Record<string, unknown>;
        if (record.background !== true) continue;
        const holderProjectId =
          typeof record.project_id === "string" ? record.project_id.trim() : "";
        if (
          !holderProjectId ||
          !currentProjectId ||
          holderProjectId === currentProjectId
        ) {
          return true;
        }
      }
    }
    return false;
  });

  const joinedWaiterCount = createMemo(() => {
    const count = payload()?.joined_count;
    return typeof count === "number" && count > 1 ? count : 0;
  });

  const repeatBlock = createMemo(() => {
    const repeat = payload()?.repeat;
    if (!repeat || (repeat.count <= 1 && (repeat.asks ?? 0) <= 1)) return undefined;
    return repeat;
  });

  const baseCardKeyDown = approvalKeyHandler({
    enabled: () =>
      !props.resolving && !collapse.minimized() && Boolean(recommended()),
    onPrimary: () => {
      const option = recommended();
      if (option && !option.disabled) selectOption(option.id);
    },
    onNo: () => props.onToolApproval("reject", { withGuidance: false }),
    get onGrantMenu() {
      return alternatives().length > 0 ? () => setOptionsOpen(true) : undefined;
    },
    onSlot: pickSlot,
  });

  const onCardKeyDown = (event: KeyboardEvent) => {
    if (
      !props.resolving &&
      !collapse.minimized() &&
      pathSubjects().length > 0 &&
      event.altKey &&
      !event.ctrlKey &&
      !event.metaKey &&
      (event.key === "ArrowUp" || event.key === "ArrowDown")
    ) {
      event.preventDefault();
      stepPathRungs(event.key === "ArrowUp" ? 1 : -1);
      return;
    }
    baseCardKeyDown(event);
  };

  return (
    <ShellCard
      testid="tool-approval-card"
      cardId={props.checkpoint.checkpointId}
      onKeyDown={onCardKeyDown}
      projectId={props.projectId}
      sessionId={props.sessionId ?? props.checkpoint.sessionId}
      highRisk={highRisk()}
      elevatedTip={elevatedTip()}
      describedBy={describedBy()}
      inert={props.inert}
      decisionNotice={props.decisionNotice}
      collapse={collapse}
      peek={checkpointRowLabel(props.checkpoint)}
      header={
        <ShellHeader
          state={copy.state.needsApproval}
          action={presentation()?.action ?? "Review action"}
          highRisk={highRisk()}
          highRiskLabelId={labelId}
          elevatedTip={elevatedTip()}
          chip={presentation()?.tool}
          chipTestid="approval-tool"
          wait={waitLabel()}
        />
      }
    >
      <ShellScroll>
      <div class="den-approval-card-body">
        <div data-zone="subject">
          <Show
            when={pathSubjects().length > 0}
            fallback={
              <Show
                when={
                  // Singleton sets still need previews.
                  displayedTargets().length > 1 || plan()?.subject.kind === APPROVAL_SUBJECT_KIND.ACTION_SET ||
                  plan()?.subject.kind === APPROVAL_SUBJECT_KIND.PACKAGE_SET
                }
                fallback={
                  <Show keyed when={displayedTargets()[0]}>
                    {(target) => (
                      <SubjectBlock text={target.label} testid="approval-subject" />
                    )}
                  </Show>
                }
              >
                <SubjectTargets
                  title={plan()?.subject.title ?? ""}
                  kind={plan()?.subject.kind}
                  targets={displayedTargets()}
                  preview={targetPreview}
                  sharedFact={sharedPackageBoundary()}
                />
              </Show>
            }
          >
            <PathAccessSubjects
              subjects={pathSubjects()}
              rungs={pathRungs()}
              disabled={props.resolving}
              onSelectRung={setPathRung}
            />
          </Show>
          <Show when={location()} keyed>
            {(loc) => (
              <>
                <Show when={loc.secretNames.length > 0}>
                  <SubjectFact
                    label={copy.protectedValuesLabel}
                    value={loc.secretNames.join(", ")}
                    testid="approval-secret-names"
                  />
                </Show>
                <For each={approvalLocationRows(loc)}>
                  {(row) => (
                    <SubjectLocation
                      destinationKind={row.kind}
                      origin={loc.origin}
                      destination={row.label}
                      originKind={loc.originKind}
                      onOrigin={onLocationOrigin}
                    />
                  )}
                </For>
              </>
            )}
          </Show>
          <Show when={secretShape()} keyed>
            {(shape) => (
              <SubjectFact
                label={copy.secretShapeLabel}
                value={shape}
                testid="approval-secret-shape"
              />
            )}
          </Show>
          <Show when={causingCommand()} keyed>
            {(command) => (
              <SubjectFact
                label={copy.causedByLabel}
                value={command}
                testid="approval-causing-command"
              />
            )}
          </Show>
        </div>

        <ApprovalFileChanges
          changes={presentation()?.file_changes}
          projectId={props.projectId}
          checkpointId={props.checkpoint.checkpointId}
        />

        <ContextZone
          lead={presentation()?.lead}
          impact={impactText()}
          impactTone={highRisk() ? "risk" : "standard"}
          impactId={impactId}
          impactTestid={
            consequenceText() ? "approval-high-risk-consequence" : "approval-impact"
          }
          note={presentation()?.option_note}
          noteTestid="approval-option-note"
          agent={agent()}
          detailRows={detailRows()}
          detailActions={<>
            <Show when={location()?.originKind === "file" && location()?.revealToolCallId}>
              <button type="button" class="den-approval-card-location-origin" data-testid="approval-show-in-chat"
                onClick={() => { const id = location()?.revealToolCallId; if (id) showInChat(id); }}>{copy.showInChat}</button>
            </Show>
            <For each={otherSessionHolders()}>
              {(holder) => (
                <button
                  type="button"
                  class="den-approval-card-location-origin"
                  data-testid="approval-open-holder-chat"
                  onClick={() => openHolderChat(holder)}
                >
                  {holder.sessionTitle ? `Open chat '${holder.sessionTitle}'` : `Open chat ${holder.sessionId}`}
                </button>
              )}
            </For>
            <Show when={hasProjectBackgroundHolder()}>
              <button
                type="button"
                class="den-approval-card-location-origin"
                data-testid="approval-open-running-pane"
                onClick={() => openRunningStage({ projectId: props.projectId })}
              >
                Open Running
              </button>
            </Show>
          </>}
        />

        <Show when={joinedWaiterCount()}>
          {(count) => (
            <p class="den-settings-hint" data-testid="approval-joined-waiters">
              {copy.identicalCallsWaiting(count())}
            </p>
          )}
        </Show>

        <ShowLatest when={repeatBlock()}>{repeat => <div class="den-approval-repeat" data-testid="approval-repeat">
          <p class="den-settings-hint">{copy.repeat.summary(Math.max(repeat().count, repeat().asks ?? 0))}</p>
          <ApprovalContentLink label="Repeated requests" pane="repeat" text={() => [
            copy.repeat.scopeNote, ...(repeat().subjects ?? []),
            repeat().subjects_truncated ? copy.repeat.truncated(1) : "",
            (repeat().suppressed_count ?? 0) > 0 ? copy.repeat.suppressed(repeat().suppressed_count ?? 0) : "",
          ].filter(Boolean).join("\n\n")} />
        </div>}</ShowLatest>
        <Show when={held()} keyed>{(release) => (
          <section class="den-approval-held" data-testid="approval-held-release" aria-label={copy.held.title}>
            <p class="den-approval-held-title">{copy.held.title}: {release.secrets.map((secret) => secret.name).join(", ")}</p>
            <For each={heldReaders()}>{(line) => <p class="den-settings-hint">{line}</p>}</For>
          </section>
        )}</Show>
      </div>
      </ShellScroll>

      <Show when={ignoreSaved()}><p class="den-settings-hint" role="status" data-testid="approval-ignore-saved">Project ignore saved. The held request still needs your decision.</p></Show>
      <Show when={ignoreReview()} keyed>{(review) => {
        const target = {
          projectId: review.projectId,
          value: async () => (await review.client.getSecretIgnoreCandidate(review.projectId, review.candidateId)).value,
        };
        return (
          <Show when={!ignoreSaved()}>
            <DenButton data-testid="ignore-this-value-in-this-project" variant="link" disabled={props.resolving} onClick={() => setIgnoreOpen(true)}>Ignore this value in this project…</DenButton>
            <Show when={ignoreOpen()}>
              <IgnoreSecretDialog
                client={review.client}
                target={target}
                onClose={() => setIgnoreOpen(false)} onSaved={() => setIgnoreSaved(true)}
              />
            </Show>
          </Show>
        );
      }}</Show>
      {/* What approving does stays beside the actions; it is one short line. */}
      <Show when={held()} keyed>{(release) => {
        const line = () => !presenceAvailable() ? copy.held.needsDesktop
          : chatUnlocked(release.chat_session_id) ? copy.held.unlocked : copy.held.confirm;
        return <p class="den-settings-hint den-approval-held-confirm" data-testid="approval-held-confirm" data-tip={line()} data-tip-when-clipped="">{line()}</p>;
      }}</Show>
      <ActionsZone
        sessionId={props.sessionId}
        resolving={props.resolving}
        no={{
          label: copy.no,
          onNo: (withGuidance) =>
            props.onToolApproval("reject", { withGuidance }),
          testid: "approval-no",
        }}
        middle={
          alternatives().length > 0 ? (
            <GrantMenu
              face={{ title: copy.otherOptions }}
              items={alternatives().map((option) => ({
                id: option.id,
                title: option.title,
                meta: optionMeta(option),
                group: option.group,
                slot: approvalSlot(option),
                disabled: option.disabled || heldBlocked(option),
                note: heldBlocked(option) ? copy.held.needsDesktop : option.note,
              }))}
              note={grantMenuNote()}
              disabled={props.resolving}
              open={optionsOpen()}
              onOpenChange={setOptionsOpen}
              onPick={selectOption}
            />
          ) : undefined
        }
        primary={{
          label: primaryLabel(),
          onPrimary: () => {
            const option = recommended();
            if (option && !option.disabled) selectOption(option.id);
          },
          disabled: !recommended() || recommendedDisabled(),
          title: recommendedDisabled()
            ? (heldBlocked(recommended()) ? copy.held.needsDesktop : recommended()?.note || presentation()?.option_note)
            : undefined,
          meta: faceMeta(),
          testid: "approval-approve-primary",
        }}
      />
      <RedirectRail sessionId={props.sessionId} />
    </ShellCard>
  );
}
