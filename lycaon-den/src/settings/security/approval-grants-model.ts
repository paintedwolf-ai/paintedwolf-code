import type {
  ApprovalGrant,
  ApprovalGrantCategory,
  AskQuiet,
} from "../../api/types.ts";
import { pathScopeLabel } from "./approvals-copy.ts";
import { SAVED_APPROVALS_COPY } from "./saved-approvals-copy.ts";
import { APPROVAL_GRANT_CATEGORY, APPROVAL_GRANT_SCOPE, APPROVAL_TARGET_KIND } from "../../api/vocab.generated.ts";

export type GrantCategoryFilter = "all" | ApprovalGrantCategory;

export type SavedApprovalRowView = {
  subject: string;
  secondary?: string;
  chips: readonly string[];
  allows: string;
  scope: string;
  recipients: readonly string[];
  isActionSet: boolean;
};

function detailString(
  details: Record<string, unknown> | undefined,
  key: string,
): string | undefined {
  const value = details?.[key];
  return typeof value === "string" && value.trim() ? value.trim() : undefined;
}

function detailNumber(
  details: Record<string, unknown> | undefined,
  key: string,
): number | undefined {
  const value = details?.[key];
  return typeof value === "number" && Number.isFinite(value) ? value : undefined;
}

function detailBoolean(
  details: Record<string, unknown> | undefined,
  key: string,
): boolean | undefined {
  const value = details?.[key];
  return typeof value === "boolean" ? value : undefined;
}

function subjectDetailsTokens(
  details: Record<string, unknown> | undefined,
): string[] {
  if (!details) return [];
  const tokens: string[] = [];
  for (const [key, value] of Object.entries(details)) {
    if (typeof value === "string") {
      tokens.push(value);
    } else if (typeof value === "boolean") {
      if (key === "any_port" && value) tokens.push("any");
    } else if (typeof value === "number") {
      if (key !== "port" || value > 0) tokens.push(String(value));
    } else if (Array.isArray(value)) {
      for (const item of value) {
        if (typeof item === "string") tokens.push(item);
      }
    }
  }
  return tokens;
}

/** One socket of an approval that covers several, with what became of it. */
function socketChip(target: ApprovalGrant["subject"]["targets"][number]): string {
  if (detailBoolean(target.details, "unavailable")) {
    return `${target.label} · ${SAVED_APPROVALS_COPY.unavailableSocketBadge}`;
  }
  if (detailBoolean(target.details, "repointed")) {
    return `${target.label} · ${SAVED_APPROVALS_COPY.repointedBadge}`;
  }
  return target.label;
}

/** One uniform presentation model for every Saved approvals row. */
export function savedApprovalRowView(grant: ApprovalGrant): SavedApprovalRowView {
  const targets = grant.subject?.targets ?? [];
  const primary = targets[0];
  const secondary = detailString(primary?.details, "command_summary");
  const scope = SAVED_APPROVALS_COPY.scopeLabel(
    grant.scope,
    !!grant.project_id && grant.scope === APPROVAL_GRANT_SCOPE.DEVICE,
  );
  const withDeviceScope = (detail: string): string => {
    if (grant.scope !== APPROVAL_GRANT_SCOPE.DEVICE) return detail;
    const deviceScope = grant.project_dir
      ? SAVED_APPROVALS_COPY.deviceProjectOnly
      : SAVED_APPROVALS_COPY.deviceAllProjects;
    return detail ? `${detail} · ${deviceScope}` : deviceScope;
  };

  if (grant.category === APPROVAL_GRANT_CATEGORY.PATH) {
    const pathTarget = targets.find((t) => t.kind === APPROVAL_TARGET_KIND.PATH) ?? primary;
    const path = detailString(pathTarget?.details, "path") ?? grant.subject.title;
    const tree =
      detailBoolean(pathTarget?.details, "tree") ??
      Boolean(grant.subject.summary?.startsWith("everything in"));
    const access =
      detailString(pathTarget?.details, "access") === "read"
        ? SAVED_APPROVALS_COPY.pathReadAccess
        : SAVED_APPROVALS_COPY.pathWriteAccess;
    const reach = pathScopeLabel(path, tree);
    return {
      subject: path,
      secondary,
      chips: [],
      allows: withDeviceScope(`${access} · ${reach}`),
      scope,
      recipients: [],
      isActionSet: false,
    };
  }

  if (grant.category === APPROVAL_GRANT_CATEGORY.SOCKET_PATH) {
    const approvedPath =
      detailString(primary?.details, "approved_path") ?? grant.subject.title;
    const resolvedPath = detailString(primary?.details, "resolved_path");
    const chips = targets.length > 1 ? targets.map(socketChip) : [];
    let allows: string;
    if (grant.unavailable) {
      allows = withDeviceScope(SAVED_APPROVALS_COPY.socketMissingHint);
    } else if (chips.length === 0 && resolvedPath && resolvedPath !== approvedPath) {
      allows = withDeviceScope(
        `${SAVED_APPROVALS_COPY.socketDetailPrefix} · ${SAVED_APPROVALS_COPY.socketResolvesTo} ${resolvedPath}`,
      );
    } else {
      allows = withDeviceScope(SAVED_APPROVALS_COPY.socketDetailPrefix);
    }
    return {
      subject: chips.length > 0 ? grant.subject.title : approvedPath,
      secondary,
      chips,
      allows,
      scope,
      recipients: [],
      isActionSet: false,
    };
  }

  if (grant.category === APPROVAL_GRANT_CATEGORY.ACTION_SET) {
    const count = detailNumber(primary?.details, "action_count") ?? 1;
    return {
      subject: grant.subject.title || SAVED_APPROVALS_COPY.actionSetSummary(count),
      secondary,
      chips: [],
      allows: withDeviceScope(grant.coverage || grant.subject.summary || ""),
      scope,
      recipients: [],
      isActionSet: true,
    };
  }

  if (grant.category === APPROVAL_GRANT_CATEGORY.HOST_RESOURCE) {
    return {
      subject: grant.subject.title,
      secondary,
      chips: targets.map((t) => t.label),
      allows: withDeviceScope(SAVED_APPROVALS_COPY.resourceIdsHint),
      scope,
      recipients: [],
      isActionSet: false,
    };
  }

  if (grant.category === APPROVAL_GRANT_CATEGORY.SECRET || grant.category === APPROVAL_GRANT_CATEGORY.SECRET_REDACT) {
    const names = targets
      .filter((t) => t.kind === APPROVAL_TARGET_KIND.SECRET)
      .map((t) => t.label);
    const recipients = targets
      .filter((t) => t.kind === APPROVAL_TARGET_KIND.SECRET_RECIPIENT)
      .map((t) => t.label);
    return {
      subject: names.join(", ") || grant.subject.title,
      secondary,
      chips: [],
      allows: withDeviceScope(grant.coverage || grant.subject.summary || ""),
      scope,
      recipients,
      isActionSet: false,
    };
  }

  if (grant.category === APPROVAL_GRANT_CATEGORY.DIRECT_IP) {
    return {
      subject: grant.subject.title,
      secondary,
      chips: [],
      allows: withDeviceScope(SAVED_APPROVALS_COPY.directIPDetail),
      scope,
      recipients: [],
      isActionSet: false,
    };
  }

  if (grant.category === APPROVAL_GRANT_CATEGORY.HOST) {
    const subject = grant.subject.title || primary?.label || "";
    const pattern = detailString(primary?.details, "pattern") ?? subject;
    const port = detailNumber(primary?.details, "port");
    const fallback = port && port > 0
      ? `Outbound requests to ${pattern}:${port}`
      : `Outbound requests to ${pattern}`;
    return {
      subject,
      secondary,
      chips: [],
      allows: withDeviceScope(grant.coverage || grant.subject.summary || fallback),
      scope,
      recipients: [],
      isActionSet: false,
    };
  }

  if (grant.category === APPROVAL_GRANT_CATEGORY.LOCAL_PORT) {
    const subject = grant.subject.title || primary?.label || "";
    const anyPort = detailBoolean(primary?.details, "any_port") === true;
    const port = detailNumber(primary?.details, "port");
    const listen = detailBoolean(primary?.details, "listen") === true;
    const connect = detailBoolean(primary?.details, "connect") === true;
    const actions = listen && connect
      ? "Listen and connect on"
      : listen
        ? "Listen on"
        : connect
          ? "Connect to"
          : "Local access on";
    const where = anyPort
      ? "any local port"
      : port && port > 0
        ? `localhost:${port}`
        : subject;
    const fallback = `${actions} ${where}`;
    return {
      subject,
      secondary,
      chips: [],
      allows: withDeviceScope(grant.coverage || grant.subject.summary || fallback),
      scope,
      recipients: [],
      isActionSet: false,
    };
  }

  return {
    subject: grant.subject.title || primary?.label || "",
    secondary,
    chips: [],
    allows: withDeviceScope(grant.coverage || grant.subject.summary || ""),
    scope,
    recipients: [],
    isActionSet: false,
  };
}

/** Project configuration shows the current chat, this project, and applicable device leases. */
export function projectApprovalGrants(
  grants: readonly ApprovalGrant[],
  projectId: string,
  sessionId: string | undefined,
  applicableIds: ReadonlySet<string>,
): ApprovalGrant[] {
  return grants.filter((grant) => {
    if (grant.scope === APPROVAL_GRANT_SCOPE.PROJECT) return grant.project_id === projectId;
    if (grant.scope === APPROVAL_GRANT_SCOPE.DEVICE) return !grant.project_id || grant.project_id === projectId;
    return (sessionId != null && grant.chat_session_id === sessionId) || applicableIds.has(grant.id);
  });
}

export function projectAskQuiets(
  quiets: readonly AskQuiet[],
  sessionId: string | undefined,
  applicableIds: ReadonlySet<string>,
): AskQuiet[] {
  return quiets.filter((quiet) => (sessionId != null && quiet.chat_session_id === sessionId) || applicableIds.has(quiet.id));
}

export function hasElevatedEffects(row: ApprovalGrant | AskQuiet): boolean {
  return (row.elevated_effects?.length ?? 0) > 0;
}

/** Category order for filters present in the loaded list. */
export const GRANT_CATEGORY_ORDER: readonly ApprovalGrantCategory[] = [
  "agent_policy",
  "action_set",
  "secret",
  "secret_redact",
  "socket_path",
  "direct_ip",
  "execution_capability",
  "local_port",
  "egress_command",
  "host",
  "tool",
  "mcp",
  "path",
  "host_resource",
  "package_coordinate",
] as const;

export type GrantCategoryFilterOption = {
  id: GrantCategoryFilter;
  count: number;
};

/** Filters include the total and each category present in the list. */
export function grantCategoryFilterOptions(
  grants: readonly ApprovalGrant[],
): GrantCategoryFilterOption[] {
  const counts = new Map<ApprovalGrantCategory, number>();
  for (const grant of grants) {
    counts.set(grant.category, (counts.get(grant.category) ?? 0) + 1);
  }
  const options: GrantCategoryFilterOption[] = [
    { id: "all", count: grants.length },
  ];
  for (const category of GRANT_CATEGORY_ORDER) {
    const count = counts.get(category);
    if (count) options.push({ id: category, count });
  }
  return options;
}

/** Case-insensitive match across the row's human-searchable fields. */
function grantMatchesQuery(
  grant: ApprovalGrant,
  query: string,
): boolean {
  const q = query.trim().toLowerCase();
  if (!q) return true;
  const targets = grant.subject?.targets ?? [];
  const fields = [
    grant.title,
    grant.category,
    grant.coverage,
    grant.subject?.title,
    grant.subject?.summary,
    grant.session_title,
    grant.project_dir,
    ...targets.flatMap((t) => [t.label, ...subjectDetailsTokens(t.details)]),
  ];
  return fields.some((f) => f?.toLowerCase().includes(q) ?? false);
}

const GRANT_CATEGORY_ALL = "all" as const;

function grantMatchesCategory(
  grant: ApprovalGrant,
  filter: GrantCategoryFilter,
): boolean {
  if (filter === GRANT_CATEGORY_ALL) return true;
  return grant.category === filter;
}

export function filterApprovalGrants(
  grants: readonly ApprovalGrant[],
  query: string,
  category: GrantCategoryFilter,
): ApprovalGrant[] {
  return grants.filter(
    (g) => grantMatchesQuery(g, query) && grantMatchesCategory(g, category),
  );
}

function grantedAtMs(grant: ApprovalGrant): number {
  const ms = Date.parse(grant.granted_at);
  return Number.isFinite(ms) ? ms : 0;
}

function newestFirst(grants: ApprovalGrant[]): ApprovalGrant[] {
  return grants.sort((a, b) => grantedAtMs(b) - grantedAtMs(a));
}

export type GrantScopeGroup =
  | {
      kind: "chat";
      sessionId: string;
      sessionTitle?: string;
      grants: ApprovalGrant[];
    }
  | {
      kind: "project";
      projectId: string;
      /** Display label only; projectId determines group membership. */
      projectDir: string;
      grants: ApprovalGrant[];
    }
  | { kind: "device"; grants: ApprovalGrant[] };

/** Groups chats, projects, then device grants; project groups use stable IDs. */
export function groupApprovalGrants(
  grants: readonly ApprovalGrant[],
): GrantScopeGroup[] {
  const chats = new Map<string, ApprovalGrant[]>();
  const projects = new Map<string, ApprovalGrant[]>();
  const device: ApprovalGrant[] = [];
  for (const grant of grants) {
    if (grant.scope === APPROVAL_GRANT_SCOPE.CHAT) {
      const key = grant.chat_session_id ?? "";
      const list = chats.get(key);
      if (list) list.push(grant);
      else chats.set(key, [grant]);
    } else if (grant.scope === APPROVAL_GRANT_SCOPE.PROJECT) {
      const key = grant.project_id ?? "";
      const list = projects.get(key);
      if (list) list.push(grant);
      else projects.set(key, [grant]);
    } else {
      device.push(grant);
    }
  }
  const groups: GrantScopeGroup[] = [];
  const chatGroups = [...chats.entries()].map(([sessionId, list]) => ({
    kind: "chat" as const,
    sessionId,
    sessionTitle: list.find((g) => g.session_title)?.session_title,
    grants: newestFirst(list),
  }));
  chatGroups.sort(
    (a, b) => grantedAtMs(b.grants[0]!) - grantedAtMs(a.grants[0]!),
  );
  groups.push(...chatGroups);
  const projectGroups = [...projects.entries()].map(([projectId, list]) => ({
    kind: "project" as const,
    projectId,
    // Folderless projects use the group heading as their label.
    projectDir: list.find((g) => g.project_dir)?.project_dir ?? "",
    grants: newestFirst(list),
  }));
  // Stable IDs break ties between identical folder labels.
  projectGroups.sort(
    (a, b) =>
      a.projectDir.localeCompare(b.projectDir) ||
      a.projectId.localeCompare(b.projectId),
  );
  groups.push(...projectGroups);
  if (device.length > 0) {
    groups.push({ kind: "device", grants: newestFirst(device) });
  }
  return groups;
}

export function unavailableGrants(
  grants: readonly ApprovalGrant[],
): ApprovalGrant[] {
  return grants.filter((g) => g.unavailable === true);
}

/** Rows past their expiry, kept only for review until cleared. */
export function expiredGrants(
  grants: readonly ApprovalGrant[],
): ApprovalGrant[] {
  return grants.filter((g) => g.expired === true);
}

export function formatGrantedAt(iso: string): string {
  const ms = Date.parse(iso);
  if (!Number.isFinite(ms)) return "—";
  return new Date(ms).toLocaleString(undefined, {
    year: "numeric",
    month: "short",
    day: "numeric",
    hour: "2-digit",
    minute: "2-digit",
  });
}

/** Near-term expiry uses a countdown; distant and past expiry use an absolute date. */
export function formatGrantExpiry(iso: string, nowMs = Date.now()): string {
  const ms = Date.parse(iso);
  if (!Number.isFinite(ms)) return "—";
  const minutes = Math.round((ms - nowMs) / 60_000);
  if (minutes <= 0) return formatGrantedAt(iso);
  if (minutes < 60) return `in ${minutes} min`;
  if (minutes < 48 * 60) {
    const hours = Math.floor(minutes / 60);
    const rest = minutes % 60;
    return rest ? `in ${hours} h ${rest} min` : `in ${hours} h`;
  }
  return formatGrantedAt(iso);
}

export type QuietSessionGroup = {
  sessionId: string;
  sessionTitle?: string;
  quiets: AskQuiet[];
};

function quietCreatedMs(quiet: AskQuiet): number {
  const ms = Date.parse(quiet.created_at);
  return Number.isFinite(ms) ? ms : 0;
}

/** Group quiets by chat session, newest activity first inside each group. */
export function groupAskQuiets(quiets: readonly AskQuiet[]): QuietSessionGroup[] {
  const bySession = new Map<string, AskQuiet[]>();
  for (const quiet of quiets) {
    const key = quiet.chat_session_id || "";
    const list = bySession.get(key);
    if (list) list.push(quiet);
    else bySession.set(key, [quiet]);
  }
  const groups = [...bySession.entries()].map(([sessionId, list]) => ({
    sessionId,
    sessionTitle: list.find((q) => q.session_title)?.session_title,
    quiets: list.sort((a, b) => quietCreatedMs(b) - quietCreatedMs(a)),
  }));
  groups.sort(
    (a, b) => quietCreatedMs(b.quiets[0]!) - quietCreatedMs(a.quiets[0]!),
  );
  return groups;
}

function quietMatchesQuery(quiet: AskQuiet, query: string): boolean {
  const q = query.trim().toLowerCase();
  if (!q) return true;
  return [quiet.label, quiet.key, quiet.session_title].some(
    (f) => f?.toLowerCase().includes(q) ?? false,
  );
}

export function filterAskQuiets(
  quiets: readonly AskQuiet[],
  query: string,
): AskQuiet[] {
  return quiets.filter((q) => quietMatchesQuery(q, query));
}

/** Quiets without an expiry last until the chat is deleted or the quiet is revoked. */
export function formatQuietExpiry(
  quiet: AskQuiet,
  nowMs = Date.now(),
): string {
  if (!quiet.expires_at) return "until this chat is deleted or you revoke it";
  return formatGrantExpiry(quiet.expires_at, nowMs);
}
