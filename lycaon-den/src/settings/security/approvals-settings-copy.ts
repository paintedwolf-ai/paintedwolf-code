import type {
  ApprovalEffect,
  ApprovalOverlayRejectedRow,
  ApprovalPosture,
  ApprovalRuleScope,
  DetectionPackRejectCode,
} from "../../api/types.ts";
import {
  APPROVAL_EFFECT,
  DETECTION_PACK_REJECT_CODE,
} from "../../api/vocab.generated.ts";

/** Per-action consequence copy lives in the registry. */

export interface PostureCard {
  id: ApprovalPosture;
  label: string;
  tagline: string;
}

export const APPROVAL_POSTURE_CARDS: readonly PostureCard[] = [
  {
    id: "light",
    label: "Light",
    tagline:
      "Run freely. Ask only when a credential is about to leave, a tool changed under you, a critical detection matches, or the work runs where nothing can observe it.",
  },
  {
    id: "balanced",
    label: "Balanced",
    tagline:
      "Light, plus high-risk detections, changes to your project's instructions, skills, prompts, and settings, paths outside your attached folders, sensitive locations, and destinations the agent chose rather than the ones your project configured.",
  },
  {
    id: "strict",
    label: "Strict",
    tagline:
      "Balanced, plus each new content or command host, MCP tools, sending content out after this chat has read a credential, and handing a secret the chat generated to its own processes and local services.",
  },
] as const;

export type ApprovalsSettingsTab = "ask" | "saved" | "detections";

const DETECTION_PACK_REJECT_REASON = {
  project_unknown_id: "No pack with this id is installed on this device.",
  project_fields_forbidden:
    "A project may only turn a pack on, so a row may set id and nothing else. Turning a pack off is a device decision.",
  project_unreadable:
    "The file could not be read, so every detection pack runs in this project until it is fixed.",
  duplicate_id: "This id appears more than once.",
  invalid_entry: "This row is not a valid pack entry.",
} as const satisfies Record<DetectionPackRejectCode, string>;

const APPROVAL_OVERLAY_REJECT_REASON = {
  project_unreadable:
    "The file could not be read, so this project uses Strict with approvals on until it is fixed.",
  project_fields_forbidden:
    "A project can only add asks. This part would have granted or loosened approval, so it was ignored.",
  invalid_entry: "This part is not valid, so it was ignored.",
} as const satisfies Record<ApprovalOverlayRejectedRow["code"], string>;

const MANAGED_RULE_EFFECT = { deny: "Block", ask: "Ask" } as const satisfies Record<ApprovalEffect, string>;

const MANAGED_RULE_SCOPE = { project: "Repository", device: "Device" } as const satisfies Record<ApprovalRuleScope, string>;

export const DETECTIONS_COPY = {
  tab: "Detections",
  intro:
    "A second layer over the sandbox. Detection packs recognize command patterns that are expensive or hard to undo — cloud deletes, credential changes, publishing — and ask before they run.",
  limits:
    "This layer is deliberately incomplete. It recognizes patterns we have written down; it will miss things it has never seen. The sandbox and approval level are what actually hold — a pack only ever adds a prompt, never removes one. You can allow and stop asking about one noisy rule for a day or for this chat from the approval card; that list lives under Saved approvals → Quieted.",
  levelNote:
    "Critical patterns raise a card or pause a connection at every approval level, including Light — a short list of things that cannot be undone or that change who has access. Balanced adds high, Strict adds medium. Lower levels are ignored.",
  egressNote:
    "One pack watches outbound connections instead of commands, so it catches calls made by scripts rather than by a CLI. Repeated connections to the same destination from one exact action share a decision; another destination or action asks independently, even for a host you already allowed.",
  approvalsOff: "Approvals are off, so a match raises no card.",
  packsHeading: "Packs",
  rulesLabel: (n: number) => (n === 1 ? "1 rule" : `${n} rules`),
  bundledBadge: "Built in",
  generatedBadge: "From public research",
  extensionBadge: "From an extension",
  deviceBadge: "Yours",
  providerHint: (packID: string) => `Provided by ${packID}`,
  egressBadge: "Holds connections",
  unsupportedBadge: "Inactive",
  unsupportedHint:
    "This rule uses something this version cannot evaluate, so it never runs.",
  emptyState: "No detection packs are installed.",
  loadError: "Could not load detection packs.",
  saveError: "Could not change that pack.",
  pickerError: "Could not open folder picker. Try again.",

  addPack: "Add pack…",
  addPackHint:
    "Choose a folder with pack.yaml and Sigma rules. A pack can only add approval prompts, never remove one.",
  addTitle: "Add detection pack",
  addFound: (label: string, n: number) =>
    `${label} — ${n === 1 ? "1 rule" : `${n} rules`}`,
  addInactiveHeading: "Will not run",
  addRehearsalHeading: "Did not do what it says",
  addRehearsalHint:
    "This pack's own fixtures.yaml declares what each rule catches and what it must leave alone. These cases came out the other way when we ran them. The pack still installs — a rule that misses only means no prompt.",
  addIgnoredHeading: "Not copied",
  addIgnoredHint:
    "Only pack.yaml, rules and fixtures are copied. Everything else here is left behind.",
  addConfirm: "Add pack",
  addReplace: "Replace existing pack",
  addReplaceHint:
    "A pack with this name is already installed. Adding will replace its rules.",
  addCancel: "Cancel",
  addError: "Could not read that folder.",

  alsoCovers: (names: readonly string[]) => `Also covers ${names.join(", ")}`,

  recentAsksBadge: (n: number) =>
    n === 1 ? "1 ask since the app started" : `${n} asks since the app started`,

  remove: "Remove",
  removeConfirm: (label: string) => `Remove ${label}? Its rules stop running.`,
  removeBundledHint: "Built-in packs can be turned off, but not removed",
  removeExtensionHint: (packID: string) =>
    `${packID} provides this pack. Turn it off here, or uninstall that extension under Extensions.`,
  removeError: "Could not remove that pack.",

  loadWarningsHeading: "Not running",
  loadWarningsHint:
    "These rules are part of the pack but are not matching anything right now.",

  editHint:
    "Packs you add are copied into your configuration folder. Edit them there and reopen this tab to pick up changes. Packs from an extension are updated by updating that extension.",

  rejectedHeading: "Detection packs not applied in this project",
  rejectedHint:
    "This project's detection-packs.yaml has parts we could not apply. Fix the file to change which packs run here.",
  rejectedRowLabel: (id: string, code: DetectionPackRejectCode) =>
    id || (code === DETECTION_PACK_REJECT_CODE.PROJECT_UNREADABLE ? "The whole file" : "A row with no id"),
  rejectedReason: (code: DetectionPackRejectCode): string =>
    Object.hasOwn(DETECTION_PACK_REJECT_REASON, code)
      ? DETECTION_PACK_REJECT_REASON[code]
      : "This row was not applied for a reason this version can’t show.",
} as const;

export const APPROVALS_SETTINGS_COPY = {
  title: "Approvals",
  intro:
    "Control when approval cards appear, and review bounded approval leases you chose on earlier cards.",
  tabAsk: "When we ask",
  tabSaved: "Saved approvals",
  tabDetections: DETECTIONS_COPY.tab,
  tabsAriaLabel: "Approvals sections",
  askIntro:
    "One global preference for how often approval cards appear. Active project and device leases live under Saved approvals.",
  approvalLevelHeading: "Approval level",
  offNotice: (savedLevel: string) =>
    `Approvals are off in advanced settings. ${savedLevel} remains saved and will apply when approvals are turned back on.`,
  projectOffNotice:
    "Approvals are off in device Settings. This project can restore its saved approval level without changing the device setting.",
  projectRestore: "Turn approvals on for this project",
  rejectedHeading: "Not applied in this project",
  rejectedHint:
    "This project's approvals.yaml has parts we could not apply. A project can only add asks, so a file or approval level we cannot read applies as Strict with approvals on. Fix the file to change this project's approvals here.",
  rejectedEntryLabel: (entry: string | undefined) => entry ?? "The whole file",
  rejectedReason: (code: ApprovalOverlayRejectedRow["code"]): string =>
    Object.hasOwn(APPROVAL_OVERLAY_REJECT_REASON, code)
      ? APPROVAL_OVERLAY_REJECT_REASON[code]
      : "This part was not applied for a reason this version can’t show.",
  refusedFilesHeading: "Protection files we could not read",
  refusedFilesHint:
    "These files are in your configuration folder. Fix them, then restart Painted Wolf Code.",
  refusedFileEffect: (kept: boolean) =>
    kept
      ? "The last version we could read still applies."
      : "The protections in this file do not apply.",
  optionsHeading: "Options",
  baselineHeading: "Always on",
  baselineLines: [
    "On macOS and Linux, commands start in an OS sandbox that keeps their writes to attached folders, temp, and cache.",
    "Reaching past that box takes a request. Your approval level decides when it asks; direct network, local services, and running outside the sandbox ask at every level before first use.",
    "Allowing a folder from a card grants access to it — it does not add it to your attached folders, and it ends on its own.",
  ],
  aiRationaleLabel: "Show an AI note on approval cards",
  aiRationaleHint:
    "Short descriptive summary of how the action fits your goal. Never changes what auto-approves.",
  managedRulesHeading: "Extension policies",
  managedRulesIntro:
    "Read-only approval rules supplied by enabled device extensions. Change them through Extensions or edit their source pack.",
  managedRulesProjectIntro:
    "Read-only device and repository extension policies. Repository rules can add an ask or deny, but can never remove or replace a device rule.",
  managedRulesEmpty: "No extension policies apply here.",
  managedRuleEffect: (effect: ApprovalEffect, approvalsOff: boolean) => {
    if (approvalsOff && effect === APPROVAL_EFFECT.ASK) return "Ask (approvals are off)";
    return Object.hasOwn(MANAGED_RULE_EFFECT, effect) ? MANAGED_RULE_EFFECT[effect] : "Unknown effect";
  },
  managedRuleScope: (scope: ApprovalRuleScope) =>
    Object.hasOwn(MANAGED_RULE_SCOPE, scope) ? MANAGED_RULE_SCOPE[scope] : "Unknown scope",
  saveError: "Could not save your approval setting.",
} as const;

// Device Advanced Settings.
export const NEVER_ASK_COPY = {
  heading: "Turn off approvals entirely",
  label: "Never ask me for approval",
  hint:
    "Light already limits prompts to actions that could take away your ability to recover — deleting a whole cloud project, switching off an audit log, a credential heading out over the network. This removes those too.",
  dangerTitle: "This removes your last chance to say no",
  dangerBody: [
    "With device approvals off, approval checks stop pausing. Rules you wrote to ask stop asking too; rules that block still block. A mistaken or manipulated instruction runs as you, with your access, and the first you hear of it is the result.",
    "Commands still start in the sandbox, but supported requests for broader write, local-service, direct-network, or outside-the-sandbox access are granted automatically without a card. Hard policy blocks remain enforced.",
    "The sandbox knows nothing about your accounts, so a cloud delete or a publish goes through without a word.",
    "If an outbound request contains a detected secret, it is sent unchanged. You will not get the usual choice to stop it or send a redacted version.",
    "A project may restore approvals for itself. Repository settings can make a project stricter, but they can never turn approvals off.",
  ],
  acknowledgeLabel: "I understand the agent will act without asking me",
  confirm: "Turn off approvals",
  cancel: "Keep approvals on",
  enabledNotice:
    "Approvals are off for this device. Approval asks, including supported boundary widening, are allowed without a card; a project may still restore approvals for itself.",
  turnBackOn: "Turn approvals back on",
  projectBlocked:
    "This is a device setting. A project cannot turn approvals off, but it may restore approvals for itself.",
  saveError: "Could not change the approval setting.",
} as const;

export function postureLabel(posture: ApprovalPosture): string {
  const card = APPROVAL_POSTURE_CARDS.find((c) => c.id === posture);
  return card?.label ?? "Unknown approval level";
}

/** Compact summary for the project override “following Settings” line. */
export function approvalsFollowingSummary(opts: {
  posture: ApprovalPosture;
  aiRationaleEnabled: boolean;
  neverAsk: boolean;
}): string {
  const posture = postureLabel(opts.posture);
  if (opts.neverAsk) return `Off · ${posture} saved`;
  const ai = opts.aiRationaleEnabled ? "AI note on" : "AI note off";
  return `${posture} · ${ai}`;
}
