# Git

Every Git action, the person's or the agent's, runs a bundled toolchain through one hardened door. A repository is untrusted input: its config, hooks and filters are neutralized on every call rather than trusted and audited afterwards.

**Machine sources:** [`internal/git`](../lycaon/internal/git) (operations and manager) · [`internal/gitexec`](../lycaon/internal/gitexec) (the door) · [`internal/gitengine`](../lycaon/internal/gitengine) (toolchain resolution) · [`internal/gitargv`](../lycaon/internal/gitargv) (argument validation) · [`internal/gitlease`](../lycaon/internal/gitlease) (per-repository serialization) · [`internal/gitrepo`](../lycaon/internal/gitrepo) (discovery) · operation schemas in [`platform/tools/operation-schemas/`](../lycaon/config/packs/painted-wolf/platform/tools/operation-schemas) · routes in [`docs/openapi/paths/git.yaml`](openapi/paths/git.yaml)

**See also:** [Tools](tools.md#native-catalog) · [Security](security.md#confinement) · [Dependencies](dependencies.md#bundled-git-toolchain) · [Live source and history](files-live.md)

---

## Operations

The agent uses Git through `command`. Reads (`git status`, `git diff`, `git log`, `git show`, `git blame` and the other read forms) bind to the native Git owner, and Git's own output is the result. Mutations (`git commit`, `git checkout`, `git merge`, `git stash`, `git restore`) are native operations with their own schemas and approval presentation, and the tool profile decides which a chat may use. `external -- git …` runs the confined installed Git for a form the catalog does not hold. `git restore` restores paths from the index or a named revision and has nothing to do with session recovery, which never depends on a repository.

**Branch operations are rehearsed and reviewed.** Checkout, merge and stash run first in a private clone that shares objects, the current index and local edits. The rehearsal produces before and after file and index evidence, conflict stages included, for the normal file-change reviewer, so an operation that would change an `AGENTS.md` file still needs instruction approval. The repository lease is released during review and reacquired to recheck HEAD, index, config, refs and affected files; anything that moved refuses the stale review. Sparse checkouts, replacement refs, in-progress rebases, affected LFS files and unsupported file kinds are refused before any live change. An attached subdirectory cannot authorize changes to its siblings.

Results distinguish a rehearsal failure from an attempted live effect, and carry before and after branch, commit, index, merge state and conflict paths. A failed process still gets an observation of the result. This is an effect attempt, not a filesystem transaction: outside processes can race the lease and disk errors can leave partial effects, so the result says what it observed.

**A commit takes what its request names.** Chosen files are committed as they are on disk, except that a staged removal stands; other staged work stays staged. While a merge or a picked commit is open, chosen files alone cannot conclude it, as in Git, because the history would claim the files left out.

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

**Git LFS is the one host-defined filter.** The prefix binds `filter.lfs.*` to the bundled `git-lfs`, overriding repository filters so pointer files read as content; if the helper is missing, pointers stay pointers with no `PATH` fallback. Pull, branch switch, new worktree, worktree merge, stash, restore, and discard fetch required LFS content before changing anything, refusing if the remote cannot deliver it (avoiding Git deleting the file before failing). Local content needs no remote.

**Caller refs are never options.** A ref in an option position is an unrestricted write (`--output=<path>`), so refs are validated and preceded by `--end-of-options`, and pathspecs follow `--`. Clone URLs that are remote-helper command execution (`ext::`, `fd::`) are refused by `gitargv`, shared with extension-pack install so an unsafe transport is blocked once.

**Identity is read, never written.** The author is read from the person's own Git (repository-local, else global), both name and email must resolve, and nothing is written to any config.

**Credentials only where they can be spent.** The prefix empties `credential.helper` on every call, and a helper is added back only for operations that carry a transport, resolved for the remote that operation uses. On macOS a global `osxkeychain` helper is served by the signed host binary through Security.framework, so no developer tools are needed. On Linux, with no helper configured, credentials come from the encrypted vault through the host's `git-credential-vault` command; the engine answers it on a private socket only for a peer the kernel shows is the bundled Git it started. Other helpers stay the person's own commands. Network invocations follow the host's per-destination proxy policy, and a policy Git cannot express is reported rather than ignored.

**Signing is explicit.** Signing is pinned off, so a host-made commit never silently claims a signature. **Sign commit** in the Git strip asks for one: the identity and program come only from the person's global Git config, never the repository's, and if signing cannot run the commit fails with `GIT_SIGNING_UNSUPPORTED` instead of being made unsigned. Agent launches never inherit host signing configuration.

## One pull

A person's **Pull** and an agent's `git pull` share one path: fetch, then merge the single commit marked in `FETCH_HEAD` by id (never by name, since `FETCH_HEAD` resolves to its first line regardless of mark). If nothing or several branches are marked (no upstream, detached `HEAD`, missing upstream, or remote without branch), pull refuses with that reason. Marks are read under the repository lease, which external `git fetch` processes do not hold. **Pull** only fast-forwards: it checks whether the branch moves (up-to-date succeeds, diverged refuses) before fetching LFS content. The reflog records the move as a pull.

## Serialization and worktree state

**The branch under a chat stays.** A chat that works in a worktree keeps that worktree's branch. Whether a chat works in a folder is asked by the folder's path, because the same folder has another checkout record in every project and repository that reaches it. Checkout records or Git registration files that cannot be read answer `worktree_unreadable`, never "missing": the branch is not switched, a worktree is not removed, an open document is not marked as gone, and a refresh leaves the checkout's record as it is. Git leaves a checkout it cannot read out of its list and still succeeds, so a record is retired only when its registration is proven gone or was read and names another checkout, and a use that cannot be recorded is an error, not nothing.

`gitlease` orders Git work against one repository inside the process, because Git's own locks prevent corruption but not a reader seeing half a write. Mutations lease the common Git directory, so a linked worktree and its checkout share one lease; `init` and clone destinations lease their path; a clone from a local source leases that source first. Clone claims its destination by exclusive creation and never recursively deletes a directory another writer may have filled. Merging a session worktree back is one transaction under the common-directory lease, merging the validated commit id rather than a branch name resolved later. The lease does not cover a repository the person also has open in a terminal.

A request that ends, because its reader left or a turn was stopped, never leaves a change half made. Up to the last check it changes nothing; from then on the change runs to its end or takes itself back. `gitstate.BeginMutation` is that point for every operation: it hands out the `Effect` that a changing Git command asks for, so such a command cannot run under a request. Commits are prepared in a private index, so one that fails keeps what the person had selected. A commit of files holds Git's `index.lock` itself meanwhile. The lock carries a token, and a record names it with the commit being made, the index from before and the index the commit calls for. The process that becomes Git is recorded too, before it does. If the app is ended by force, the next start waits until that Git has ended and then settles the record: if the branch moved to that commit, each index entry that is still the old one gets its new value, and an entry somebody changed since stays. Otherwise only that lock is removed. Without this the committed files would stand staged to be reverted. Only transfers stop with the request. A stopped fetch may have updated remote-tracking refs but changes no branch, index or file, and a stopped clone removes the folder it claimed when that is empty and otherwise keeps it and says so.

No change takes an ignored file from the folder, with one exception: removing a worktree deletes its folder with the ignored files in it. Git replaces one without asking, by a merge, switch, rebase, reset, restore or stash, and taking a merge back then deletes it; no commit and no status holds it. `refuseReplacingIgnored` compares what the change will write with the folder before the change begins, and the refusal names the files. For a merge that is the tree Git would make, for a sequence also what each commit writes on the way. A file that ends with the content and mode it has now is no loss and stops nothing, unless the operation ends in conflicts, because taking those back would delete it. Landing a worktree finds a conflict from the same tree, so it does not touch the folder. The lease does not bind other programs: an ignored file one of them writes between the check and Git's own write is still replaced.

A change that stands is reported as made even when recording it in the source history fails: the agent is told not to repeat the command, the failure is logged, and the next observation adds the change to the history without its author.

Two things still end a change early. Each Git command keeps a time limit, and a checkout, merge or restore that reaches it can leave some files changed. Ending the host by force does the same.

Fast in-process reads of HEAD, branch and divergence respect Git's split: `HEAD` and per-worktree refs live in the worktree's Git directory, branches, tags, packed refs and config in the common one. When a `config.worktree` exists the fast path steps aside and Git answers.

## Agent Git

A person's Git action and an agent's `git` command share semantics but not authority. Inside a tool call, Git launches only under the agent's admitted launch or a named read-only host purpose; anything else refuses.

- **Confined.** An agent's Git runs under the same confinement as any external command, with its working files in the session's scratch folder and its network through the egress broker.
- **One remote binding.** Before contacting anything, a network command resolves every URL it will reach as Git does, including push defaults and URL rewrites. Each host goes through the egress gate and each local remote through filesystem authority, with every directory Git opens through it. Remote helpers are refused, and a resolution that changes while approval is pending refuses with `GIT_REMOTE_CHANGED`. A failed fetch or push settles as an unknown effect and is never retried automatically.
- **Credentials only after review.** Admitting a host is not consent to authenticate there. When a server asks and a saved credential exists, releasing it to that recipient is reviewed like any protected value leaving for a destination; a release remembered for the chat covers that pair afterwards. The host broker is the only reader of saved credentials, the agent's helper can neither store nor erase, and the service verifies its peer from kernel facts.
- **SSH through the agent, by request.** `~/.ssh` is read-denied to confined commands. An agent's Git receives the SSH agent socket only when the call requests that socket capability, as an external `ssh` would.
