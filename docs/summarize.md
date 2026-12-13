# File briefing and historical summarize packs

The `summarize` and `survey_repo` agent tools are retired; agents orient through `command` instead ([Compatibility](compatibility.md)). The deterministic briefing engine remains active for the Files stage (`BriefContent` / `filebriefing`) and for replaying persisted historical `summarize` packs, anchors, and citations without re-enabling the removed tools.

**See also:** [Tools](tools.md) · [Grounding](grounding.md) · [Prompt assembly](prompt-assembly.md) · [Source navigation](source-navigation.md) · [Compatibility](compatibility.md)

**Machine truth:** retirements in [`agent-public-retirements.json`](../schemas/agent-public-retirements.json) · caps in [`platform/host/summarize.yaml`](../lycaon/config/packs/painted-wolf/platform/host/summarize.yaml) · [`lycaon/internal/summarize/`](../lycaon/internal/summarize) (ranking, allocation, assembly) · [`lycaon/internal/filebriefing/`](../lycaon/internal/filebriefing) (Files briefing material) · wire shape in [`schemas/summarize.yaml`](openapi/components/schemas/summarize.yaml)

## Why a deterministic briefing

A deterministic briefing builds host-derived structure and excerpts at a fixed token budget without calling a model. For the Files stage, `filebriefing` assembles repeatable preview, outline locations, and bounded context-pack material from the current source revision.

## The pack

The unit of value is a ranked definition (a symbol and its line), not a file prefix. One budget rail meters every admission against the same size proxy: gather target identity and a body-free structural map, rank definitions with machine-derived signals, and allocate excerpts by material weight. When a parser yields no definitions, the builder falls back to section headers, config keys, or head paragraphs without claiming a parsed definition.

The pack has tiers dropped in a fixed order under pressure: optional fit edges go first, then the tail of source windows, then skeleton rows, and target identity last. Wire fitting trims the assembled result without gathering again, and a historical pack that exceeds its inline ceiling spills whole and leaves an address in the message.

## Historical evidence replay

Persisted anchors from historical `summarize` and `survey_repo` transcripts name the path, line, and exact excerpt the host recorded. Replay keeps those handles, citations, receipts, and Den cards readable through `recall`, compaction, held-result retrieval, session resume, and provider projection without offering the retired tools or accepting swapped tool identities.

## Reference discovery is off by default

Shipped caps turn repository-wide reference discovery off so a single-file briefing never scans unrelated files across the repository. Every cap is read by production code; a contract test fails on an unused cap.
