# Changelog

All notable changes to Painted Wolf Code are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html)
for the host/desktop stream (`VERSION` + `v*` git tags). See
[`docs/dev-tasks.md`](docs/dev-tasks.md) § Release & versioning.

## [Unreleased]

### Changed

- Portable Python mounts admitted project folders, session scratch, and read-only session output at their real host paths instead of synthetic `/workspace`, `/scratch`, `/runtime`, or `/tmp` guest spellings. Structured `@label/path` tool arguments remain supported where accepted, and `/tmp` or `/workspace` may still be ordinary admitted host paths. Update any scripts or workflows that depended on those retired synthetic guest mounts to use relative paths, real host paths, `$name` folder variables in commands, `os.environ["name"]` in direct Python, or `TMPDIR`.
- The `exec_mode` key in agent files is no longer used. It never decided anything: `tool_profile` alone states which tools an agent has. Existing files keep loading, and what their agents may do does not change.

## [1.0.3-rc2]

### Added

- An included local model runs on the device with no provider account; load it from Settings → AI providers.
- The Doubleword provider.
- A **Pretty** line layout beside **Off** and **Wrap** formats files and chat content for reading without changing them.
- `pw token print` prints the bearer token for a standalone engine.
- Watches follow command output, file changes, and other project events. Standing watches can run again and keep their run history.
- Start a new chat from Home. The draft and its attachments survive a restart or a lost connection.
- Open attached Git checkouts in Files, inspect their changes separately, and use Save As when an open file's checkout is unavailable.

### Changed

- Agent commands run in a built-in portable shell with native utilities, the same on macOS and Linux.
- Any folder can be attached to a project; folders agents may not use show as editor only.
- An agent's Git uses a saved credential only after you approve it for that recipient.
- Network approvals ask once per destination.
- MCP credentials and the standalone engine token are kept in the encrypted credential vault, never in configuration files.
- Document undo is part of the file history timeline.
- Agent activity stays visible, marked as past, after it ends.
- Ask mode can run read-only commands and pipelines. Switching to Agent lets new commands make changes.
- Background command cards distinguish a completed comparison from a failed command and show when a result is waiting to be delivered.
- A changed SSH host key can be reviewed and trusted before retrying Git.
- A refused socket names the host resource behind it.
- The shortcut list shows only shortcuts this platform can change.
- Permitted tools and skills stay available when the local decision model is unavailable.
- Source snapshots share unchanged content across roots while preserving each observation's history and metadata.
- Database upgrades rebuild retained history into a verified replacement, preserving a complete recovery snapshot and resuming interrupted publication safely.

### Security

- Managed secrets reach `curl` only through its request slots.
- Web research keeps its limits on every request it sends.
- A client certificate is presented only to its own origin.

## [1.0.3-rc1]

### Added

- Linux OCR ships a verified eight-language profile (English, German, French,
  Spanish, Russian, Arabic, simplified Chinese, and Japanese) pinned by
  immutable source commit, SHA-256, and byte size.
- Linux desktop settings observation runs in an isolated read-only helper
  (`pw-desktop-settings`) sealed in the native payload manifest.

### Security

- The engine and desktop app no longer trust the eight eMudhra intermediate
  certificates whose private keys are recoverable, on Go 1.26.10,
  rustls-webpki 0.103.16, and webpki-roots 1.0.10. On Linux, bundled Git
  relies on the system's `ca-certificates` update for the same protection.
- Linux secret-handling processes require non-dumpable memory protection and
  clear transient identity buffers in password custody.
- Required confinement refusals describe every Linux unavailability code and
  remediation path.

### Fixed

- Native Linux package upgrades retain complete payload generations across
  replacements and prompt for a desktop restart when the installed package
  changes under a running shell.
- Relocated Linux scanner binaries verify their final installed bytes before
  packaging.

## [1.0.2]

### Added

- Linux desktop integration: opening, revealing, trashing, and watching files
  goes through the desktop services, notifications arrive through the session
  bus, clipboard runs through the GTK display connection, and window chrome
  follows GNOME conventions.
- Linux commands run confined with namespaces, Landlock, and seccomp, with
  desktop proxies, session providers, Git host services, and SSH agents
  resolved from the native session.
- Linux builds bundle a Tesseract OCR engine and OpenGrep engines for x86_64
  and aarch64.
- The rerank engine runs on any Vulkan GPU when Metal is unavailable.

### Changed

- Moving large folders updates their directory identity without rewriting every
  descendant's history. File operation completion reaches Files immediately.
- New Move to Trash operations use native Trash recovery without first copying
  or hashing the tree. Undo requires the item to remain in Trash; existing
  retained recovery history keeps its previous guarantees.
- Undoing a new create or duplicate preserves the actual output, including later
  edits, through native Trash. Copies retain no redundant full-tree backup.
- Source history upgrades transactionally to directory identities, preserving
  saved pins and retained content while removing redundant checkpoint copies.
- Source mutation receipts show accepted changes, and recorded checks show
  whether they match current source.
- A single file-watch stream is shared across watched roots.
- The previous “check for updates” preference now enables automatic checks and
  silent downloads, with verified installation on quit or restart. Turning
  automatic updates off keeps manual update actions available, and Homebrew
  installations present a notification-only update notice and settings summary
  when a newer package is available.
- Workflow runs pin sealed definitions and guidance. Project guidance overlays
  do not change a sealed run; retained shipped workflow versions remain available.
- Coordinator and execution-state guidance surface current checklist readiness,
  completed document-read prerequisites, workspace tools, user-visible updates,
  and observed tool outcomes more clearly without naming unoffered or deferred
  tools.
- Tool feedback presents exact source text and invocation outcomes more clearly,
  and tool rejection and syntax recovery preserve bounded host diagnostics,
  required-argument observations, and source-read prerequisites.
- Missing executable feedback names available catalog equivalents.
- Compacted history is enriched asynchronously without blocking chat and scales
  its representations to the receiving context.
- Transcript scrolling sizes its runway to the full session bounds and seeks
  unloaded history on demand.
- Notice cards use simpler presentation and clearer action spacing.
- Power capability facts stay current while settings are open.

### Fixed

- Unoffered, unparsed, and provider-dropped tool calls recover in-turn, with
  parser grammars declared in the provider catalog.
- Local OpenAI-compatible providers preserve reasoning content across multi-step
  tool loops, omit tool definitions on non-callable turns, fold post-tool system
  guidance into the trailing tool result, and recover XML `<function=...>` tool
  calls and `<tool_call>` blocks after prose.
- Internal step notes mark model working notes as data while keeping host
  directives authoritative and stripping parroted markers from replies.
- Thinking controls respect the selected model's capabilities.
- Terminal empty responses recover with bounded feedback.
- Provider request budgets match native dispatch, and complete provider frames
  fit within receiver context.
- Fresh user direction renews approval review.
- Transcript history keeps scroll position and measured row heights across
  paging, resizing, and restore; estimates no longer count hidden attachment
  content such as extracted PDF text.
- Session history recovers through bounded recall pages, and recorded tool
  results stay discoverable by their target path.
- Hidden answers remain visible across `wait` transitions, terminal screen
  results preserve exit status, and repository summaries refresh when the index
  changes.
- Browser static captures validate entry files, page approvals resolve mounted
  directories, and scratch file discovery refreshes after writes.

## [1.0.1]

### Fixed

- Commands marked as verification now follow the session's network posture and
  approvals. They no longer lose all outbound network access, which blocked
  live checks against remote services with no way to approve them.

## [1.0.0]

Painted Wolf Code 1.0 is here: our first stable release.
