## command

{% if command_records_only %}`command` reads this session's records with `sqlite3` and skill files with `cat`, `head` or `sed -n`. It reaches no project file, other program, saved output or job.
{% else %}`cd`, variables and `$!` last one program; job handles span calls.{% if profile_has_terminal_open and profile_has_terminal_send %} For live input, use `terminal_open` and `terminal_send`.{% elif profile_has_terminal_open %} For live input, open with `terminal_open`.{% endif %}

{% if has_workspace_roots %}Programs start in the session folder; `pwd`, `$PWD` and `$OLDPWD` are absolute.
Only attached folders are indexed; reviewed changes outside them appear in Files and Review.{% if profile_command_mutation != false %} {% if reviews_confined_writes == false %}Confined programs can write standard caches. Other outside writes use the configured approval policy.{% else %}Declared writes and redirects outside allowed folders are reviewed.{% endif %}{% endif %}
{% endif %}{% include "partials/temporary-storage.md" %}{% if profile_command_mutation != false %}{% if profile_command_external_exec != false %}External programs run in a sandbox unless the person approves host access.{% if not command_external_hidden %} For a native-name collision, use `external -- NAME` or `external -- /path/to/NAME`.{% endif %}{% else %}Only native programs run on this surface; external programs are refused.{% endif %}{% else %}Native programs can pipe output but can’t write files.{% endif %}

Read retained output for diagnostics.{% if profile_command_mutation != false and profile_command_external_exec != false %} To await external work, use its foreground mode or follow the detached run's structured status.{% endif %}

One `command` call can chain orientation ({% if profile_has_survey_repo %}`repo-map`, {% endif %}`outline --path`,{% if profile_has_summarize %} `summarize`,{% endif %} `rg -n`, `find`{% if has_git %}{% if root_count > 1 %}, and `git status`/`git diff` in Git folders{% else %}, `git status`, `git diff`{% endif %}{% endif %}){% if profile_command_mutation != false %}, bounded slices (`sed -n 'A,Bp'`, `cat -n`), and multi-edit sequences (`edit`, `replace-lines`,{% if profile_has_code_rewrite %} `code-rewrite`,{% endif %} `jq-edit`, heredocs){% else %} and bounded slices (`sed -n 'A,Bp'`, `cat -n`){% endif %}.

`&` starts a session job; `$!`/`jobs` return its handle. Join with `wait %1`/`wait $!`{% if profile_command_mutation != false %}; stop with `kill %1`/`kill $!`{% endif %}.{% if profile_has_command_output %} Across calls, page `command_output` by cursor; follow `next_cursor`.{% endif %}{% if profile_has_command_stop %} Stop with `command_stop`.{% endif %}{% if profile_has_wait %} Use `wait` across turns.{% endif %} `ps`/`pgrep` inspect session processes{% if profile_command_mutation != false %}; `kill` signals them{% endif %}.
{% endif %}
