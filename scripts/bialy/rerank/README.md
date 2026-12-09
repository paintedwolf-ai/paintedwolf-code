# Reranking with the decision engine: data, training, evaluation

Several seams rank candidates against a task: the files and definitions a
`summarize` pack admits, the symbols on a repository map page, Den's project
search hits, the pages web research verifies. Each keeps its own lexical order
and, when its site is enabled in `decisions.yaml`, blends the engine's
relevance into its lexical top K (`lycaon/internal/decide`, `Reranker`). This
directory answers one question per site: does the engine beat the lexical
order, by how much, and at what latency. Everything here is a bespoke
experiment outside the verification queue; serving needs no Python.

## Engine

```bash
./task build:decide                      # <build dir>/bialy
bialy check --model <checkpoint dir> --head code-rank=heads/code-rank.safetensors
bialy bench --model <checkpoint dir> --candidates 16
```

`pw decide ensure` provisions the pinned Laya checkpoint. The evaluation runs
the host's own client, so point it where the host would look:

```bash
export LYCAON_DECIDE_BINARY="$(python3 scripts/artifact_paths.py build "$PWD")/bialy"
export LYCAON_DECIDE_MODEL_DIR=<checkpoint dir>
export LYCAON_DECIDE_HEADS="code-rank=$PWD/.task/decide/heads/code-rank.safetensors"
```

## Corpus and pairs

A pair is a request whose answer is one code unit. Harvest units with the
host's own parsers, then write pairs with the bialy factory (`bialy coderank`),
which keeps each unit's leading comment as a human-written request and has
pinned open-weights models write requests across languages and registers, so
every training request is reproducible from open models.

```bash
go build -o .task/decide/bin/decide-rerank ./lycaon/cmd/decide-rerank
B=.task/decide/bin/decide-rerank; D=.task/decide/data
$B harvest --repo lycaon --name lycaon --include internal --out $D/units-lycaon.jsonl
# In bialy: bialy coderank pairs --units <units dir> --out <pairs dir>
scripts/bialy/rerank/synthesize_sites.py code --units $D/units-lycaon.jsonl --pairs $D/pairs/model-lycaon.jsonl \
   --repo lycaon --out $D/rows-sites-lycaon.jsonl
```

`synthesize_sites.py` writes labelled rows for site shapes the harvest cannot
produce: search hits, neighbours, imports, next actions and web pages.
Held-out repositories never contribute training rows, and only model-written
requests measure candidates that carry their own comment.

## Evaluate a site

`eval` drives the site through its real entry point with the engine attached
and reports the target's rank under the lexical order and under the blend:

```bash
$B eval --site summarize_definitions --repo <repo> --name <name> \
   --units $D/units-<name>.jsonl --pairs $D/pairs/model-<name>.jsonl --k 16 --chunk 16 --deadline 8s \
   --json .task/decide/eval/definitions-<name>.json --dump $D/dump-definitions-<name>.jsonl
```

The report gives MRR, nDCG@10, hit@k, moved pairs, abstentions and latency
for both orders. `--no-engine` runs
the lexical order only and still writes the dump, which is how training rows
are made without engine time. `--weight`, `--k`, `--chunk` and `--deadline`
override the catalog for a sweep; measure with a generous deadline and one
engine per GPU. `web_pages` has no offline corpus and is measured live.

## Train

```bash
scripts/bialy/rerank/train_rerank.py --dump $D/dump-definitions-lycaon.jsonl --dump $D/rows-sites-lycaon.jsonl \
   --model convaiinnovations/laya-multilingual --out .task/decide/heads/code-rank.safetensors
scripts/bialy/headfile.py show .task/decide/heads/code-rank.safetensors
```

A campaign passes its validation partition as `--val-dump` and adds
`--metrics PATH` for the saved epoch's measures; without `--val-dump`, a seeded
`--val-fraction` of the training dumps is held out. Labels follow the engine's
0..4 rubric from the site's own structure: the target 4, another unit in its
file 2, a lexical neighbour from another file 1, a random candidate 0. The
rubric text is imported from the engine's serving code, so training and
serving cannot drift.

## What the evaluations show

Candidate text matters more than the head: signature lines and leading
comments raise the lexical baseline. A base model without a head loses to
lexical order everywhere. Reranking helps where requests share few words with
the unit, is neutral elsewhere, and hurts project search, whose site ships off.
