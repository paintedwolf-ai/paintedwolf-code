# summarize

`summarize` builds a deterministic briefing for a named file, directory, path set, search pattern or inline content. The host gathers the material, fills one token budget with ranked definitions, and returns a context pack synchronously. The tool never calls a model, so it works offline and does not depend on a provider or summarizer; the coordinator writes any prose from the pack itself.

**See also:** [Tools](tools.md) · [Grounding](grounding.md) · [Prompt assembly](prompt-assembly.md) · [Source navigation](source-navigation.md)

**Machine truth:** tool schema [`summarize.yaml`](../lycaon/config/packs/painted-wolf/platform/tools/schemas/summarize.yaml) · caps in [`platform/host/summarize.yaml`](../lycaon/config/packs/painted-wolf/platform/host/summarize.yaml) · reject codes in the pack's `policy/SUMMARIZE_*.yaml` · [`lycaon/internal/summarize/`](../lycaon/internal/summarize) (ranking, allocation, assembly) · [`lycaon/internal/tools/native/survey/`](../lycaon/internal/tools/native/survey) (gatherer) · wire shape in [`schemas/summarize.yaml`](openapi/components/schemas/summarize.yaml)

## Why a deterministic briefing

An agent orienting in unfamiliar code needs the shape of a file or directory before it reads lines. A model-written summary would cost a call, vary between runs and could not be cited. `summarize` instead returns host-derived structure and excerpts that every later step can point at, at a fixed budget, with explicit follow-ups for what it left out. It is the starting read for explaining a file, package or directory; exact facts, quotes and edits still use bounded reads.

## The pack

The unit of value is a ranked definition (a symbol and its line), not a file prefix. One budget rail meters every admission against the same size proxy, and files and directories run one algorithm over different candidate piles: gather target identity and a body-free structural map, rank definitions with machine-derived signals, reserve breadth for children, then allocate the rest recursively by material weight. Outlines and source windows are read only for the leaves the allocator drills. An optional `task` reorders candidates; it never widens the gathered pile.

The pack has tiers, dropped in a fixed order under pressure: optional fit edges (imports, call sites, neighbors) go first, then the tail of source windows, then skeleton rows, and target identity last. When a parser yields no definitions, the gatherer falls back to section headers, config keys or head paragraphs without claiming a parsed definition. Wire fitting trims the assembled result without gathering again, and a pack that still exceeds its inline ceiling spills whole and leaves an address in the message. Budget pressure is never a rejection: it returns the best pack that fits plus follow-up actions.

## Evidence

Anchors come from the assembled pack, never from model output. Each names the path, line and exact excerpt the host used, so evidence stays stable without asking a model to reproduce citations, and source evidence still passes through the read boundary. A pack is a navigation aid that cites handles; it is not proof that a claim is current.

Every view is best effort and says so once, in its coverage record: whether the index was ready or still warming, what was represented against the indexed totals, and a cursor for the rest. A warming view gives a bounded live overview and marks itself incomplete; it never labels an unfinished inventory complete. Pattern searches page through indexed paths, and their match counts never claim an exhaustive search.

## Directories

Subtree totals are only true once a subtree is whole, so orientation keeps its own rebuildable index generation per attached root and read scope, published complete or not at all. The file index behind search and quick open publishes as it discovers; the two have different jobs. Hidden, ignored and unknown-language files stay eligible: no ecosystem, extension or ignore-file list decides relevance. A published generation survives restarts and is validated in the background, and known changes update only the affected entries.

A continuation binds the scope, ranking task, authorization projection, generation and page plan, and resumes an indexed child page without walking the remaining subtree. On a ready index, a fixed metadata budget bounds work regardless of how many descendants a directory has. Tests compare work across repository sizes (rows read, files and bytes read, directories opened) rather than wall-clock time.

## Reference discovery is off by default

Shipped caps turn repository-wide reference discovery off: no neighbors, call sites or import edges for a single file, and no fan-in scan for a directory. The reason is cost shape. A reference scan opens and reads candidate files across the whole repository even for a one-file request, and capping the returned leads does not cap that work. With it off, a single-file pack keeps identity, ranked definitions, windows and anchors, and a directory pack keeps structural, task and documentation-link ranking. Raising any reference cap turns the shared scan back on.

Every cap is read by production code; a contract test fails on a cap nothing reads, so a dead knob is wired or deleted.

## Repository map

When the agent cannot yet name a destination, `survey_repo` gives one catalog map of the layout ([Tools](tools.md)); `summarize` is the next step once a path can be named.
