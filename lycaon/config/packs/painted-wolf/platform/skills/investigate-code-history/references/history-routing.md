# Code history routing reference

{% if can_git_read %}Native Git commands in `command` provide committed history.{% if profile_has_recall_source_history %} `recall` (`source.history`) provides the live source ledger for uncommitted work.{% endif %}{% else %}This folder does not inspect the main tree's Git history directly{% if not has_git %}{% if can_any_git_read %} (pass `cwd="@<label>"` in `command` for the attached Git folder){% elif has_any_git_root %} (primary folder has no `.git`; an attached folder does){% else %} (no `.git` metadata){% endif %}{% endif %}, so Git rows below do not apply to the default folder. {% if profile_has_recall_source_history %}`recall(record={view:"source.history"})` and `recall(record={view:"source.history",params:{path,mode:"diff"}})` provide the live change history here. {% endif %}{% if can_request_git_read %}Call `request_tools(need="command")` first to inspect committed Git history.{% elif not profile_has_recall_source_history %}Report the historical question for a read worker or the coordinator to resolve against main-tree Git metadata.{% endif %}{% endif %}

## Choose the evidence

| Question | Evidence |
|---|---|
{% if can_git_read %}| Is the change only local? | `git status --short` and `git diff -- path` in `command` |
| Which commit last touched these lines? | `git blame -L A,B -- path`, then `git show ref -- path` in `command` |
| How did a file evolve? | `git log -- path` in `command` |
| Which commits differ between branches? | `git rev-list --count base..head`, `git log base..head`, and `git diff base head -- paths` in `command` |
| What does a ref resolve to? | `git rev-parse ref` in `command` |
| Where did text exist at an older revision? | `command`: `git grep -n PATTERN REV -- PATH`; `git show REV:PATH` for the whole file |
| Which release contains a commit? | `command`: `git describe --tags --always REV`; `git log` between the named tags |
| Where did a branch point before a reset or rebase? | `command`: `git reflog -n 20 [REF]`; `git show` the earlier entry before restoring anything |
| Which files or objects exist at a revision? | `command`: `git ls-tree -r --name-only REV`, `git cat-file -t`/`-p REV:PATH`; Read the current file before comparing |
{% endif %}{% if profile_has_recall_source_history %}| What changed on this branch this session, by anyone? | `recall(record={view:"source.history"})` |
| What has this file changed since the session began? | `recall(record={view:"source.history",params:{path,mode:"diff"}})` |
| Who changed this file during live work? | `recall(record={view:"source.history",params:{path}})` |
| What did an uncommitted version contain or change? | `recall(record={view:"source.history",params:{path,mode:"version",version_id:"…"}})` or `mode:"diff"` with `version_id` |
| Who wrote these uncommitted lines? | `recall(record={view:"source.history",params:{path,mode:"lines",start_line,end_line}})` |
| What has this session changed? | `recall(record={view:"source.history",params:{mode:"mine"}})` |
{% endif %}{% if profile_has_restore_version %}| How do I undo a retained file change? | `restore_version(path)` or with `version_id`, only when requested |{% else %}| How do I undo a retained file change? | Not available on this reader — record the file and version in your report |{% endif %}
{% if can_git_read %}
Discover local branches with `git branch --list` in `command`. Local refs do not establish remote state, PR status or CI results.
{% endif %}
## Attribution traps

- Blame reports the last textual touch, not necessarily the author of the behavior.
- Formatting and mechanical rewrites can replace the useful blame commit with a low-signal one.
- A commit message records an author's statement, not proof that the change achieved it.
- Renames, squashes, shallow clones, and rewritten history can make provenance incomplete.
- Uncommitted or staged changes sit outside ordinary commit history{% if profile_has_recall_source_history %}; `recall` (`source.history`) covers them from the host ledger, with each change actor-classified (you / agent / user / external / mixed). An absent ledger record is unknown provenance, not proof of no change{% endif %}.
- Old code may have been made irrelevant by a later caller, configuration, or guard.

When attribution is uncertain, report the competing commits or missing history instead of selecting one by narrative fit.
