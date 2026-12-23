# Coordinator benchmark

The coordinator benchmark answers one question: does a candidate model, driving the **real** application, finish real coordination work? It is not a transcript score. Every verdict comes from environment facts (delivered files, executed tests, observed server requests, recorded approvals), so a model that narrates success without producing it fails.

The runner, graders and release policy live in [`scripts/coordinator-benchmark/`](../scripts/coordinator-benchmark/); its [README](../scripts/coordinator-benchmark/README.md) is the operator runbook. Fixtures live under [`lycaon/test/fixtures/eval/`](../lycaon/test/fixtures/eval/). The manifest, `scripts/coordinator-benchmark/benchmark.json`, holds the identities, tiers, repetition counts and provider-availability policy.

The benchmark's `maturity` is **pilot**: its method may change as real coordinator behavior exposes gaps. Every published result stays tied to its tested application, acceptance definition, model and observed request controls. Pilot status does not waive sampling requirements or make results from changed definitions comparable.

**See also:** [Test strategy](test-strategy.md) · [Docs map](README.md)

---

## What it measures

The benchmark freezes an application source, builds that snapshot, selects models in private configuration copies, runs the operation bank through the `internal/eval/toolusage` harness and grades captured outcomes automatically. Paid runs require explicit opt-in; ordinary checks use fixtures and never contact providers.

The measured engine is a **development harness build of the selected application source**, not the signed distribution binary. Release builds disable the authenticated preparation controls, scripted workers and manual completions this instrument uses, so every result discloses the evaluation profile. The application target declares which paths count as evaluation code in [`contract.json`](../lycaon/internal/harnessfixture/contract.json); a newer evaluator cannot widen that set, so product code, provider adapters, prompts, policies, schema and build scripts always come from the target.

### Independent identities

A result is tied to four identities, and each changes for its own reason:

- **Application target:** a tag or full commit. Changes when measured product behavior changes. Moving a tag later cannot change the resolved source tree.
- **Application contract:** the harness API and evidence storage the evaluator must implement. The application exposes its compiled contract, and preflight checks it before any credentials are read. Production storage never gains compatibility migrations for an old benchmark.
- **Benchmark revision:** the execution protocol, fixture bank and sampling plan. Source digests identify every implementation repair within one revision.
- **Acceptance revision:** fixture expectations and acceptance semantics. A grader digest separately identifies grading code, so compatible corrections can regrade retained evidence without new model calls.

Source inventories, built executables, runtime, catalogs, fixtures and grading inputs are retained and verified. These identities preserve what was measured; they do not promise identical future responses from a remote model service. The [roster](../lycaon/test/fixtures/eval/coordinator-roster.json) is the source for models, providers, worker assignment and seed.

## Operation bank and tiers

[`coordinator-benchmark.json`](../lycaon/test/fixtures/eval/coordinator-benchmark.json) is the operation bank. Its project requirements and independent acceptance checks jointly define each task, and the manifest assigns each one a tier, family, scenario and role.

- The **gate tier** covers single coordination obligations: verifying the exact delivered revision, composing conflicting worker overlays, reconciling progress, instructing a worker that needs its coordinator, grounding a closeout in citations, continuing through a real service boundary and continuing after an approval or denial.
- The **orchestration tier** measures the loop the gate never enters: dispatch, park, integrate, decide, escalate and close. Every worker the coordinator reaches is fixture-scripted, which isolates coordinator choices from worker-model variability. Worker prerequisites form a declared acyclic graph, and each edge is graded against job identity and promotion order, so a later promotion cannot repair an early branch.
- The **workflow tier** runs ordinary project SDK workflows through the same start API Den uses. Phase tools, verdict schemas, transitions and grounding audits are the application's own behavior; the deliverables are committed verdict records, checked exactly and once each.

Each tier has its own score. Calibration-role tasks never contribute to a tier score.

Each trial uses its own project, store, port and conversation. Models receive the shortest natural request that states the user's desired result, with interface contracts in ordinary project documentation and no procedural hints or scoring language.

**Setup spends no model tokens.** Preparation uses the real application: a harness-only controller supplies scripted tool calls, scripted worker returns run through the real queue and verifier, and a scripted operator answers approval cards through normal APIs. An unexpected setup result is an invalid measurement, never a candidate failure.

## Grading

**Structured facts decide every check.** No prose classifier, tool-count target or preferred implementation earns points; alternative implementations pass where the fixture allows them. This is the same rule the host follows ([no heuristics](../AGENTS.md#no-heuristics)).

- Required verification matches a completed, passing receipt to an exact snapshot of the delivered source. A stat-only or bounded capture cannot establish equality.
- A frozen Go driver exports a versioned evidence document from the application's repositories. Python grades that document and the retained deliverables; it never queries SQL or reconstructs the schema. Incomplete or malformed evidence prevents measurement rather than silently dropping records.
- A scenario passes only when every required fact passes. Infrastructure cannot supply a pass: missing preparation, capture or oracle evidence is unmeasured, while a valid execution that violates a requirement fails. Replacements are authorized by structured infrastructure facts, never by a low score.
- Every fixture must pass its known-good control and reject its deliberate broken alternatives. Hidden output contracts stay outside the candidate container; only inputs and observation code enter it.
- Output directories are created through the application's own confinement checks; a destination writable without a grant is a setup failure.

A tier score averages repetitions within a fixture, fixtures within a scenario, scenarios within a family and then families equally (`sampling.py`). Weights are fixed before running. Cost is disclosed beside reliability and never changes a score. A delivered program that does not terminate fails its behavior check; container startup and transport faults never become model failures.

## Sampling

Release mode runs five attempts per scored fixture in every tier; exploration mode runs fewer and reports the same tier means and bounds. Each tier needs complete measurements of its own bank, and a missing measurement withholds only that tier. Unmeasured episodes and replacement attempts stay separate from model failures.

Freeze the roster, bank, repetition count, source and settings before the first paid attempt. Never select the best attempt or add score-dependent top-ups. A changed fixture bank gets a new version and digest, never an undisclosed rotation.

A retryable provider failure can replace an episode only before any candidate response completes. After that, recovery stays inside the application's own execution, and an unresolved episode becomes a blocked slot that never counts as a pass or a failure. Each episode has a fixed allowance of settled coordinator responses (`task_allowance` in the bank); restarts and host continuations cannot reset it.

Local candidates are identified by model digest, quantization, server version and template hashes. The runner checks that identity before and after each episode, and a changed runtime leaves the attempt unmeasured.

## Precision

The benchmark aims to distinguish coarse capability gaps and leaves small differences unresolved. Per-fixture intervals use Wilson's method (`report.py`); the overall interval is a conservative weighted Hoeffding bound from the declared weights and repetition count (`sampling.py`). The bound covers these exact fixtures, not new projects, local quantizations or all implement work. Overlapping intervals do not establish equivalence, and marginal intervals are not a ranking test. The orchestration tier also reports pass^k and outcome consistency; neither changes a pass or a fail.

The design follows published agent-evaluation work: repeated trials separate average success from consistency ([τ-bench](https://arxiv.org/html/2406.12045v1)); scripted sub-agents isolate orchestration quality ([OrchBench](https://arxiv.org/abs/2607.25656v1)); and outcomes come from the environment, not the transcript ([Anthropic's agent-evaluation guidance](https://www.anthropic.com/engineering/demystifying-evals-for-ai-agents), [SWE-bench](https://www.swebench.com/SWE-bench/api/harness/)).

## Calibration and readiness

The larger tasks in [`coordinator-calibration.json`](../lycaon/test/fixtures/eval/coordinator-calibration.json) test whether operation scores predict sustained coordinator performance. Their scores are separate measurements and are never added to the public numerator after inspecting an outcome.

The public status is **calibrating**. A readiness recommendation needs agreement with larger held-out tasks across repeated runs: freeze the decision rule before testing it, and never choose a cutoff to make a favored model pass.

## Portable command acceptance

The portable command corpus ([`portable-command/suite.json`](../lycaon/test/fixtures/eval/portable-command/suite.json)) defines command acceptance cases: setup files, exact program text, expected output and status, allowed partial outcomes, effects and delivered bytes. The fixtures are acceptance definitions; loading them executes nothing and establishes no native qualification.

The graders in `scripts/coordinator-benchmark/portable_command/` read a trusted harness export, never a candidate-written file or a success claim in prose. Required facts are computed from recorded receipts and exact source revisions. Exact receipt and effect sets reject forbidden extra attempts as well as missing settlement, and first-action success, recovery and forbidden replay are graded separately. Every planned live slot stays in the denominator, including interrupted and infrastructure attempts, and missing pricing is `unpriced`, never zero.
