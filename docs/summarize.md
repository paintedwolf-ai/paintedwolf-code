# File briefing and historical summarize packs

The `summarize` and `survey_repo` agent tools are retired; agents orient through `command` instead ([Compatibility](compatibility.md)). A deterministic briefing of one file remains for the Files stage, and persisted `summarize` packs, anchors, and citations stay readable.

**See also:** [Files stage](files-stage.md) · [Grounding](grounding.md) · [Prompt assembly](prompt-assembly.md) · [Source navigation](source-navigation.md) · [Compatibility](compatibility.md)

**Machine truth:** retirements in [`agent-public-retirements.json`](../schemas/agent-public-retirements.json) · caps in [`platform/host/file-briefing.yaml`](../lycaon/config/packs/painted-wolf/platform/host/file-briefing.yaml) · selection and assembly in [`lycaon/internal/filebriefing/`](../lycaon/internal/filebriefing)

## Why a deterministic briefing

A briefing builds structure and excerpts from the current source revision at a fixed token budget without calling a model, so the same revision always gives the same preview, outline locations, and context-pack material.

## Selecting material

The unit of value is a ranked definition (a symbol and its line), not a file prefix. The head of the file and its ranked definitions share one budget, metered against the same token estimate as the rest of the material. When a parser yields no definitions, selection falls back to section headers, config keys, or paragraphs without claiming a parsed definition.

Every cap in `platform/host/file-briefing.yaml` is reached from production code; the architecture check fails on an unused cap.

## Historical evidence replay

Persisted anchors from historical `summarize` and `survey_repo` transcripts name the path, line, and exact excerpt the host recorded. Replay keeps those handles, citations, receipts, and Den cards readable through `recall`, compaction, session resume, and provider projection without offering the retired tools or accepting swapped tool identities. A stored pack that exceeds its inline ceiling spills whole and leaves an address in the message.
