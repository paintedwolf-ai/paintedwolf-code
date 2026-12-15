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
3. A new `EventTopic` value declares its payload component. The generator emits
   the event envelope, the Den payload map and the JSON Schema refs; Den's
   event dispatch in `lycaon-den/src/api/events.ts` still needs the new topic.
4. `./task codegen:wire-enums:check` stays green; the gate runs it.

Never hand-edit the generated outputs (`*.generated.yaml`, the Go files under
`lycaon/pkg/api/`, the generated Den files and event schemas). Hint codes and
agent ids do not belong here: an enum of policy codes declares `policy_family`
instead.

## Policy code enums (`policy_family`)

An enum that declares `policy_family: <family>` lists no `values`. The
generator reads the stock policy registry and emits every code that declares
the family, sorted, with the policy's `message` as the Go constant's comment.
The policy units stay the one definition of those codes.

## One HTTP status per code

An enum that declares `http_status: true` gives every value exactly one status,
and the generator emits its `HTTPStatus()` method. `ApiErrorCode` is that enum:
the Go responder derives the response status from the code, so a code means one
status everywhere. `ApiErrorCode` values are lowercase snake_case, a 404 code is
`<resource>_not_found`, and a removed code is deleted rather than marked
deprecated; contract tests enforce all three.

## SQL check lists

An enum declares the schema path and constrained column in a top-level `sql_check`. The generator fills its marked `IN` list with the enum values.

## State machines

An enum may declare its legal transitions once, and the generator projects that
table three ways: Go validators for the store that writes the state, the SQL
`CHECK` constraint between codegen markers in `schema.sql`, and a Den transition
table.

```yaml
state_machine:
  ts_file: lycaon-den/src/api/session-status.generated.ts
  initial: [preparing, idle]
  transitions:
    preparing: [idle, error]
    idle: [busy, error]
sql_check:
  path: lycaon/internal/db/schema.sql
  column: status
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
