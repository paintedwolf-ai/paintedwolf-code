# Git

Every Git action, the person's or the agent's, runs a bundled toolchain through one hardened door. A repository is untrusted input: its config, hooks and filters are neutralized on every call rather than trusted and audited afterwards.

**Machine sources:** [`internal/git`](../lycaon/internal/git) (operations and manager) · [`internal/gitexec`](../lycaon/internal/gitexec) (the door) · [`internal/gitengine`](../lycaon/internal/gitengine) (toolchain resolution) · [`internal/gitargv`](../lycaon/internal/gitargv) (argument validation) · [`internal/gitlease`](../lycaon/internal/gitlease) (per-repository serialization) · [`internal/gitrepo`](../lycaon/internal/gitrepo) (discovery) · operation schemas in [`platform/tools/operation-schemas/`](../lycaon/config/packs/painted-wolf/platform/tools/operation-schemas) · routes in [`docs/openapi/paths/git.yaml`](openapi/paths/git.yaml)

**See also:** [Tools](tools.md#native-catalog) · [Security](security.md#confinement) · [Dependencies](dependencies.md#bundled-git-toolchain) · [Live source and history](files-live.md)

---

## Operations

The agent uses Git through `command`. Reads (`git status`, `git diff`, `git log`, `git show`, `git blame` and the other read forms) bind to the native Git owner, and Git's own output is the result. Mutations (`git commit`, `git checkout`, `git merge`, `git stash`, `git restore`) are native operations with their own schemas and approval presentation, and the tool profile decides which a chat may use. `external -- git …` runs the confined installed Git for a form the catalog does not hold. `git restore` restores paths from the index or a named revision and has nothing to do with session recovery, which never depends on a repository.

**Branch operations are rehearsed and reviewed.** Checkout, merge, and stash run first in a private clone sharing objects, the current index, and local edits, producing before/after file and index evidence (including conflict stages) for the file-change reviewer so changes to `AGENTS.md` still need instruction approval. The repository lease is released during review and reacquired to recheck HEAD, index, config, refs, and affected files; anything that moved refuses the stale review. Sparse checkouts, replacement refs, in-progress rebases, affected LFS files, and unsupported file kinds are refused before any live change. An attached subdirectory cannot authorize changes to its siblings.

All checkouts share one stash list, so `pop` is one operation that pins the object it applied, keeps the entry on conflicts, and drops only that entry. Because Git drops by position and names what it looked up rather than what it removed, the list read before and after decides what is gone. Unreadable refs or lists are errors, never absent: `ResolveOptionalObject` answers absent only when proven from readable files or Git. Git's own `core.preferSymlinkRefs` links and `git-new-workdir` linked storage are read as intended (with worktrees of a linked-storage checkout registered in that checkout); any other symlink on a ref or `packed-refs` is refused. If Git dropped one entry of another command, it is put back; otherwise every missing entry is named with its restore command. Completed apply/drop steps stand across later failures; if the host stops before putting an entry back, its object remains until Git prunes it. Bisect marks live in the worktree's own storage; starting over foreign marks is refused, and `git bisect reset` clears and prints them.

Results distinguish a rehearsal failure from an attempted live effect, and carry before and after branch, commit, index, merge state and conflict paths. A failed process still gets an observation of the result. This is an effect attempt, not a filesystem transaction: outside processes can race the lease and disk errors can leave partial effects, so the result says what it observed.

**Status lists every file.** The host's status reads list untracked directories one file per entry, because commits, the changed-paths listing and the status cache all address explicit paths and a collapsed directory answers none of them.

## Commit scope is authorship, not dirtiness

A working tree is shared. Another chat, a worker or the person's editor may hold uncommitted changes in it, so "everything that differs from `HEAD`" does not describe what this agent did.

`git commit` with no paths therefore stages what this session's work produced in its folder: changes its agent authored plus the drift its own commands were observed changing ([command observation windows](files-live.md#command-observation-windows)), intersected with what still differs from `HEAD`. The second class belongs because an edit without the lockfile its build regenerated is a broken commit; those changes keep the `external` actor and are marked as made during the session's command. A rename contributes both names.

A window claims only what it can vouch for: drift while one of its processes is live, plus a short settle period. A person's save while the program sleeps stays out; drift seen while several sessions' windows are active goes to nobody; a later edit by anyone else ends a claim. Someone else's work missing from a bulk commit is visible and recoverable; someone else's work silently committed is not.

Explicit paths are the caller's declared scope and skip authorship; that is how the person's own edits get committed when they ask. With no session authorship on a root the host refuses with `GIT_COMMIT_NO_SESSION_AUTHORSHIP` instead of guessing, because unknown authorship is not permission to widen. The rest of the dirty tree returns as a bounded `uncommitted_paths` sample with a count, so a commit never implies a clean tree; a final `git status` is the observation of cleanliness. Explicit paths may include `AGENTS.md` files and protected overlays, whose existing bytes are recorded without editing them.

## Git in history and review

Observed ref movements are durable history entries on the [source-history clock](files-live.md#source-history), with their own session, turn and call identity. Native commits and reviewed operations observe the repository before and after while holding its lease, so the watcher cannot consume the movement first. In Walk a movement is one step whose file list comes from Git's immutable trees ([Walk](files-stage.md#walk)), so a commit shows its files even when it changed no working bytes. Reviews and typed revision comparisons stay inside the attached root, peel every revision to a commit after rejecting option-shaped tokens, and report missing objects, binary or oversized content explicitly rather than as zero files. Nothing about a revision comparison is recorded.

The changed-paths listing, `GET /v1/projects/{id}/git/repos/{repo_id}/changes`, never runs `status` on the request path. It pages the newest cached generation and answers a cold repository with `refreshing: true` and an empty page. A cursor from an older generation is refused with `cursor_generation_expired`, so the client restarts instead of stitching two file lists into one page.

## The single door

`gitexec` is the only way to invoke Git. Callers never reach `PATH` Git and never build their own argument prefix.

```mermaid
flowchart LR
    tools["Agent Git operations"] --> mgr["git Manager"]
    den["Den /v1/projects/{id}/git/repos/{repo_id}/*"] --> mgr
    ext["Extension-pack install"] --> argv["gitargv<br/>clone-URL / ref validation"]
    mgr --> argv
    argv --> lease["gitlease<br/>per-repository serialization"]
    lease --> door["gitexec.Run<br/>-c neutralization prefix,<br/>sanitized env"]
    door --> engine["gitengine<br/>pinned bundled binary<br/>(never PATH git)"]
    engine --> exec["internal/exec<br/>no shell, path sandbox"]
```

**Bundled or fail.** `gitengine` resolves the pinned bundled binary with no `PATH` lookup and no system fallback, so a user's `git`, whatever its version and config, is never what runs. Every invocation has a timeout.

**Neutralization uses three mechanisms**, because an empty `-c` value makes Git execute the empty string rather than disable a program:

- **A fixed `-c` prefix** for every key with a safe value: hooks, fsmonitor, pager, editor, askpass, attribute and exclude files, protocol allowances, signing defaults and signature verification. Command-line `-c` outranks every config file, including the repository's own, so hostile keys go inert without the host writing to the repository. `neutralizePrefixKeys` in [`neutralize.go`](../lycaon/internal/gitexec/neutralize.go) is the list, in its load-bearing override order.
- **Per-command flags** where a flag disables an open-ended key family: every diff-rendering command passes both `--no-ext-diff` and `--no-textconv`, because each alone leaves the other driver reachable through an in-tree `.gitattributes`.
- **Refusing the repository** when no flag exists and the key's subsection name is open, such as custom filters, merge drivers and `core.gitProxy` ([`repoconfig.go`](../lycaon/internal/gitexec/repoconfig.go)). The audit follows includes, resolves the repository as Git does from any subdirectory, and is cached against the config files that can change its answer. The refusal is `GIT_REPO_CONFIG_UNSAFE`, naming the keys. Refusing is a real cost, so it is spent only where a program would run on an ordinary read or merge.

**Git LFS is the one host-defined filter.** The prefix binds `filter.lfs.*` to the bundled `git-lfs`, so a repository's own LFS filter is overridden like any other prefix key and pointer files read as content. If the bundled helper is missing, pointer files stay pointers; there is no fallback to `PATH`.

**Caller refs are never options.** A ref in an option position is an unrestricted write (`--output=<path>`), so refs are validated and preceded by `--end-of-options`, and pathspecs follow `--`. Clone URLs that are remote-helper command execution (`ext::`, `fd::`) are refused by `gitargv`, shared with extension-pack install so an unsafe transport is blocked once.

**Identity is read, never written.** The author is read from the person's own Git (repository-local, else global), both name and email must resolve, and nothing is written to any config.

**Credentials only where they can be spent.** The prefix empties `credential.helper` on every call, and a helper is added back only for operations that carry a transport, resolved for the remote that operation uses. On macOS a global `osxkeychain` helper is served by the signed host binary through Security.framework, so no developer tools are needed. On Linux, with no helper configured, credentials come from the encrypted vault through the host's `git-credential-vault` command; the engine answers it on a private socket only for a peer the kernel shows is the bundled Git it started. Other helpers stay the person's own commands. Network invocations follow the host's per-destination proxy policy, and a policy Git cannot express is reported rather than ignored.

**Signing is explicit.** Signing is pinned off, so a host-made commit never silently claims a signature. **Sign commit** in the Git strip asks for one: the identity and program come only from the person's global Git config, never the repository's, and if signing cannot run the commit fails with `GIT_SIGNING_UNSUPPORTED` instead of being made unsigned. Agent launches never inherit host signing configuration.

## One pull

A person's **Pull** and an agent's `git pull` share one path: fetch, then merge by commit ID the single commit marked in `FETCH_HEAD` (never by the name `FETCH_HEAD`, which resolves its first line regardless of mark). Zero marks (no upstream, detached `HEAD`, deleted remote upstream, or remote without a branch) or multiple marks refuse without moving the branch. Marks are read under the repository lease, though an outside `git fetch` can still race them. **Pull** only fast-forwards, checks whether the branch moves before fetching LFS content, refuses diverged branches, and records the move as a pull in the reflog.

## Serialization and worktree state

`gitlease` serializes in-process Git mutations on the common Git directory (sharing one lease across linked worktrees), or on target/source paths for `init` and `clone`. Clone claims its destination exclusively and never recursively deletes a populated directory. Landing a session worktree merges the validated commit ID under the common-directory lease. The lease does not bind outside terminal processes.

A canceled request never leaves a half-made change: checks run before any mutation, and `gitstate.BeginMutation` hands out the `Effect` required by changing Git commands so they run to completion or roll back. Commits build in a private index and hold Git's `index.lock` with a token and recovery record naming the target commit, old/new indexes, and Git's process before Git starts. After a forced stop, startup waits for that Git process and settles the index path by path (updating only unchanged entries if the branch moved, otherwise removing the lock). Only transfers stop with the request: a stopped fetch touches no branch, index, or file, and a stopped clone removes its target folder only if empty.

No change replaces an ignored file, except removing a worktree (which deletes its folder and ignored files) and restoring or checking out named paths: their review shows the file, and the history keeps its content, so a rewind returns it. They refuse when the file cannot be shown or its content cannot be kept. `refuseReplacingIgnored` checks every write a change (or sequence step) would make against ignored files before starting, refusing with the paths; identical content/mode is allowed unless conflicts would delete it on abort. Landing a worktree detects conflicts via `merge-tree` without touching the working tree. Outside processes can still race the lease.

Completed changes stand even if source-history recording fails: the agent is told not to repeat the command, the error is logged, and the next observation records the move without authorship. Per-command timeouts and forced host kills can still interrupt a checkout, merge, or restore mid-write.

Fast in-process reads of HEAD, branch, and divergence follow Git's worktree/common split and fall back to Git when `config.worktree` exists.

## Agent Git

A person's Git action and an agent's `git` command share semantics but not authority. Inside a tool call, Git launches only under the agent's admitted launch or a named read-only host purpose; anything else refuses.

- **Confined.** An agent's Git runs under the same confinement as any external command, with its working files in the session's scratch folder and its network through the egress broker.
- **One remote binding.** Before contacting anything, a network command resolves every URL it will reach as Git does, including push defaults and URL rewrites. Each host goes through the egress gate and each local remote through filesystem authority, with every directory Git opens through it. Remote helpers are refused, and a resolution that changes while approval is pending refuses with `GIT_REMOTE_CHANGED`. A failed fetch or push settles as an unknown effect and is never retried automatically.
- **Credentials only after review.** Admitting a host is not consent to authenticate there. When a server asks and a saved credential exists, releasing it to that recipient is reviewed like any protected value leaving for a destination; a release remembered for the chat covers that pair afterwards. The host broker is the only reader of saved credentials, the agent's helper can neither store nor erase, and the service verifies its peer from kernel facts.
- **SSH through the agent, by request.** `~/.ssh` is read-denied to confined commands. An agent's Git receives the SSH agent socket only when the call requests that socket capability, as an external `ssh` would.
