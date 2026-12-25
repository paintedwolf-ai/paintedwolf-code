# Cost

Observational spend estimates from bundled HTTPS pricing feeds, with one opt-in safety brake.

**See also:** [Providers](providers.md) (catalog / `modelfeed`; catalog egress is not gated by cost tracking) · [Host contract](host-contract.md) · [Den](den.md)

**Machine truth:** `lycaon/config/packs/painted-wolf/platform/host/pricing-sources.yaml` · `{configdir}/pricing.yaml` (`internal/settings/pricing.go`) · `lycaon/internal/pricing` · `lycaon/internal/cost` · OpenAPI `paths/cost.yaml` and `paths/settings/pricing.yaml`, which own routes, `CostSummary` fields, and `pricing_*` error codes · kind-to-feed keys in `lycaon/internal/modelfeed`. What the person sees and sets is in the website manual's settings page.

---

## Problem and model

People need to see what a session likely costs without the host pretending to know their invoice, so Cost shows **estimated** USD and token totals from provider-reported usage and a public pricing feed. Estimation never blocks a turn and never claims invoice accuracy: account contracts, credits, commitments, routing surcharges, and storage sit outside it. The one financial control is the opt-in [spend safety ceiling](#spend-safety-ceiling).

Every provider call opens a receipt in `llm_calls` before any I/O, so a call that dies mid-flight still leaves a trace, and the receipt settles exactly once. Receipts keep the rates applied at call time, and retention folds them into rollups without changing totals. Accounting is observational infrastructure: a ledger or pricing failure is logged and never replaces a completion or blocks a turn.

Totals invariant: `estimated_nano_usd == coordinator + workers + summarizer`. Project totals keep deleted and expired sessions, so removing one never changes what the project spent.

## Unknown is never zero

Presence is itself a fact. Zero means the provider reported zero; absence means unknown. Known-zero and unavailable prices stay distinct end to end, because collapsing them is how a free cache read comes to price as ordinary input. When an incurred category is unpriced, the priced subtotal and the missing coverage are both reported.

A host measurement never becomes a provider fact. When a call produces content but no usage report, the host counts its tokens toward spend as approximate and discloses them, but they never reach prompt-token calibration and never establish cache reads or writes. Only a charged unreported call qualifies the money: an unreported call on local inference leaves the USD figure whole.

### Estimate coverage

Every `CostSummary` carries one host-stamped `estimate_coverage`, computed in `internal/cost` from the receipts that built it: `complete` (every incurred token reported and priced), `lower_bound` (the true estimate is at least the figure, because some usage was unpriced or a billing call never reported), or `unpriced` (only tokens are known). Nothing downstream re-derives it. Coverage is shown beside the amount, never folded into it.

## Spend safety ceiling

A per-session USD brake, off by default, distinct from cost observation and from token or context budgets. A project guardrail applies the same per-session ceiling to every session in that project; it is not an aggregate project budget.

The ceiling fences before the next call. At or above it, a new prompt or worker does not start. A running coordinator that crosses it gets one bounded landing: a wind-down round that cannot dispatch new work (soft landing, the default), or an immediate prose-only closeout. Workers at the ceiling are fenced and keep their changes. The session then goes idle with `session_spend_ceiling_reached`, keeping its work, until the ceiling is raised or disabled; another prompt cannot buy a fresh allowance.

Before it stops anything, an armed ceiling warns once at a configured share of the limit. The agent is told to finish the change in flight and name what remains, never given a figure, because it cannot price its next call and an amount would be a number it could not act on.

The ceiling is honest about coverage. When usage is `unpriced`, the ceiling is not enforced and Den says so; it never fails open silently. A `lower_bound` still enforces, because a lower bound crossing the ceiling is a real crossing. When spending cannot be read, it is not known whether the ceiling is reached: the turn is held before its next call with `spending_unreadable`, and the next message or update checks again.

## Pricing sources and resolution

Feeds come only from the bundled catalog: fixed HTTPS endpoints, no user URL, and no local rate table as a source, because a hand-edited rate would masquerade as a published price. The host implements three driver kinds (`models-dev`, a projection of the shared model feed; `litellm`; `ai-pricing-fyi`), so a source outside them cannot be expressed. Rates are keyed by provider kind and API model id, and an invalid row keeps the prior cache.

`ChainPricer` selects one rate table for the whole call and never blends sources: a `local_free` provider prices at $0; then a live rate from the provider's own discovery API; then the selected feed, choosing whichever covers more of the call; otherwise the call is unpriced with its tokens kept. `cost.ApplyRate` is the only USD math path.

Usage normalizes into non-overlapping buckets (ordinary input, cached reads, cache writes by lifetime, billable output), each priced on its own; impossible counts are rejected, not booked. Estimated cache savings are a separate figure, may be negative, and are never subtracted from spend. What each route reports is a transport fact handled per adapter.

## Tracking toggle and egress

Cost tracking is a device setting, on by default with one selected source. Fetches happen only when tracking is on and the source is selected: at boot, on explicit refresh, or on TTL expiry, never per call, and never waiting in the request path.

Turning tracking off is an egress kill-switch: no pricing fetch, and new usage is unpriced. History stays: earlier estimates remain visible, and the off-to-on stamp marks where tracking resumed, non-retroactively.

## Compaction independence

Compaction is governed by transcript structure and token measurement, never by money. A price refresh, a missing rate, disabled tracking, or a ledger failure cannot change compaction eligibility, target, protected content, or retry behavior; there is no cost-aware mode. Money reaches policy only the long way round: spend estimates judge a candidate token policy offline, ending in a reviewed change to checked-in configuration. Cached tokens still count in full toward window capacity. Charter rows are pinned before background and forced compaction, and chunk summaries are reusable projections keyed by message identity and digest. Mechanism: [Prompt assembly](prompt-assembly.md).
