import type { ApprovalSecretDestinationKind, ApprovalSubjectKind, ContentApplyUncomparedReason, ElevatedAccessEffect } from "../../api/types.ts";

const ELEVATED_EFFECT_LABELS: Record<ElevatedAccessEffect, string> = {
  direct_network: "direct network access",
  host_execution: "host execution",
  process_control: "process control",
  credential_store: "OS credential store access",
  local_service: "local service access",
};

const TARGET_SET_NOUN = {
  action: "actions",
  action_set: "actions",
  socket_set: "local services",
  direct_ip: "addresses",
  process_control: "processes",
  credential_store: "credential stores",
  host_execution: "commands",
  local_port: "local ports",
  destination_set: "destinations",
  path_access: "paths",
  secret: "secrets",
  package_set: "packages",
} as const satisfies Record<ApprovalSubjectKind, string>;

/** Shared path-reach phrasing for both approval cards and Saved approvals rows. */
export function pathScopeLabel(canonicalPath: string, tree: boolean): string {
  const trimmed = canonicalPath.trim();
  if (!trimmed || trimmed === "/") {
    return tree ? "everything in /" : "/";
  }
  const segments = trimmed.replace(/^\/+/, "").split("/").filter(Boolean);
  const base = segments[segments.length - 1];
  if (!base) {
    return tree ? "everything in /" : "/";
  }
  return tree ? `everything in ${base}/` : `${base} only`;
}

/** Static approval UI copy. */

export const APPROVALS_COPY = {
  elevated: {
    label: "Elevated access",
    action: (count: number) => `Review ${count} elevated-access approval${count === 1 ? "" : "s"} in Project configuration`,
    tooltip: (count: number) => `Review ${count} elevated-access approval${count === 1 ? "" : "s"} in Project configuration → Approvals.`,
    loading: "Checking elevated-access approvals…",
    refreshFailed: "Could not check elevated-access approvals.",
    unavailable: "Elevated-access approvals are unavailable. Reconnect to review them.",
  },
  /** The composer chip for a chat unlocked for values the person stored. */
  vault: {
    label: (until: string) => `Values you stored are unlocked for this chat until ${until}. Lock now`,
    tooltip: (until: string) =>
      `Values you stored are unlocked for this chat until ${until}, or until this computer locks or sleeps`,
    lockFailed: "This chat could not be locked. Try again.",
  },
  revokeButton: "Revoke",
  card: {
    /** A card that would hand over values a person stored. */
    held: {
      title: "Values you stored",
      confirm: "Approving asks you to confirm, which unlocks this chat.",
      unlocked: "This chat is unlocked, so approving won't ask you to confirm.",
      needsDesktop: "Only the installed desktop app can confirm you, so approve this there.",
      reader: {
        file: "Anything that can read this project's files can read it.",
        process: "Programs this chat runs can keep or forward it.",
        service: "This service receives it.",
        model_provider: "The AI provider receives it.",
        comparison: "Nobody receives it. The command learns whether it matches.",
      },
    },
    elevated: {
      label: "Elevated access",
      tooltip: (effects: readonly ElevatedAccessEffect[]) =>
        `Saving an approval on this card can allow ${effects.map((effect) => ELEVATED_EFFECT_LABELS[effect]).join(", ")}. The unlock icon appears in the composer while that saved access is active. Allow once does not save access.`,
    },
    /** Eyebrow grammar: `{State} · {Action phrase}` — state from a closed set. */
    state: {
      needsApproval: "Needs approval",
      editReview: "Edit review",
    },
    action: {
      runCommand: "Run command",
      useTool: (tool: string) => `Use ${tool}`,
      applyChanges: "Apply changes",
      restoreVersion: "Restore an earlier version",
      /** A checkpoint kind this version cannot show. */
      unknown: "Review a request",
    },
    /** Names the workflow whose review asks. */
    requiredBy: (workflow: string) => `Required by ${workflow}`,
    unknownKind: "This version of Painted Wolf Code can't show this request. Update the app to decide it.",
    /** Primary verbs: Allow for permissions, Apply for bytes; kind-specific only
     * when the verb is the meaning. */
    allow: "Allow",
    otherOptions: "Other choices",
    pathAccess: {
      allowLabel: "Allow",
      wider: "Wider",
      narrower: "Narrower",
      requestedAs: "Requested as",
      exactNote: "Key and credential files are granted one at a time.",
      exactFolderNote: "This folder holds key or credential files and is granted only as named.",
      sharedGrantNote: "Commands and file tools share this grant. Asks again outside it.",
    },
    apply: "Apply",
    /** Decline uses the full danger-button style. */
    no: "No",
    noArmed: "No — send instruction",
    noAssurance: "No stops this action. Give a new instruction to review it again.",
    viewDiff: "View diff",
    /** Why a content change is decided without a comparison. */
    uncompared: {
      too_large: "This file is too large to show as a comparison.",
      not_text: "This content isn't plain text, so there is no comparison to show.",
      same_text: "The text stays the same. Only its encoding or line endings change.",
    } as const satisfies Record<ContentApplyUncomparedReason, string>,
    sizeChange: (before: string | undefined, after: string) => before ? `${before} → ${after}` : `New file, ${after}`,
    secretShapeLabel: "Looks like",
    protectedValuesLabel: "Protected values",
    /** Destination kind labels. */
    destinationKind: {
      model_provider: "your model provider — the model reads this",
      service: "service",
      process: "destinations not observed",
      file: "file",
      comparison: "only the answer leaves",
    } as const satisfies Record<ApprovalSecretDestinationKind, string>,
    /** Host presentation.command when the subject is a path/host/secret, not the argv. */
    causedByLabel: "From",
    locationSeparator: "→",
    showInChat: "Show in chat",
    /** Grant split-button and drop-up. Titles and coverage are host-authored. */
    grantMenu: {
      ariaLabel: "Allow with a grant",
      moreLabel: "More durations",
      reask: (when: string) => `Asks again if ${when.replace(/\.$/, "")}.`,
      /** Slot digits are the same gesture on every card: 3 is this chat. */
      slotKey: (n: number) => String(n),
      slotAria: (n: number, title: string) => `${n}: ${title}`,
      unavailable: "Not available",
      applyAndSkip: "Apply and skip…",
      skipDay: "For 1 day",
      skipDayMeta: "this path",
      skipAlways: "Always",
      skipAlwaysMeta: "this path",
    },
    /** Coverage and expiry of the face option, under the action row. */
    faceMeta: (coverage: string, expiresWhen: string) =>
      expiresWhen ? `${coverage} · ${expiresWhen}` : coverage,
    /** Minimize affordance on the docked card. */
    collapse: {
      minimizeLabel: "Minimize approval",
      expandLabel: "Expand approval",
    },
    /** Transcript stand-in while the interactive card is docked above the composer. */
    openMarker: "Waiting for your decision in the composer…",
    /** Compact waiting rows above the one expanded card. */
    queue: {
      ariaLabel: "Approvals waiting",
    },
    /** Dock overflow line — queued approvals beyond the visible rows. */
    dockMore: (n: number) =>
      n === 1 ? "1 more approval waiting" : `${n} more approvals waiting`,
    /** Optional guidance for redirecting the pending action. */
    rail: {
      lead: "Or tell the agent what to do instead —",
      typeBelow: "type below",
      tail: "and Send.",
      armed: "Send denies this request and passes your instruction. A corrected request can ask for approval again.",
    },
    composerRedirect: {
      title: "Directing the agent",
      detail: "Send denies the action above and passes your instruction. A corrected request can ask for approval again.",
      placeholder: "Tell the agent what to do instead…",
    },
    /** Labels agent-authored context. */
    agentLine: {
      label: "Agent",
      disclaimer:
        "AI-generated to add context. It can be incomplete or wrong — base your decision on the action above.",
    },
    /** Full target sets open in Files. */
    targetSet: {
      show: (count: number, kind?: ApprovalSubjectKind) => {
        const noun = kind !== undefined && Object.hasOwn(TARGET_SET_NOUN, kind) ? TARGET_SET_NOUN[kind] : "targets";
        return `Show all ${count} ${noun}`;
      },
    },
    packageIdentity: {
      resolved: "Registry identity resolved",
      notFound: "Package or version not found in the registry identity index — this approval will not be reused",
      unavailable: "Registry identity unavailable — this approval will not be reused",
      unsupported: "Registry identity is not supported — this approval will not be reused",
      unknown: "Registry identity unknown — this approval will not be reused",
      publishedToday: "published today",
      publishedDaysAgo: (days: number) => `published ${days} days ago`,
      verifiedSource: "source attestation verified",
      executionBoundary: (hosts: readonly string[], readPaths: readonly string[] = []) => {
        const reads = readPaths.length > 0
          ? `Approved read access to ${readPaths.join(", ")}; other protected reads require approval.`
          : "Protected reads require approval.";
        const network = hosts.length > 0
          ? `Network only to ${hosts.join(", ")}.`
          : "Network is limited to the reviewed package source.";
        return `Runs without inherited credentials. ${reads} ${network}`;
      },
    },
    details: {
      summary: "Details",
      whoLabel: "Who",
      ifWrongLabel: "If wrong",
      flaggedByLabel: "Flagged by",
      policyLabel: "Policy",
      alsoPolicyLabel: "Also policy",
      /** The primary host gate, named plainly. */
      whyLabel: "Why you were asked",
      /** A secondary gate that fired on the same action. */
      alsoLabel: "Also",
      /** Verbatim host evidence. */
      observedLabel: "Observed",
      unheldPathRuleLabel: "Path rule that won’t apply",
      declaredDestinationsLabel: "Declared destinations",
      directIPVisibilityLabel: "Visibility",
      directIPUnobserved:
        "Unobserved — these destinations were declared by the agent, not observed by the app.",
      directIPUndeclared:
        "None — direct network access is not narrowed to declared ports.",
      resolvedSocketPathLabel: "Resolved service path",
    },
    /** Additional waiters reported by the host. */
    identicalCallsWaiting: (n: number) =>
      `${n} identical calls waiting on this approval.`,
    /** Repeated reasons reported by the host. */
    repeat: {
      summary: (n: number) =>
        `Asked ${n} times for this reason since your last message · allow and stop asking below`,
      /** Repeat metadata explains the ask without changing the primary choice. */
      again: "Asked again for the same reason. Allowing for this chat stops the ask.",
      scopeNote:
        "Each was decided separately. This card decides only the action above.",
      truncated: "…and more",
      suppressed: (n: number) =>
        n === 1
          ? "1 more was blocked without showing a card."
          : `${n} more were blocked without showing a card.`,
    },
    /** Risk styling follows the host's consequence fields. */
    highRisk: {
      label: "High risk",
      consequence: {
        write_root:
          "This grants write access to a directory programs are launched from.",
        local_socket:
          "The service runs outside the sandbox with your permissions. It may act on files, processes, devices, or the network on this command's behalf, and those inner actions may not be visible here.",
        direct_ip:
          "The app cannot observe or check the destinations this command reaches.",
        /** A consequence this version does not know. */
        unknown: "This version of Painted Wolf Code can't describe this risk. Review the details before you allow it.",
      },
    },
    decision: {
      tool_approval: {
        approved: "Allowed",
        rejected: "Denied",
        expired: "Timed out",
        canceled: "Canceled by stop",
        pending: "Needs approval",
      },
      content_apply: {
        approved: "Edit applied",
        rejected: "Edit rejected",
        expired: "Edit timed out",
        canceled: "Edit canceled by stop",
        pending: "Edit review",
      },
      version_restore: {
        approved: "Restore approved",
        rejected: "Restore rejected",
        expired: "Restore timed out",
        canceled: "Restore canceled by stop",
        pending: "Needs approval",
      },
      fallback: {
        approved: "Approved",
        rejected: "Denied",
        expired: "Timed out",
        canceled: "Canceled by stop",
        pending: "Needs approval",
      },
    },
    /** Direction shown after a rejection is resolved. */
    rejectGuidance: {
      directionLabel: "Direction sent",
    },
  },
} as const;
