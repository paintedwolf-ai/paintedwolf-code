# Client notices

Copy for the failures **Den** reports about itself, keyed by `ClientNoticeKind`.

Distinct from `../user-notices/` by who can describe the condition, not by tone:
a user notice is rendered by the host and arrives over the wire, which is only
possible while the host is reachable. Every code here names a state where it is
not — the app cannot start, cannot connect, or is talking to a version that no
longer matches — so the words have to already be in the bundle.

That is why these are code-generated into `lycaon-den/src/notices/client-notices.generated.ts`
rather than fetched: `./task codegen:client-notices`, guarded by
`codegen:client-notices:check` in the check suite. Edit the YAML, never the
generated file.

`scope` is where the notice docks (`app`, `project`, `session`) — it lives here
so adding a code cannot leave the routing table behind.

`connectivity: true` marks a lost engine connection. Den's connection stop
screen presents it, so codegen carries it on the notice's `CLIENT_NOTICES`
entry and the notice rail never reports it.

`start_failure` marks the notice as the stop for the managed engine start
failure whose code is the file name. Its keys and recovery values are defined by
`StartFailure` in `lycaon/internal/clientnotice/catalog.go`; codegen derives
Den's `SidecarStartFailure` and `START_FAILURES` from the entries. The codes
themselves are defined by `SidecarStartError` in
`lycaon-den/src-tauri/src/sidecar.rs`, and a parity test requires one entry per
coded variant.
