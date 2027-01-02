# Scan findings

Every scanner result becomes one SARIF-aligned `SecurityFinding`, so workflow gates, comparison, search, Den, and model summaries agree on what a finding means without understanding each engine's native output.

**See also:** [Scan supply chain](scan-supply-chain.md) · [Grounding](grounding.md) · [Tools](tools.md#scans) · [Search](search.md)

**Machine truth:** `docs/openapi/components/schemas/scan/` · `lycaon/internal/scan` · `lycaon/config/runtime/scanners/`

## Finding model

The OpenAPI schema defines a finding's fields. Run provenance (engine, rules, scope, fingerprint scheme) lives once on the execution manifest. SARIF 2.1 is the interchange shape: host-specific facts ride in namespaced extension properties that standard readers can ignore. Every location must resolve inside the scanned snapshot before ingestion, and a missing trace stays absent: nothing invents a flow.

## Severity normalization

All gates and audiences use one closed vocabulary:

```text
critical > high > medium > low > info; unknown is unscored
```

**An unrated result stays `unknown`.** SARIF reads a missing `level` as `warning`, but that default is the format's, not the tool's judgement. An `unknown` finding stays visible in results and counts but ranks below `info`, so it never meets a blocking gate by accident; a tool that wants its results gated rates them.

Severity is a property of the vulnerability, not of the record or tool that matched it. Ingest enriches an unrated finding from published facts only: CVSS vectors on the record, twin records for the same vulnerability, then a bundled severity catalog that ships with the engine ([`advisory-severity.json`](../lycaon/config/runtime/scanners/advisory-severity.json)). A finding with no published vector stays `unknown`, never an invented high. Severity is reported impact, not exploitability; a model may explain the evidence but never raise it.

## Fingerprint

`PrimaryFingerprint` ([`fingerprint.go`](../lycaon/internal/scan/findings/fingerprint.go)) derives identity only from what the scanner reported: driver id, finding kind, namespaced rule id, normalized relative location, and the canonical advisory id when present. Package name and version do not participate; cross-engine advisory merge is a separate step, and severity enrichment never re-keys a finding. Every run names its scheme (`ScanFingerprintScheme`); changing identity semantics requires a new scheme, never a reinterpretation of stored hashes. Comparison requires equal schemes, so a scheme change reads as incompatible rather than as a mass regression.

## Advisory normalization

One vulnerability is published under several ids (a CVE, a GHSA, one per ecosystem database), each naming the others as aliases. A dependency finding is keyed by the canonical id of the whole alias set, so the merged identity is a pure function of the group rather than of scanner output order. Rows merge only when they share the package coordinate and any advisory id. An advisory id alone is not enough, because one advisory can affect several packages or versions ([`internal/advisory`](../lycaon/internal/advisory)).

## Evidence binding

Every registered parser returns complete findings, and the selected scanner slot stamps trusted identity afterwards, so a payload cannot impersonate another scanner or choose its scope. A run produces one evidence artifact bound to its execution manifest, fingerprint scheme, declared scope, immutable source snapshot, coverage state, and authoritative finding set. An excerpt without its run cannot show which bytes and rules were scanned.

## Audience projections

Every audience reads a projection of the same durable set. Raw engine count, normalized finding-set count, and guidance count are different facts, and a budgeted summary is never described as all findings.

## Scope honesty

Every run records how input was selected: source floor, dependency inventory, secret scope, container target, or a declared custom scope. Scope copy is projected from those captured facts; it never infers coverage from a scanner id or credits the host with filters an external driver applied.

## Source scope

A scan reads only what the source plane captured: the files a published snapshot names, never a walk of its own. That is why coverage can be stated honestly, as `bounded` when capture named a boundary and `partial` when a file changed under the run. Capture and snapshots are described in [Files: source scope](files-live.md#source-scope).

## Automatic scanning is incremental

Opening a project scans nothing: attaching a root records its generation as each scanner's base. Each admitted write burst arms a delta against that base, settled and capped by `cadence` in [`gates.yaml`](../lycaon/config/runtime/scanners/gates.yaml). Each scanner keeps at most one running generation and one coalesced desired generation, so bursts merge instead of queueing. A full pass of every admitted file starts only when a person, an agent, or a workflow phase asks for one.

When scanner settings cannot be read, an existing schedule keeps its last known selection. A new folder with no known selection waits for repair. Writes that arrive before the first baseline remain due across a restart.

A full pass can cover several folders. Each scan and its links to the requesting sessions and workflows become visible together. Comparisons use the same folder set as the current assessment.

Deltas never block anyone: no tool waits on one, no edit is held, and no turn is gated. A delta compares each changed file as the base held it and as it is now, and records what the change introduced or fixed as history. History needs a base: without one, or under incomplete coverage, comparison is unavailable rather than inventing fixes. When the execution identity moves (rules, engine bytes), deltas keep running but report that the full pass behind them is stale until the next one completes.

The board and workflow show scan summaries and freshness. Scan records follow files: a session or worker sees the scans of exactly the folders and paths whose files it may read, whichever folder it works in. Workflow evidence separates visible bound scan IDs from completed scans a worker can query. The scan list reports when more results are visible.

An isolated worker scans its active branch folder, including when it omits paths. The record keeps the worker, round and original folder identity. The worker and its coordinator can read it by ID under that folder’s current rules after landing. It contributes no project findings, freshness or comparison baseline.

## The project ledger

A run answers what one engine saw in one input. The ledger answers what the project has open and what has left, across every scanner it selects: one row per fingerprint per scanner, written in the same transaction as the finding history it projects, so the two cannot disagree.

The ledger stores three states: `open`, `reopened`, and `fixed`. It also stores the facts of each absence and derives the rest at read time: `not_observed` when a finding was missing from a scan that cannot prove it gone, `unverified` when it left while the execution identity was moving, and `ignored` when a decision covers an open or reopened finding. The verdict is derived because its execution half is only answerable against the identity the series runs now. Fixed, not observed, and unverified never fold into one "resolved" number: that is how a scan gap becomes a clean bill of health. Den's Security stage reads the same facts, so an empty list states only what scans reported.

One answer decides whether a missing finding is gone ([`absence.go`](../lycaon/internal/scan/absence.go)): the scan covered everything it was given, or it names the finding's files among those it read and no gap touches them. Only then does history record a fix, count it, list it, and tell the agent. Otherwise the finding is `not_observed` without an event, and one that comes back is open again rather than introduced or reopened.

## Ignoring a finding

A project's decisions live in the `findings` section of `.paintedwolf/ignores.yaml` ([Project overlay](project-overlay.md#ignoresyaml)). A decision is a display fact, never an ingest filter. An ignored finding is still scanned, recorded, and kept in the authoritative set, because dropping it would make the next comparison read the decision as a fix. What narrows is the agent's view: guidance, budgets, and the run's verdict. Every entry needs a `reason`, and an entry with an `expires` day stops applying after it, returning its findings to the open list. A scanner's own triage value and a person's decision never share a field. Public fixture values are covered in [Ignored public values](secrets.md#ignored-public-values).

## Exporting decisions

Export runs the ledger query in the store. SARIF carries decisions as suppressions; OpenVEX publishes advisory judgements but leaves out `not_observed` and `unverified` absences rather than publishing them as good news.

## Agent summary

The summary never truncates silently. When guidance rows are omitted, it states how many, and `scan_groups` and `scan_findings` hold the rest. Analysis limitations, such as bounded alias analysis or an unavailable callback body, describe uncertainty; they are not findings, do not raise severity, and cannot turn incomplete analysis into a clean gate.

## Process and result budgets

The bundled policy has no overall deadline, so repository size never decides whether a scan can finish. A soft limit marks a run `long_running`; only a positive hard limit, which a person selects, ends it as `timed_out`. A result stays bound to the snapshot it scanned even when a newer generation is waiting.

## Comparison

`scan_comparison` diffs two runs by primary fingerprint and refuses incompatible pairs rather than rendering findings appearing or disappearing ([Scan supply chain](scan-supply-chain.md#scan_comparison-verify-fix-diff)).

## Invariants

- One complete finding model serves every scanner.
- Provenance binds each result to its scanner definition and source snapshot.
- Every completed scan records finding history for the scope it can speak for.
- A finding's absence is never a fix unless a scan re-read it under coverage that establishes one.
- An ignore never changes what a scanner reports or removes a finding from the set the next comparison reads.
- Gates use normalized severity, never raw labels; unrated stays `unknown`.
- Fingerprints are deterministic for a captured snapshot and versioned by scheme.
- Projections state caps and omissions without truncating durable findings.
- Scanner payloads cannot choose trusted scanner identity or scope.
