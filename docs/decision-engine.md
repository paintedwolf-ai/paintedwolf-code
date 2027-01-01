# Decision engine

A model call works best with exactly the tools and procedure it needs.
Offering every tool schema costs tokens and cache on every call; offering too
few costs a round trip. Bialy, a local decision engine, settles this. The host
asks it typed questions: once per human request, which loadable tools join the
first call and which skill to name; at retrieval sites, how candidates rerank.
Each answer is a calibrated score the host consumes as a fact, never a
judgement over prose ([Architecture](architecture.md#typed-decisions-from-a-local-model)).
The turn and its ledger are in [Coordination](coordination.md); training is in
[`scripts/bialy/`](../scripts/bialy/README.md).

## The model

Bialy runs a frozen [Laya](https://github.com/NandhaKishorM/laya) backbone,
Convai Innovations' multilingual checkpoint under Apache-2.0, with three heads
we train:

- **turn-load** chooses which loadable tools join a request's first model call.
- **unit-rank** ranks skills, for the turn-start choice, `skills_read` and the
  first loadable tool call, and ranks tools for plain-words `request_tools` needs.
- **code-rank** reranks code for project search.

The heads share one resident encoder. A head names the backbone it was trained over, and the engine
refuses any other. The native runtime derives from
[laya-candle](https://github.com/Trystan-SA/laya-candle); see
[Dependencies](dependencies.md#decision-model) and the
[Laya notices](../licensing/texts/laya-multilingual-notices.md).

## Which runs decide

Every coordinator request and worker assignment uses the engine within the
surface its workflow declares, as do `request_tools`, `skills_read` and the
rerank sites.

A decision serves a human request, not a transcript row. The request's first
turn that reaches a model call decides, over the request's own text: a user's
instruction, a worker's brief, or the request a host-opened run resolved. A
slash-command workflow or a parked user turn decides on the wake that first
prompts the model. Later turns of the request keep its standing surface.

## What it may and may not do

**It only chooses among what the surface permits.** It never widens a surface,
changes a permission floor, or answers an approval, so a wrong answer never
costs authority.

**It only adds.** A tool loads with confidence and is otherwise requestable
through `request_tools`; a skill is named in one line, and its procedure is one
`skills_read` away. Each mistake is one the model can see and recover from.
Below a threshold, past the deadline, or without an engine, a decision
abstains and the turn runs as it would with no model.

**Guidance is not a learned decision.** A missing instruction is a miss the
model cannot see or ask for, so guidance stays out of the engine's reach. A
prompt unit renders on the hosts and modes it declares, and one that
`attaches` to tools renders exactly while one of them is offered, so a loaded
tool brings its procedures with it.

**Each tool is answered on its own.** turn-load encodes each tool
option on its own row, so adding a tool to a pack moves no other tool's score.

## Skills: turn start, lookup, and the first tool call

Three moments select a skill, through one ranking of the profile's effective
catalog and one rule: the top skill is taken when its score reaches the
moment's bar and leads the runner-up by `margin`. A close second means the text
fits two procedures, and naming one would steer the turn on a coin flip.

- **Turn start.** The catalog is ranked against the request and the top skill
  is named in one line, with what it is for, at `turn.skills.pointer_at`.
- **`skills_read`.** The model's free-text need is ranked and the top skill is
  read at `lookup.read_at`. An exact skill name bypasses ranking.
- **The first loadable tool call.** Once per turn, if no skill is named yet,
  the catalog is ranked against the request and the tool, the strongest
  structured signal of the work (a commit names the commit procedure). The top
  skill is named in one line at `tool_event.pointer_at`. Editing tools are skipped (`tool_event.skip`): their names pull skills
  about writing rather than the work.

The ranker sees one message, and a short follow-up can match a procedure by a
single word. So only the model, which knows the chat, opens a procedure: a
wrong match costs a line, a right one costs a `skills_read` call. The line keeps
its place in history, so the cached prefix only grows. The full skill list stays
out of context.

## Without ranking

When the engine is off, late or faulted, every permitted tool is offered,
skills are listed by name, no skill is named, and guidance is unchanged.
Permissions and workflow restrictions are untouched, and receipts mark the
tools `fallback`.

`request_tools` and `skills_read` keep exact-name access without the engine.
A need the ranker cannot answer, or matches nothing, returns a bounded, paged
`discovery` catalog of names and descriptions, so a miss is never a dead end.
Discovery never loads a tool or reads a skill by itself.

Turn decisions, tool requests and skill lookups share one deadline; each
rerank site has its own. A caller that stops waiting keeps its engine slot
until the answer arrives, so abandoned work stays bounded.

## The release vocabulary

turn-load answers over the tool texts it was trained with, so the release owns
those names and texts with its weights, and the host intersects them with the
permitted tools. A new tool or edited description is reachable through
`request_tools`, whose ranker reads current cards, and changes no preload input
until a release is trained on it. `adopt_heads.py` writes the vocabulary with
the head pins, so weights and option texts never change apart.

## The standing surface and the prompt cache

The tools offered beyond the floor are part of the cached prefix, so the host
changes them only when needed or free ([Providers § Prompt cache policy](providers.md#prompt-cache-policy)).
Each decision opens warm or cold, from recorded facts: cold on the chat's first
decided request, after an idle gap as long as the prefix's lifetime, on a
different provider or model, or when the provider or local runner holds
nothing. A cold boundary inside a request is read at the next request, because
replacing the surface mid-request would pull tools out from under the work.

A cold decision replaces the standing tools; a warm turn runs at most one speculative addition decision at turn open and defers later mid-turn speculative additions until the next turn open or cold boundary so the standing prefix stays byte-identical across sends in the same turn. Explicit `request_tools` calls expand the standing set on demand, an abstained decision keeps the standing tools, and mandatory withdrawals for unavailable or policy-revoked tools take effect immediately on the next send without resurrecting through `request_tools`. Mandatory provider or model failover opens a cold boundary with a typed cause and promotes still-loadable deferred additions. Every standing change records a scoped decision or authority receipt.

## Receipts

Every decision leaves a receipt: the state the engine read, its answers, the
catalog revision, the cache boundary, and the standing surface, which a
restart restores. Receipts stay on the device
([Privacy](privacy.md#the-local-decision-model)); developer tooling can export
a machine's own receipts as training rows.

## Where it runs

A late decision is worth less than the free fallback, so the engine serves
only on a device fast enough. At first launch it times a reference batch on
each device it can reach and keeps the fastest within `engine.reference_ms`:

- **macOS:** MLX on Apple silicon, or the processor if it is fast enough.
- **Linux:** a hardware GPU through Vulkan, using Burn. Software rasterizers
  and the processor are not candidates.

The device's kind decides nothing: a fast integrated GPU serves, a slow
discrete one does not. Each measurement runs in a child process, so a crashing
driver costs only its device. `LYCAON_DECIDE_DEVICE` pins a device for
development, and `LYCAON_DECIDE_DISABLED=1` turns the engine off.

With no GPU on Linux the host reports `no_gpu`; with devices but none fast
enough it reports `no_capable_device`. Either way every decision falls back at
once, the readiness card says so, and the app keeps working. Any other
handshake failure, such as an unreadable checkpoint, is reported `unusable`
with the engine's exit status and last error lines; the host backs off
relaunching while every decision abstains.

## Shipping

Every installer carries the engine, the Laya checkpoint and the three heads,
with the MLX kernel library on macOS. Nothing is downloaded for them. The heads
are part of the app: `decision-release.json` pins each file by digest, with
their backbone, option vocabulary and source revisions, and the build refuses
a partial or different set.

The heads and their thresholds are one policy. It is qualified whole, ships
whole or not at all, and is never retuned after adoption: a threshold set for
one head means nothing for another.

## Training

One collection trains both the heads and the local models: the factory drives
sandboxed sessions on pinned public repositories, has independent judges and
reviewers score them, and produces the heads together with the Small, Medium
and Large local models, which are LoRA-tuned students of Gemma 4 E4B, Gemma 4
12B and Meta Muse Glimmer 30B. How it runs, and every release, is in the
[bialy repository](https://github.com/paintedwolf-ai/bialy).

A new head policy is accepted when every head meets fixed minimum scores,
measured through the shipped engine on held-out data; comparison with the
previous heads is reported and gates nothing. The bars live in the factory's
selector configuration. Heads are open weights under Apache-2.0.

## Where things live

- Policy and release pins: `decisions.yaml` and `decision-release.json` in `lycaon/config/packs/painted-wolf/platform/host/`
- Engine: `lycaon/internal/decide/native`; host client and preflight: `lycaon/internal/decide/bialy`
- Turn decisions and the standing-surface ledger: `lycaon/internal/coordinator/turnload`
