# Scan supply chain

A scan result is only as trustworthy as the engine, rules, advisory data, scope, and snapshot behind it. The scan subsystem turns an immutable source snapshot plus an admitted execution manifest into normalized findings and evidence, and every one of those inputs is part of the result's provenance.

**See also:** [Scan findings](scan-findings.md) · [Grounding](grounding.md) · [Tools](tools.md) · [Security](security.md) · [Supported languages](supported-languages.md)

**Machine truth:** `lycaon/config/runtime/scanners/` · `lycaon/internal/scan` · scan OpenAPI schemas

## Why the supply chain is explicit

"The scanner found this" is not reproducible without knowing which engine version ran, which parser interpreted it, which rules and advisory data were active, which snapshot and scope were scanned, and whether the run completed, degraded, or was cut short. The host binds those facts into one evidence record before any finding can serve as a workflow gate.

A run moves through queued, warming, running, and terminal states. Snapshot publication may show as warming, but no scanner claims the run until its immutable snapshot id is bound. A completed result stays evidence for the generation it scanned; newer writes never invalidate it. Scheduling and generations are described in [Scan findings](scan-findings.md#automatic-scanning-is-incremental).

## Scanner definition

A definition declares the scanner's driver, parser, scope kind, resources, limits, and integrity facts. Before enqueue, the host freezes it, with digests of the actual rule, exclusion, configuration, and engine bytes, into `ScanExecutionManifest`; the execution fingerprint hashes that manifest. A project can enable a scanner or configure fields the definition allows, but repository content cannot replace the executable, parser, or trust classification. Scanner ids are catalog identity, not behavior switches: code never infers an engine class or parser from an id prefix.

The engine owns parsing, control flow, and taint semantics. The host owns admissible inputs, execution, evidence validation, lifecycle, and audience policy. Framework recognition belongs in reviewed rules, not host code: better language semantics is engine work, and better security models are rule work.

## Engine inventory

The catalog ([`scanners.yaml`](../lycaon/config/runtime/scanners/scanners.yaml), [`bundled-manifest.yaml`](../lycaon/config/runtime/scanners/bundled-manifest.yaml)) is the inventory; this page repeats no versions, binaries, or command lines, because those move atomically with the pin. Each bundled binary or data snapshot has a pinned origin and digest, a license mapping, and fixtures that exercise the production parser. Its bytes are verified before execution, and the sidecar embeds the final executable's identity, so editing sibling metadata cannot authorize changed bytes. The bundled Opengrep engine is built and released from its own [repository](https://github.com/paintedwolf-ai/paintedwolf-opengrep); a product build only downloads and verifies the pinned release, never compiles it. Legal inventories live in [Licensing](licensing.md).

## Rules and advisories

Rules, ignore policy, and advisory databases change on different cadences from the engine, so each records its own identity. Advisory data is a rebuildable cache: a run records the data revision it used, refresh follows device egress policy, and clearing the cache never rewrites historical findings. A failed refresh keeps the last valid data or reports unavailable; an empty refresh never means zero vulnerabilities.

### Vendored gate rules

Gate rules are reviewed source artifacts, not runtime downloads. Each vendored rule directory records its upstream origin, revision, license, and modifications in [`rules-provenance.yaml`](../lycaon/config/runtime/scanners/rules-provenance.yaml), and regeneration produces a reviewable diff. A project may add rules only through the declared overlay contract and trust ceiling; it cannot replace the host's gate floor. Rule provenance is part of engine proof, so identical rule ids from different rule sets stay distinguishable.

## Scanner execution

The runner confines each scanner to its declared root, environment, and egress, bounds its output, runs it below normal priority under shared CPU admission, and cancels only the process tree it launched. A soft runtime limit records `long_running` while the scan continues; only a positive hard limit stops it, and the bundled catalog sets none, so repository size never decides whether a scan can finish. One file has its own time budget (`file_timeout_ms` in [`runner.yaml`](../lycaon/config/runtime/scanners/runner.yaml)): a file over it is named as unscanned and the scan goes on with the others. The policy is captured on the run, so later catalog edits cannot reinterpret it. Cancellation, supersession, timeout, failure, and completion are distinct terminal outcomes, and none of the first four reports a clean scan.

## Output normalization

Every driver hands its output to one registered parser; the host stamps identity, scope, and snapshot afterwards ([Evidence binding](scan-findings.md#evidence-binding)). Parser errors, skipped rules, and unscanned targets make coverage `partial`, and infrastructure failures make it `unavailable`. Partial is never clean, and engine limits are coverage limitations, not vulnerabilities ([Agent summary](scan-findings.md#agent-summary)). An incremental run carries untouched findings forward only from a base with the same execution identity; without one, the result is partial rather than an invented full set.

## `scan_comparison` (verify-fix diff)

Comparison shows how a finding set changed between two immutable inputs:

```text
baseline fingerprints vs candidate fingerprints
  candidate - baseline = new
  baseline - candidate = resolved
  intersection         = persisted
```

Both runs must share project, scanner, execution fingerprint, and fingerprint scheme, with coverage that covers their generation. Anything else is refused ([`compare.go`](../lycaon/internal/scan/compare.go)) rather than rendered as findings appearing or disappearing. A resolved finding means the scanner stopped reporting that identity, not that the issue is fixed everywhere.

## Workflow scan obligations and gates

A workflow phase declares the categories it needs, whether it wants a full pass, and a gate ([`workflow_obligation.go`](../lycaon/internal/scan/workflow_obligation.go); policy in [`gates.yaml`](../lycaon/config/runtime/scanners/gates.yaml)). A scan execution is reusable evidence, not work owned by its first requester. A phase may adopt an existing run only when snapshot, scanner, targets, execution fingerprint, and fingerprint scheme all match; time is not part of the decision, so recency never satisfies a gate. A run that ended early, or whose files changed while it read them, is not reused, because running it again closes its gap. Partial coverage fails any gate that demands completeness.

## Security scanners

External scanner processes are device resources configured in Settings. A slot names the executable, parser, trust, limits, and probe. Extension packs may require a known scanner id but cannot install, enable, or redefine the process, and projects can only enable admitted ids or set fields the slot marks project-scoped. A failed probe blocks only the contribution that needs that scanner. A scanner declares the exit codes of a completed run (`ok_exit_codes`; zero when it declares none), and which of them state findings. Where neither exit nor report shows what a scanner could not read, the bundled command keeps its error output for errors alone, and any text there is a gap. A run that ends with another code, or whose report says it failed or may be incomplete, keeps its findings with partial coverage and proves no finding fixed; if it failed without finding anything, the scan fails. gosec's report lists the source it could not load or parse; a rule or analysis that failed inside gosec appears only in its log, so the host cannot see it. A scanner added from the bundled list follows that list's later declarations until its command, parser, or exit codes are edited. The host starts a process only for an admitted run and never discovers or kills a daemon by name.

## Ignores and project overlay

An ignore narrows guidance and gates but never erases raw findings or engine proof ([Ignoring a finding](scan-findings.md#ignoring-a-finding)).

## Bundled rule selection

[`opengrep-gates.yaml`](../lycaon/config/runtime/scanners/opengrep-gates.yaml) names the reviewed rule files and the analysis mode, and both are bound into execution identity. The selection favors actionable evidence over volume: a rule must demonstrate a security problem and distinguish the safe alternative, and each has vulnerable and safe examples in the [language corpus](../lycaon/test/testdata/opengrep). A clean run is evidence about these models and inputs, not proof that an application is vulnerability-free. Unknown wrappers and cross-file flows need more modeling, not a lower reporting threshold, and intrafile analysis does not establish cross-file flows. Per-language scope is in [Supported languages](supported-languages.md#security-rule-scope).

## Invariants

- Every result binds engine, definition, rules and data, scope, and immutable input.
- Reuse requires exact source, scanner, scope, and execution identity; recency is never authority.
- Catalog data defines scanner identity and behavior; projects cannot install or redefine scanner processes.
- Empty, unavailable, partial, and clean are distinct, and a completed generation is never relabeled stale because newer source exists.
- Soft runtime is observable delay; only a hard limit terminates a run.
- Terminal history is immutable, and comparison refuses incompatible evidence.
- Watcher observations never become scan targets without manifest reconciliation.
- Legal and runtime inventories are machine-generated.
