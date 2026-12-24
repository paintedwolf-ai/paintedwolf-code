import type { ActionDescriptor, ActionFact, ActionFactKind, ActionLink, ActionReceiptScope } from "../../api/types.ts";
import { ACTION_FACT_KIND } from "../../api/vocab.generated.ts";

/** A descriptor as a card draws it; `more` counts further distinct targets in a fold. */
export type CardAction = ActionDescriptor & { more?: number };

const FACT_ORDER_RANK = {
  result: 0,
  source_observation: 1,
  changed: 2,
  found: 3,
  took: 4,
  steps: 5,
  stopped_by: 6,
  network: 7,
  worker: 8,
  budget: 9,
  process: 10,
  captured: 11,
  containment: 12,
  loaded_by: 13,
} as const satisfies Record<ActionFactKind, number>;

const FACT_ORDER = (Object.keys(FACT_ORDER_RANK) as ActionFactKind[]).sort(
  (a, b) => FACT_ORDER_RANK[a] - FACT_ORDER_RANK[b],
);

function ordered(facts: readonly ActionFact[]): ActionFact[] {
  return FACT_ORDER.flatMap((kind) => facts.find((fact) => fact.kind === kind) ?? []).slice(0, 4);
}

export function combineSourceObservations(observations: readonly ActionFact[]): ActionFact | undefined {
  const coverage = observations.flatMap((fact) => fact.source_coverage ?? []);
  const windows = [...new Set(observations.flatMap((fact) => fact.source_windows ?? []))];
  const unkept = combineUnkeptContent(observations.map((fact) => fact.earlier_content_not_kept));
  if (!coverage.length && !windows.length && !unkept) return undefined;
  return { kind: "source_observation", source_coverage: coverage, source_windows: windows, earlier_content_not_kept: unkept };
}

type UnkeptContent = ActionFact["earlier_content_not_kept"];

export function combineUnkeptContent(entries: readonly UnkeptContent[]): UnkeptContent {
  const paths = [...new Set(entries.flatMap((entry) => entry?.paths ?? []))];
  const omitted = entries.reduce((sum, entry) => sum + (entry?.omitted ?? 0), 0);
  return paths.length || omitted ? { paths, omitted } : undefined;
}

export function withSourceObservation(action: CardAction, fact: ActionFact | undefined): CardAction {
  const facts = action.facts.filter((entry) => entry.kind !== ACTION_FACT_KIND.SOURCE_OBSERVATION);
  const row = action.row.filter((kind) => kind !== "source_observation");
  if (fact) facts.push(fact);
  return {
    ...action,
    facts: ordered(facts),
    row: fact?.source_coverage?.length || fact?.earlier_content_not_kept || fact?.caption ? [...row.slice(0, 1), "source_observation"] : row,
  };
}

function receipts(actions: readonly ActionDescriptor[], pick: (action: ActionDescriptor) => readonly ActionReceiptScope[] | undefined): ActionReceiptScope[] {
  const seen = new Set<string>();
  const out: ActionReceiptScope[] = [];
  for (const scope of actions.flatMap((action) => pick(action) ?? [])) {
    const key = `${scope.program_id}\0${scope.activity_id}`;
    if (!seen.has(key)) {
      seen.add(key);
      out.push(scope);
    }
  }
  return out;
}

/**
 * One card for several host descriptors: a terminal session, or the calls a
 * command row folded. The first names what ran; the latest says how it ended.
 */
export function mergeActions(actions: readonly ActionDescriptor[]): CardAction | undefined {
  const first = actions[0];
  const last = actions.at(-1);
  if (!first || !last) return undefined;
  if (actions.length === 1) return first;
  const status = actions.some((action) => action.status === "running") ? "running"
    : actions.some((action) => action.status === "error") ? "error" : "done";
  const sequence = actions.flatMap((action) => action.facts.find((fact) => fact.kind === ACTION_FACT_KIND.STEPS)?.sequence ?? []);
  const steps: ActionFact = sequence.length
    ? { kind: "steps", count: actions.length, unit: "actions", sequence: sequence.slice(-8) }
    : { kind: "steps", count: actions.length, failed: actions.filter((action) => action.status === "error").length || undefined, unit: "calls" };
  const observations = actions.flatMap((action) => action.facts.filter((fact) => fact.kind === ACTION_FACT_KIND.SOURCE_OBSERVATION));
  const facts = [
    steps,
    ...last.facts.filter((fact) => fact.kind !== ACTION_FACT_KIND.STEPS && fact.kind !== ACTION_FACT_KIND.SOURCE_OBSERVATION),
  ];
  const lastRow = last.row.filter((kind) => kind !== "source_observation");
  const row = lastRow.includes("steps") ? lastRow : [...lastRow.slice(0, 1), "steps" as const];
  const texts = new Set(actions.map((action) => action.ran.text));
  const scopes = receipts(actions, (action) => action.links.find((link) => link.kind === "receipt")?.receipts);
  const links: ActionLink[] = scopes.length ? [{ kind: "receipt", receipts: scopes }] : [];
  const output = receipts(actions, (action) => action.preview?.receipts);
  const preview = last.preview?.kind === "output" && output.length ? { ...last.preview, receipts: output } : last.preview;
  return withSourceObservation({
    ...last,
    label: first.label,
    row_target: first.row_target,
    status,
    ran: first.ran,
    more: texts.size - 1 || undefined,
    facts,
    row,
    preview,
    links: sequence.length ? last.links : links,
    opener: [...actions].reverse().find((action) => action.opener)?.opener,
  }, combineSourceObservations(observations));
}
