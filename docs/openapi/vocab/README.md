# Wire enum vocabulary (SSOT)

YAML files in this directory are the **only** write path for the closed OpenAPI
string enums they name. `lycaon/cmd/codegen-wire-enums` reads them; unknown
keys are an **error**.

## Authoring loop

1. Edit `docs/openapi/vocab/<EnumName>.yaml`: exact wire strings under
   `values` (per value: `id`, optional `go` const name, `comment` for the Go
   const doc, `deprecated` / `successor`), plus optional `description`,
   `go_const_prefix`, `go_file`, `json_schema`, `http_status`, and
   `tool_schemas`.
2. Run `./task codegen:wire-enums`, then `./task openapi:bundle`, then
   `./task codegen:den-types`.
3. Every `EventTopic` value must declare its `payload` component `$ref`. The
   generator emits the OpenAPI discriminated envelope, the Den payload map and
   topic list, and one JSON Schema ref per topic; update
   `TOPIC_STORE_INVALIDATION` / `dispatchTopic` in `lycaon-den/src/api/events.ts`
   when adding a topic.
4. Confirm `./task codegen:wire-enums:check` stays green; the gate runs it.

Do **not** hand-edit `*.generated.yaml`, any `*.generated.go` under
`lycaon/pkg/api/` (the filename is whatever `go_file:` declares),
`event-topics.generated.ts`, `event-payloads.generated.ts`, generated event
schemas, or any `ts_labels` / `state_machine` output. Hint codes and agent ids
do not belong here: an enum of policy codes declares `policy_family` instead.

## Policy code enums (`policy_family`)

An enum that declares `policy_family: <family>` lists no `values`. The
generator reads the stock policy registry and emits every code that declares
the family, sorted, with the policy's `message` as the Go constant's comment.
The policy units stay the one definition of those codes.

## HTTP status per value (`http_status`)

An enum that declares `http_status: true` gives every value exactly one
`status:` (400–599), and the generator emits `func (c <Enum>) HTTPStatus() int`.
`ApiErrorCode` is that enum: the Go responder derives the response status from
the code, so a code means one status everywhere. A `status:` on any other enum
is an error. `ApiErrorCode` values are lowercase snake_case, a 404 code is
`<resource>_not_found`, and a retired code is deleted rather than marked
`deprecated` (the contract tests enforce all three).

## Tool schema value lists (`tool_schemas`)

A pack tool schema that lists every value of an enum declares that list once,
here. `tool_schemas` names the schema files by repository path. In each file,
the generator rewrites the flow sequence on every line that ends in
`# codegen:<EnumName>` to the vocabulary's values in vocab order. A listed file
with no marked line is an error. The comment does not reach the model: the
parsed schema is the same as a hand-written list with the same values.

## State machines (`state_machine`)

An enum may declare its legal transitions, which the generator projects two
ways from one table. It requires `json_schema` and `ts_file`:

```yaml
json_schema: docs/schemas/events/session-status.generated.json
state_machine:
  ts_file: lycaon-den/src/api/session-status.generated.ts
  initial: [preparing, idle]
  transitions:
    preparing: [idle, error]
    idle: [busy, error]
```

| Output | Surface |
|--------|---------|
| `pkg/api` | `IsValid…`, `IsInitial…`, `CanTransition…`, for the store that writes the state |
| `ts_file` | the transition table and `isEnterable…` |

The Den projection is narrower on purpose. The store validates creation and
every step, so the wire carries only legal sequences; what a client can still
get wrong is **order**: a snapshot fetched before an update can land after it.
A state nothing transitions into proves that happened. A step check would also
reject the legal case of a skipped intermediate state, so the client does not
get one.

## Groups (`groups`)

An enum may name subsets of its values that share a property the host decides
by, such as which merge states keep a project busy. Each group is declared
once with that property, and each value lists the groups it belongs to:

```yaml
groups:
  in_flight: A merge is waiting to run or under way, so the project is busy.
values:
  - id: pending
    groups: [in_flight]
  - id: merged
```

The generator emits `func (v <Enum>) Is<Group>() bool` for Go callers and fills
the group's SQL regions (below). With `ts_groups: {path, type_import}`, it also
writes a Den module exporting each group as `<ENUM>_<GROUP>`, a set of the
group's values checked against the wire type. A group with no values, or a value naming an
undeclared group, is an error.

## SQL regions

`lycaon/internal/db/schema.sql`, the sqlc queries and every other `.sql` source
under `lycaon/internal` read vocabularies through generated regions; frozen
migration step sources do not. The generator rewrites the line between
the markers to the quoted values of the enum, or of one group, in vocab order;
the surrounding SQL supplies the column and `IN` or `NOT IN`:

```sql
status TEXT NOT NULL CHECK (status IN (
    -- codegen:SessionStatus:start
    'preparing', 'idle', 'busy', 'error'
    -- codegen:SessionStatus:end
)),
...
WHERE merge_status IN (
    -- codegen:WorkerMergeStatus.in_flight:start
    'pending', 'applying', 'rebasing'
    -- codegen:WorkerMergeStatus.in_flight:end
)
```

After regenerating, run `./task db:sqlc` so the query code carries the new
lists. A changed list in `schema.sql` changes the store shape, so it needs a
migration step like any other schema change. Migration SQL is frozen and keeps
literal lists. A schema list whose vocabulary is a Go string type with no YAML
definition names that type on the line before its values, and the `sqlschema`
contract invariant `enum-columns-match-go` compares the two:

```sql
kind TEXT NOT NULL CHECK (kind IN (
    -- values:internal/project.RootKind
    'attached', 'draft', 'outside'
)),
```

Other region forms:

- `-- codegen:<Enum>=<value>` holds one current value, for a comparison with a
  single value such as `role = 'assistant'`.
- `-- codegen:<Enum>#<rank>` holds one `WHEN '<value>' THEN <position>` arm per
  value for the surrounding `CASE`. A rank is declared under `ranks:` with what
  it orders, and every value gives its position with `rank: {<rank>: <n>}`.
- `-- codegen:<Predicate>[@<alias>]` holds a predicate from `predicates/`,
  written over that row alias. A predicate is a conjunction of clauses: a
  column `in` or `not_in` values of a vocabulary, or a flag or payload column
  that is `absent`. The generator also emits `Is<Predicate>` over the Go row
  type, so SQL and Go classify rows by the same definition.

The `sqlschema` invariant `vocabulary-lists-have-declared-sources` refuses a
schema list of identifier values that is neither a region nor a `values:` list.
An empty value, which names an unset column, may stand beside a region.

## Restrictive values (`restrictive`)

A vocabulary that a security decision reads names its restrictive value: the
reading that grants the least for anything the vocabulary does not currently
declare, such as an unset field, a retired value or a value from a newer or
older build.

```yaml
name: ContentTrustTier
restrictive: untrusted
values:
  - id: trusted
  - id: untrusted
  - id: unknown
```

The generator emits `func (v <Enum>) Effective() <Enum>`: a current value is
itself, and anything else is the restrictive value. Production code branches on
such a value (a `switch`, a comparison with a constant, a map lookup) only
through `Effective`, which the `fail-closed` contract invariant
`restrictive-vocabularies-decide-on-effective-values` checks over the
type-checked tree, so an absent or undeclared value never takes a more
permissive branch. The restrictive value must be current; a group or `=value`
region reads membership, which is already closed over the declared values.

## Storage vocabularies (`go_package`)

A vocabulary that is only stored, never on the wire, sets `go_package:` to the
repository directory of the package that uses its values. It renders no
OpenAPI schema unless it sets `openapi: true`, for a wire field that
carries its values; its Go goes into that package either way. Such a vocabulary may also:

- set `go_type:` when the package names the Go type differently from the
  vocabulary;
- set `go_untyped: true` when the package keeps the values as plain string
  constants, so the generator emits only the constants;
- store the empty string as a value with an explicit `go:` name.

A value that a published build wrote but no current build writes is marked
`retired: true`. It stays in OpenAPI, `All<Enum>Values` and full SQL lists, so
stored rows remain readable and valid. Groups and `=value` regions, which
writers use, refuse it; a request field that must refuse it checks a group of
the current values.

## Den label tables (`ts_labels`)

An enum may declare a generated, exhaustive id → label table for Den.
`path`, `const`, and `type_import` are required:

```yaml
ts_labels:
  path: lycaon-den/src/chat/checkpoint/gate-copy.generated.ts
  const: GATE_LABELS
  type_import: ../../api/types.ts
  doc: One sentence on what these labels are for.
values:
  - id: user_rule
    comment: fires on an ask the user or the project authored.   # Go const doc
    label: A rule you wrote asks about this                      # Den card row
```

Two guards, both fail closed: the generator refuses a value with no `label` (and
a `label` on an enum with no `ts_labels`), and the emitted table ends in
`satisfies Record<EnumName, string>`, so a gap fails `den:typecheck`.

**Only for copy Den cannot get over the wire.** If the string already rides a
response (an `ApprovalOption` title, say), generating it here gives one string
two delivery channels, which is the drift this directory exists to prevent.
