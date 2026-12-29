import { createMemo, createSignal, onCleanup, untrack, useContext } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import { isApiErrorCode } from "../../api/http.ts";
import type { AgentWatch, StandingWatch } from "../../api/types.ts";
import { WATCH_CONDITION_KIND } from "../../api/vocab.generated.ts";
import { useNow } from "../../time/now.ts";
import { createSurfaceQuery } from "../../ui/surface-query.ts";
import { formatFirstPromptLine, formatHostWatchError, formatNanoUsdShort, formatWatchConditionsSummary } from "../../watches/watch-format.ts";
import { lookupStandingWatch } from "../../watches/watch-lookup.ts";
import { buildEditorSeedFromAgentWatch, type StandingWatchEditorSeed } from "../../watches/watch-schedule-preview.ts";
import { PrimaryRootContext } from "../shell/shell-scope.ts";
import { targetProblem } from "../../watches/watch-draft.ts";
import { keepProposal } from "../../watches/watch-submission.ts";
import { projectWatchesFor, refreshProjectWatches } from "../../watches/watches-store.ts";

function summary(seed: StandingWatchEditorSeed, repeat: boolean) {
  const when = formatWatchConditionsSummary(seed.conditions, { timeZone: seed.timeZone, repeat });
  const target = seed.targetKind === "new_chat" ? "New chat each run" : "Existing chat · " + seed.targetSessionId;
  const cost = seed.allowUnpriced ? "No daily spend limit" :
    "Estimated limit " + formatNanoUsdShort(seed.runSpendLimitNanoUsd * seed.dailyRunCap) + " a day";
  return [when, target, cost, seed.timeZone].filter(Boolean).join(" · ");
}

/** One immutable displayed basis owns both the proposal summary and the write revision. */
export function createWatchProposal(
  source: () => AgentWatch,
  backend: () => LycaonClient | null,
  listed: () => ReadonlyMap<string, StandingWatch>,
) {
  const watch = untrack(source);
  const id = watch.standing_draft?.replaces;
  const projectId = watch.project_id;
  const primary = useContext(PrimaryRootContext);
  const hasPrimaryRoot = () => primary(projectId);
  const project = () => projectWatchesFor(projectId);
  const current = () => id ? listed().get(id) : undefined;
  const [error, setError] = createSignal<string>();
  const [conflict, setConflict] = createSignal(false);
  const [repair, setRepair] = createSignal(false);
  const [busy, setBusy] = createSignal(false);
  const now = useNow("minute");
  let retired = false;
  let sending = false;
  onCleanup(() => { retired = true; });
  const lookup = createSurfaceQuery({
    name: "standing-proposal-basis", required: false,
    source: () => {
      const client = backend();
      return id && !current() && client && project().hydrated && !project().loading && !project().error
        ? { client, key: projectId + "/" + id } : null;
    },
    load: async ({ client }) => await lookupStandingWatch(client, projectId, id!) ?? null,
  });
  const basis = createMemo<StandingWatch | undefined>(previous => previous ?? current() ?? lookup.value() ?? undefined);
  const intent = createMemo(() => {
    const base = basis();
    if (id && (!base || base.state === "completed" || !(base.revision > 0) ||
        base.project_id !== projectId || base.watch_id !== id)) return;
    return buildEditorSeedFromAgentWatch(watch, base, Date.now());
  });
  const stale = () => conflict() || Boolean(current() && current()?.revision !== basis()?.revision);
  const expired = () => !source().keepable || source().state !== "live" || Date.parse(source().expires_at) <= now();
  const pending = () => Boolean(id && !current() && (!project().hydrated || project().loading ||
    lookup.loading() || lookup.value() === undefined));
  const unavailable = () => expired() || Boolean(!pending() && (!intent() || (id && !current() && !lookup.value())));
  const promptPreview = createMemo(() => formatFirstPromptLine(source().standing_draft?.prompt ?? ""));
  const targetIssue = () => {
    const seed = intent();
    return seed && targetProblem(seed.targetKind, hasPrimaryRoot());
  };
  const review = () => Boolean(promptPreview().shortened || targetIssue() || repair() || stale() || basis()?.state === "disabled" || !intent()?.timeZone ||
    (intent()?.gate && intent()?.conditions.some(c => c.kind !== WATCH_CONDITION_KIND.TIMER)));
  const failed = () => id && !current() && (lookup.error() || project().error);
  const disabled = () => !backend() || busy() || expired() || (!stale() && (pending() || unavailable()));
  const text = () => {
    if (expired()) return "This proposal is unavailable.";
    if (failed()) return "Could not load the standing watch.";
    if (pending()) return "Loading the standing watch…";
    const seed = intent();
    if (!seed || unavailable()) return "This standing watch is unavailable.";
    if (!seed.timeZone) return "Choose one time zone for the proposed timers.";
    return [summary(seed, watch.repeat), targetIssue()?.reason].filter(Boolean).join(" · ");
  };

  const keep = async () => {
    const client = backend();
    const seed = intent();
    if (!client || !seed || sending || disabled() || review()) return;
    sending = true;
    setBusy(true);
    setError(undefined);
    try {
      const problem = await keepProposal(client, watch, seed, hasPrimaryRoot, () =>
        !retired && client === backend() && !stale() && !expired() && !unavailable());
      if (problem && !retired) {
        setRepair(true);
        setError(problem.reason);
      }
    } catch (caught) {
      if (retired) return;
      if (isApiErrorCode(caught, ["watch_revision_conflict"])) {
        setConflict(true);
        void refreshProjectWatches(client, projectId);
      } else setError(formatHostWatchError(caught));
    } finally {
      sending = false;
      if (!retired) setBusy(false);
    }
  };
  const retry = () => {
    const client = backend();
    if (!client) return;
    if (project().error) void refreshProjectWatches(client, projectId);
    else void lookup.refresh();
  };
  return { basis, intent, keep, text, promptPreview, error, busy, stale, review, disabled, failed, retry, unavailable };
}
