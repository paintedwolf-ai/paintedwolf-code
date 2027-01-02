# Code history routing reference

{% if can_git_read %}Native Git commands in `command` provide committed history.{% if can_read.source_changes %} {{ folder_databases }} holds every recorded change, also uncommitted ones.{% endif %}{% else %}This folder does not inspect the main tree's Git history directly{% if not has_git %}{% if can_any_git_read %} (pass `cwd="@<label>"` in `command` for the attached Git folder){% elif has_any_git_root %} (primary folder has no `.git`; an attached folder does){% else %} (no `.git` metadata){% endif %}{% endif %}, so Git rows below do not apply to the default folder. {% if can_read.source_changes %}{{ folder_databases }} holds the recorded changes of the files here. {% endif %}{% if can_request_git_read %}Call `request_tools(need="command")` first to inspect committed Git history.{% elif not can_read.source_changes %}Report the historical question as open: only main-tree Git answers it.{% endif %}{% endif %}

## Choose the evidence
{% if can_read.source_changes %}
Run the `SELECT` statements with `sqlite3 -readonly` on {{ folder_databases }}. A path in them is the path inside that folder.
{% endif %}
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
| Which code changes often, and what calls it? | {% if folder_databases %}{{ folder_databases }}{% else %}The folder's database{% endif %} with `sqlite3` in `command`: [churn and structure](references/churn-and-structure.md) |
{% endif %}{% if can_read.source_changes %}| What changed in this session, whoever changed it? | `SELECT path, last_actor, change_count, unrecorded FROM source_files` |
| What has this file changed since the session began? | `SELECT op, text FROM source_diff('<path>', 'baseline', 'head')` |
| Who changed this file, and when? | `SELECT seq, timestamp, actor, detail, effect_kind, version_id FROM source_changes WHERE path = '<path>' ORDER BY seq DESC` |
| What did an earlier version contain? | `SELECT version_path FROM source_changes WHERE version_id = '<version_id>'`, then read that file |
| What did one change do? | `SELECT op, text FROM source_diff('<path>', '<parent_version_id>', '<version_id>')` |
| Who wrote these lines? | `SELECT start_line, end_line, actor, detail FROM source_lines WHERE path = '<path>'` |
| Which files did I change myself? | `SELECT DISTINCT path FROM source_changes WHERE actor = 'you'` |
{% endif %}{% if profile_has_restore_version %}| How do I undo a retained file change? | `restore_version(path)` or with `version_id`, only when requested |{% elif profile_can_request.restore_version %}| How do I undo a retained file change? | Call `request_tools(need="restore_version")` first, then `restore_version(path)` or with `version_id`, only when requested |{% else %}| How do I undo a retained file change? | Not available on this reader — record the file and version in your report |{% endif %}
{% if can_git_read %}
Discover local branches with `git branch --list` in `command`. Local refs do not establish remote state, PR status or CI results.
{% endif %}
## Attribution traps

- Blame reports the last textual touch, not necessarily the author of the behavior.
- Formatting and mechanical rewrites can replace the useful blame commit with a low-signal one.
- A commit message records an author's statement, not proof that the change achieved it.
- Renames, squashes, shallow clones, and rewritten history can make provenance incomplete.
- Uncommitted or staged changes sit outside ordinary commit history{% if can_read.source_changes %}; `source_changes` has them, each with its `actor` (you, agent, user, external, mixed or unknown). A missing record is unknown provenance, not proof of no change{% endif %}.
- Old code may have been made irrelevant by a later caller, configuration, or guard.

When attribution is uncertain, report the competing commits or missing history instead of selecting one by narrative fit.
