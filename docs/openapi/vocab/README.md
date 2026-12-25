# Wire enum vocabulary (SSOT)

YAML files in this directory are the **only** write path for the closed OpenAPI
string enums they name. `lycaon/cmd/codegen-wire-enums` reads them and refuses
unknown keys; its schema is the reference for every field.

## Authoring loop

1. Edit `docs/openapi/vocab/<EnumName>.yaml`: exact wire strings under
   `values`, each with an `id` and optional Go name, comment and
   `deprecated` / `successor`.
2. Run `./task codegen:wire-enums`, then `./task openapi:bundle`, then
   `./task codegen:den-types`.
3. Each `EventTopic` value declares a payload component and a `den_dispatch`
   route. The generator emits the event envelope, the Den payload map and the
   JSON Schema refs; Den's event dispatch in `lycaon-den/src/api/events.ts`
   still needs the new topic.
4. `./task codegen:wire-enums:check` stays green; the gate runs it.

Never hand-edit the generated outputs (`*.generated.yaml`, the Go files under
`lycaon/pkg/api/`, the generated Den files and event schemas). Hint codes and
agent ids are not listed here; an enum of policy codes declares its family.

## Policy code enums

An enum that declares `policy_family: <family>` lists no `values`. The
generator emits every stock policy code that declares that family, sorted, with
the policy's `message` as the constant's comment, so the policy units stay the
one definition of their codes.

## Reasons of a policy code

One code can have several causes that need different words. The host then gives one value from a declared vocabulary, and the policy has an entry with a cause and a fix for each value in `x-paintedwolf-reasons`. Its copy binds `paintedwolf.reason_cause` and `paintedwolf.reason_fix`, which resolve to the entry of the occurrence. Loading refuses a value without an entry, an entry without a value and a scenario with a value that the vocabulary does not have.

Words that several policies show stand once in the pack's `policy-passages.yaml`, under the fact that binds them. A policy that binds one requires the facts it reads.

A set of booleans, or a sentence as a fact, would let two causes be true at once and put words into Go. A new cause is one line in the vocabulary and one entry in the policy, and a test must reach it through a real host path.

Text that a program inside the runtime shows, such as the exceptions of Python's `sqlite3` module about a session database, also comes from the pack: the module names an entry by key.

## One HTTP status per code

An enum that declares `http_status: true` gives every value exactly one status,
and the generator emits its `HTTPStatus()` method. `ApiErrorCode` is that enum:
the Go responder derives the response status from the code, so a code means one
status everywhere. `ApiErrorCode` values are lowercase snake_case, a 404 code is
`<resource>_not_found`, and a removed code is deleted rather than marked
deprecated; contract tests enforce all three.

## Groups and ranks

`groups:` names subsets of the values, each with the property its members share,
and each value lists its groups. Typed wire groups generate Go predicates and
value slices, Den membership tables and predicates in `vocab-groups.generated.ts`,
and any declared SQL regions and tool schema lists. Optional `ts_groups`
exports typed sets as well. Use the predicate whose property governs the
decision. Groups with the same members today can evolve independently.

`ranks:` names orderings and
every value gives its position with `rank: {<rank>: <n>}`. Empty groups,
undeclared names and shared positions are errors.

## SQL regions

`schema.sql` and every other `.sql` source under `lycaon/internal`, except
frozen migration steps, read vocabularies through generated regions. The
generator rewrites the line between `-- codegen:<ref>:start` and
`-- codegen:<ref>:end`; the surrounding SQL supplies the column and operator.

```sql
status TEXT NOT NULL DEFAULT 'idle' CHECK (status IN (
    -- codegen:SessionStatus:start
    'preparing', 'idle', 'busy', 'error'
    -- codegen:SessionStatus:end
)),
```

| Reference | Region body |
|---|---|
| `<Enum>` | every value a stored row may hold, retired ones included |
| `<Enum>.<group>` | the group's values |
| `<Enum>=<value>` | one current value, for a single comparison |
| `<Enum>#<rank>` | one `WHEN '<value>' THEN <n>` arm per value |
| `<Predicate>[@<alias>]` | the predicate's expression over that row alias |

Run `./task db:sqlc` afterwards. A changed list in `schema.sql` changes the
store shape and needs a migration step. A schema list whose values come from a
Go type with no YAML names that type on the line before them
(`-- values:internal/project.RootKind`). The `sqlschema` invariants
`enum-columns-match-go` and `vocabulary-lists-have-declared-sources` refuse
lists without a declared source.

## Predicates

`predicates/<Name>.yaml` declares a row rule once as a conjunction of clauses:
a `column` and Go `field` whose `vocabulary` value is `in` or `not_in` a list,
or an `unset` flag. The generator emits `Is<Name>(row <go_type>)` in `pkg/api`
and the SQL expression for `codegen:<Name>` regions, so Go and SQL classify rows
by the same definition.

## Tool schemas

`tool_schemas:` lists the pack documents that repeat the values: tool schemas,
and policies with a [table of reasons](#reasons-of-a-policy-code). The flow sequence on a line marked
`# codegen:<Enum>` or `# codegen:<Enum>.<group>` is rewritten to the current
values in declaration order.

## Restrictive values

A vocabulary that a security decision reads names `restrictive: <value>`, the
reading that grants the least; it must be a current value. The generator emits
`Effective()`, which returns a current value unchanged and the restrictive
value for the zero value, a retired value or an undeclared one. The
`fail-closed` invariant `restrictive-vocabularies-decide-on-effective-values`
requires production decisions on such a value to read it through `Effective()`.

## Storage vocabularies

A vocabulary that is stored but not on the wire sets `go_package:` to the
directory of the package that uses it. Its Go goes there, and it renders no
OpenAPI schema unless it sets `openapi: true`. `go_type:` renames its Go type,
`go_const_prefix: ""` names its constants by value alone and
`go_untyped: true` emits plain string constants. A value a published build wrote
but nothing writes now is `retired: true`: it stays in full lists and
`All<Enum>Values` so stored rows remain readable, while groups, value regions,
tool schemas and `Effective()` exclude it.

## State machines

An enum may declare its legal transitions once. The generator projects that
table as Go validators for the store that writes the state and as a Den
transition table; it requires `json_schema` and `ts_file`.

```yaml
state_machine:
  ts_file: lycaon-den/src/api/session-status.generated.ts
  initial: [preparing, idle]
  transitions:
    preparing: [idle, error]
    idle: [busy, error]
```

The Den projection is narrower on purpose. The store validates creation and
every step, so the wire carries only legal sequences; what a client can still
get wrong is **order**, because a snapshot fetched before an update can land
after it. A state nothing transitions into proves that happened. A step check
would also reject the legal case of a skipped intermediate state, so Den does not
get one.

## Den label tables

An enum may generate an exhaustive id-to-label table for Den. Both directions
fail closed: the generator refuses a value without a label, and the table is
typed against the enum, so a gap fails `den:typecheck`.

**Only for copy Den cannot get over the wire.** If the string already rides a
response (an approval option title, say), generating it here gives one string
two delivery channels, which is the drift this directory exists to prevent.
