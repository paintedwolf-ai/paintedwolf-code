import { createMemo, createSignal, createEffect } from "solid-js";
import type { ApprovalOption } from "../../api/types.ts";
import { APPROVALS_COPY } from "../../settings/security/approvals-copy.ts";
import { assignApprovalSlots, optionForAssignedSlot } from "../../chat/checkpoint/approval-slots.ts";
import { presenceAvailable } from "../../platform/presence.ts";
import { chatUnlocked } from "../../chat/vault/chat-vault-store.ts";
import type { ApprovalCardProps } from "./approval-card-types.ts";
import {
  pathPrimaryButtonLabel,
  pathSubjectsSummary,
  splitCanonicalPath,
} from "./path-access-model.ts";
import { APPROVAL_OPTION_KIND, APPROVAL_OPTION_RUNG } from "../../api/vocab.generated.ts";

export function useToolApprovalChoices(props: ApprovalCardProps) {
  const copy = APPROVALS_COPY.card;
  const plan = () => props.checkpoint.tool_approval?.plan;
  const pathSubjects = createMemo(() => plan()?.path_subjects ?? []);
  const [chosenRungs, setChosenRungs] = createSignal<number[]>([]);
  createEffect(() => plan()?.id, () => {
    setChosenRungs([]);
  });

  const pathRungs = createMemo(() => {
    const subjects = pathSubjects();
    if (subjects.length === 0) return [];
    const current = chosenRungs();
    return subjects.map((subject, index) => {
      if (subject.exact) return 0;
      const maxRung = Math.max(0, splitCanonicalPath(subject.path).length - 1);
      const raw = current[index] ?? 0;
      return Math.max(0, Math.min(maxRung, Math.trunc(raw)));
    });
  });

  const setPathRung = (subjectIndex: number, rung: number) => {
    const subjects = pathSubjects();
    const subject = subjects[subjectIndex];
    if (!subject || subject.exact) return;
    const maxRung = Math.max(0, splitCanonicalPath(subject.path).length - 1);
    const clamped = Math.max(0, Math.min(maxRung, Math.trunc(rung)));
    const next = pathRungs().slice();
    next[subjectIndex] = clamped;
    setChosenRungs(next);
  };

  const stepPathRungs = (delta: number) => {
    const subjects = pathSubjects();
    if (subjects.length === 0) return;
    const current = pathRungs();
    let changed = false;
    const next = subjects.map((subject, index) => {
      if (subject.exact) return 0;
      const maxRung = Math.max(0, splitCanonicalPath(subject.path).length - 1);
      const cur = current[index] ?? 0;
      const stepped = Math.max(0, Math.min(maxRung, cur + delta));
      if (stepped !== cur) changed = true;
      return stepped;
    });
    if (changed) setChosenRungs(next);
  };

  const options = createMemo(() => plan()?.options ?? []);
  const recommended = createMemo(() => {
    const id = plan()?.recommended_option_id;
    return options().find((option) => option.id === id);
  });
  const held = () => plan()?.held_release;
  // Approving a held send while the chat is locked needs the desktop shell
  // to confirm the person.
  const heldBlocked = (option?: { decision_action: string }) =>
    !!held() && option?.decision_action === "approve" && !presenceAvailable() &&
    !chatUnlocked(held()?.chat_session_id);
  const heldReaders = createMemo(() => {
    const kinds = new Set((held()?.recipients ?? []).map((recipient) => recipient.kind));
    return [...kinds].map((kind) => copy.held.reader[kind]);
  });
  const recommendedDisabled = () => recommended()?.disabled === true || heldBlocked(recommended());
  const alternatives = createMemo(() =>
    options().filter((option) => option.id !== recommended()?.id),
  );
  const optionSlots = createMemo(() => assignApprovalSlots(options(), recommended()?.id));
  const grantMenuNote = createMemo(() => {
    if (pathSubjects().length > 0) return copy.pathAccess.sharedGrantNote;
    const reaskWhen = recommended()?.reask_when;
    return reaskWhen ? copy.grantMenu.reask(reaskWhen) : undefined;
  });
  const optionMeta = (option: ApprovalOption): string => {
    const subjects = pathSubjects();
    if (subjects.length === 0 || option.kind === APPROVAL_OPTION_KIND.QUIET) {
      return option.coverage;
    }
    const summary = pathSubjectsSummary(subjects, pathRungs());
    return option.rung === APPROVAL_OPTION_RUNG.DEVICE ? `${summary}, in any project` : summary;
  };
  const primaryLabel = createMemo(() => {
    const option = recommended();
    if (!option) return copy.allow;
    const subjects = pathSubjects();
    if (subjects.length === 0) return option.title;
    return pathPrimaryButtonLabel(subjects, pathRungs(), option.title, option.rung);
  });
  const pickSlot = (slot: number) => {
    const option = optionForAssignedSlot(options(), optionSlots(), slot);
    if (option) selectOption(option.id);
  };
  const faceMeta = createMemo(() => {
    const option = recommended();
    if (!option) return undefined;
    return copy.faceMeta(optionMeta(option), option.expires_when);
  });
  const selectOption = (id: string) => {
    const option = options().find((candidate) => candidate.id === id);
    if (!option || option.disabled || heldBlocked(option)) return;
    if (pathSubjects().length > 0) {
      props.onToolApproval("approve", { optionId: option.id, pathRungs: pathRungs() });
      return;
    }
    props.onToolApproval("approve", { optionId: option.id });
  };

  return {
    pathSubjects,
    pathRungs,
    setPathRung,
    stepPathRungs,
    recommended,
    held,
    heldBlocked,
    heldReaders,
    recommendedDisabled,
    alternatives,
    optionSlots,
    grantMenuNote,
    optionMeta,
    primaryLabel,
    pickSlot,
    faceMeta,
    selectOption,
  };
}
