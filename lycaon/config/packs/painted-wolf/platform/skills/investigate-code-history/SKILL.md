---
name: investigate-code-history
description: Explain how and why code reached its current form from live edit history, git blame, and commit logs, including who changed which lines.
metadata:
  paintedwolf.any_of_tools: command
---

# Investigate code history

{% if can_git_read %}This workspace has Git metadata; Git steps run in `command`.{% if can_read.source_changes %} The folder's database under Workspace folders adds every recorded change, also uncommitted ones.{% endif %}{% else %}This folder cannot inspect main-tree Git history{% if not has_git %}{% if can_any_git_read %} (pass `cwd="@<label>"` in `command` for the attached Git folder){% elif has_any_git_root %} (another attached folder has `.git`){% else %} (no `.git`){% endif %}{% endif %}. {% if can_read.source_changes %}The folder's database under Workspace folders is the history evidence here. {% endif %}{% if can_request_git_read %}Call `request_tools(need="command")` first to inspect committed Git history.{% elif not can_read.source_changes %}Report the question as open: only main-tree Git answers it.{% endif %}{% endif %}

1. Name the question and its narrowest anchor: path, line range, symbol, or ref. Read current code first when the anchor is not in evidence.
2. {% if can_git_read %}{% if can_read.source_changes %}Query `source_files` for what this session changed, or `source_changes` for one file. {% endif %}Use `git status --short` in `command` to separate commits from local edits.{% elif can_read.source_changes %}Query `source_files` for what this session changed, and `source_changes` for one file.{% else %}Name the anchor in your report; this worker cannot separate commits from local edits.{% endif %} A dirty tree is evidence, not cleanup work.
3. {% if can_git_read %}Inspect bounded paths with `git diff -- paths` in `command`.{% if can_read.source_changes %} `source_changes` says who made a live change.{% endif %}{% else %}{% if can_read.source_diff %}Inspect bounded paths with `source_diff('<path>', 'baseline', 'head')`: the file when the session began, against the file as it is now.{% else %}Describe bounded paths from workspace files and mark provenance unknown.{% endif %}{% endif %}
4. {% if can_read.source_changes %}For hand edits, other sessions, or landed work of workers, read `actor` and `detail` in `source_changes`, or `source_lines` for who wrote which lines. Absent records mean unknown provenance.{% else %}{% if can_git_read %}Establish provenance for hand edits or other sessions from Git evidence.{% else %}Treat changes you did not make as unknown provenance.{% endif %}{% endif %}
5. {% if can_git_read %}Run bounded `git blame -L A,B -- path` in `command` for candidate commits.{% else %}{% if can_read.source_lines %}Query `source_lines` for who wrote which lines.{% else %}Skip line attribution here; name the lines that need it in your report.{% endif %}{% endif %}
6. {% if can_git_read %}Inspect candidates with `git show ref -- path`, chronology with `git log -- path`, and named refs with `git rev-parse ref`, all in `command`; batch independent reads.{% else %}{% if can_read.source_changes %}Read an earlier version of a file at its `version_path` in `source_changes`.{% else %}Report uninspected candidates so a read worker can run the lookups.{% endif %}{% endif %}
7. Re-read the current implementation and its callers before concluding an earlier change explains present behavior. Separate observed intent from your inference about the mechanism.
8. Report the relevant commit or ledger change, path and lines, observed change, and the smallest evidence-backed explanation. State when renames, squashes, shallow history, or local edits leave provenance uncertain.

{% if can_git_read %}Tracked removals and renames{% if profile_command_mutation %} through `git rm` and `git mv`{% endif %} appear in the recorded changes as well as in Git staging. {% endif %}For a live deletion or move, {% if can_read.source_changes %}look in `source_changes` before looking for a commit.{% else %}report what the change removed so a reader with the ledger or Git metadata can confirm it.{% endif %}

See [history routing](references/history-routing.md) for the queries and common attribution traps.
