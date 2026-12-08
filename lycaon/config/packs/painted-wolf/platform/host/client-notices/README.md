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

`start_failure` marks the notice as the stop for the managed engine start
failure whose code is the file name: `recovery` (`reconnect`, `quit_desktop`,
`reset_credential_vault`), `resettable` (offer the destructive vault reset), and
`show_diagnostic` (show the shell's start detail). A start-failure code with no
entry gets the generic `offline` stop.
