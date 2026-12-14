---
name: investigate-code-history
description: Explain how and why code reached its current form from live edit history, git blame, and commit logs, including who changed which lines.
metadata:
  paintedwolf.any_of_tools: command, recall
---

# Investigate code history

{% if can_git_read %}Git metadata is present; run Git in `command`.{% if profile_has_recall_source_history %} `recall(record={view:"source.history"})` adds live uncommitted work.{% endif %}{% else %}No main-tree Git history{% if not has_git %}{% if can_any_git_read %} (use `cwd="@<label>"` in `command` for attached Git){% elif has_any_git_root %} (attached folder has `.git`){% else %} (no `.git`){% endif %}{% endif %}. {% if profile_has_recall_source_history %}`recall(record={view:"source.history"})` is the history evidence here. {% endif %}{% if can_request_git_read %}Call `request_tools(need="command")` for committed Git history.{% elif not profile_has_recall_source_history %}Ask a read worker or coordinator to check main-tree Git.{% endif %}{% endif %}

1. Anchor the question: path, line range, symbol, or ref. Read current code first when not in evidence.
2. {% if can_git_read %}{% if profile_has_recall_source_history %}Call `recall(record={view:"source.history"})` (or `params:{path}`) for session changes. {% endif %}Use `git status --short` in `command` to separate commits from local edits.{% elif profile_has_recall_source_history %}Call `recall(record={view:"source.history"})` (or `params:{path}`) for session changes.{% else %}Name the anchor; this worker cannot separate commits from local edits.{% endif %} A dirty tree is evidence, not cleanup work.
3. {% if can_git_read %}Inspect bounded paths with `git diff -- paths` in `command`; the ledger stays authoritative for live changes.{% else %}{% if profile_has_recall_source_history %}Inspect paths with `recall(record={view:"source.history",params:{path,mode:"diff"}})`; the ledger is authoritative for live changes.{% else %}Describe bounded paths from workspace files and mark provenance unknown.{% endif %}{% endif %}
4. {% if profile_has_recall_source_history %}For hand edits, other sessions, or promotions, use `recall(record={view:"source.history"})` (`mode=effects`, `lines`, `mine`, or `diff`). Absent records mean unknown provenance.{% else %}{% if can_git_read %}Establish hand-edit or other-session provenance from Git evidence.{% else %}Treat others' changes as unknown provenance.{% endif %}{% endif %}
5. {% if can_git_read %}Run bounded `git blame -L A,B -- path` in `command` for candidate commits.{% else %}{% if profile_has_recall_source_history %}Use `recall(record={view:"source.history",params:{path,mode:"lines",start_line,end_line}})` to attribute lines by actor.{% else %}Skip line attribution; name lines needing it.{% endif %}{% endif %}
6. {% if can_git_read %}Inspect candidates with `git show ref -- path`, chronology with `git log -- path`, and refs with `git rev-parse ref` in `command`; batch independent reads.{% else %}{% if profile_has_recall_source_history %}Read an uncommitted version with `recall(record={view:"source.history",params:{path,mode:"version",version_id:"…"}})` and session changes with `mode:"mine"`.{% else %}Report uninspected candidates for a read worker.{% endif %}{% endif %}
7. Re-read current code and callers before concluding an earlier change explains present behavior. Separate observed intent from inference.
8. Report the commit or ledger change, path and lines, observed change, and smallest evidence-backed explanation. Note when renames, squashes, shallow history, or local edits leave provenance uncertain.

{% if can_git_read %}Tracked removals and renames{% if profile_command_mutation %} via `git rm`/`git mv`{% endif %} appear in source history and Git staging. {% endif %}For a live deletion or move, {% if profile_has_recall_source_history %}check source history before looking for a commit.{% else %}report what was removed so a reader with the ledger or Git can confirm.{% endif %}

See [history routing](references/history-routing.md) for tool selection and attribution traps.
