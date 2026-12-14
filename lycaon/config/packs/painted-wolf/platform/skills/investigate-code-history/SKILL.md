---
name: investigate-code-history
description: Explain how and why code reached its current form from live edit history, git blame, and commit logs, including who changed which lines.
metadata:
  paintedwolf.any_of_tools: command, recall
---

# Investigate code history

{% if can_git_read %}This workspace has Git metadata; Git steps run in `command`.{% if profile_has_recall_source_history %} `recall(record={view:"source.history"})` adds the live ledger for uncommitted work.{% endif %}{% else %}This folder cannot inspect main-tree Git history{% if not has_git %}{% if can_any_git_read %} (pass `cwd="@<label>"` in `command` for the attached Git folder){% elif has_any_git_root %} (another attached folder has `.git`){% else %} (no `.git`){% endif %}{% endif %}. {% if profile_has_recall_source_history %}`recall(record={view:"source.history"})` is the history evidence here. {% endif %}{% if can_request_git_read %}Call `request_tools(need="command")` first to inspect committed Git history.{% elif not profile_has_recall_source_history %}Report the question for a read worker or the coordinator to check main-tree Git.{% endif %}{% endif %}

1. Name the question and its narrowest anchor: path, line range, symbol, or ref. Read current code first when the anchor is not in evidence.
2. {% if can_git_read %}{% if profile_has_recall_source_history %}Call `recall(record={view:"source.history"})` for session changes or pass `params:{path}` for one file. {% endif %}Use `git status --short` in `command` to separate commits from local edits.{% elif profile_has_recall_source_history %}Call `recall(record={view:"source.history"})` for session changes and pass `params:{path}` for one file.{% else %}Name the anchor in your report; this worker cannot separate commits from local edits.{% endif %} A dirty tree is evidence, not cleanup work.
3. {% if can_git_read %}Inspect bounded paths with `git diff -- paths` in `command`; the ledger stays authoritative for live changes and actors.{% else %}{% if profile_has_recall_source_history %}Inspect bounded paths with `recall(record={view:"source.history",params:{path,mode:"diff"}})`; the ledger is authoritative for live changes.{% else %}Describe bounded paths from workspace files and mark provenance unknown.{% endif %}{% endif %}
4. {% if profile_has_recall_source_history %}For hand edits, other sessions, or worker promotions, use `recall(record={view:"source.history"})` (`mode=effects`, `mode=lines`, `mode=mine`, or `mode=diff` without a version). Absent records mean unknown provenance.{% else %}{% if can_git_read %}Establish provenance for hand edits or other sessions from Git evidence.{% else %}Treat changes you did not make as unknown provenance.{% endif %}{% endif %}
5. {% if can_git_read %}Run bounded `git blame -L A,B -- path` in `command` for candidate commits.{% else %}{% if profile_has_recall_source_history %}Use `recall(record={view:"source.history",params:{path,mode:"lines",start_line,end_line}})` to attribute lines; the ledger classifies each change's actor.{% else %}Skip line attribution here; name the lines that need it in your report.{% endif %}{% endif %}
6. {% if can_git_read %}Inspect candidates with `git show ref -- path`, chronology with `git log -- path`, and named refs with `git rev-parse ref`, all in `command`; batch independent reads.{% else %}{% if profile_has_recall_source_history %}Read an uncommitted version with `recall(record={view:"source.history",params:{path,mode:"version",version_id:"…"}})` and session changes with `mode:"mine"`.{% else %}Report uninspected candidates so a read worker can run the lookups.{% endif %}{% endif %}
7. Re-read the current implementation and its callers before concluding an earlier change explains present behavior. Separate observed intent from your inference about the mechanism.
8. Report the relevant commit or ledger change, path and lines, observed change, and the smallest evidence-backed explanation. State when renames, squashes, shallow history, or local edits leave provenance uncertain.

{% if can_git_read %}Tracked removals and renames{% if profile_command_mutation %} through `git rm` and `git mv`{% endif %} appear in source history as well as in Git staging. {% endif %}For a live deletion or move, {% if profile_has_recall_source_history %}inspect source history before looking for a commit.{% else %}report what the change removed so a reader with the ledger or Git metadata can confirm it.{% endif %}

See [history routing](references/history-routing.md) for tool selection and common attribution traps.
