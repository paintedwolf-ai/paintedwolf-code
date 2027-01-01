## Source changes since your last turn

{% if files or command_files or git or not unread %}Through turn start, in UTC. Writes recorded as yours are left out.
{% endif %}{% for g in git %}- {% if g.handle %}[{{ g.handle }}] {% endif %}git {{ g.kind }}{% if g.root %} in {{ g.root }}{% endif %}{% if g.from_ref and g.from_ref != g.to_ref %} {{ g.from_ref }} → {{ g.to_ref }}{% elif g.to_ref %} on {{ g.to_ref }}{% endif %}{% if g.to_commit %} ({% if g.from_commit %}{{ g.from_commit }} → {% endif %}{{ g.to_commit }}){% endif %}{% if g.detail %} — {{ g.detail }}{% endif %} at {{ g.at }}
{% endfor %}{% for f in files %}- {% if f.handle %}[{{ f.handle }}] {% endif %}{{ f.path }} — {{ f.actor }}{% if f.detail %} ({{ f.detail }}){% endif %} {{ f.op }}{% if f.effects > 1 %} ({{ f.effects }} changes, newest{% endif %} at {{ f.at }}{% if f.effects > 1 %}){% endif %}
{% endfor %}{% if files %}A read from before a change shows the old file. Read the changed file again before you rely on it or edit it.
{% endif %}{% if command_files %}
{% if files or git %}These other files{% else %}These files{% endif %} changed while your own commands ran. Who made each change is not known: a program your command ran, another program, or a person.
{% for f in command_files %}- {% if f.handle %}[{{ f.handle }}] {% endif %}{{ f.path }} — {{ f.op }}{% if f.effects > 1 %} ({{ f.effects }} changes, newest{% endif %} at {{ f.at }}{% if f.effects > 1 %}){% endif %}
{% endfor %}A read from before the command shows the old file. If your command was not meant to change one of these, it may be someone's own edit: read it before you rely on it or change it.

{% endif %}{% if other_files > 0 %}Not listed: {{ other_effects }} change(s) across {{ other_files }} file(s) {% if other_may_include_working_set %}that did not fit above{% else %}you have not read or written this session{% endif %}.
{% endif %}{% if truncated or own_truncated %}{% if truncated %}The window overflowed the recording cap, so a changed file may be missing above and these counts are a floor.{% else %}Your commands changed more than the recording cap holds, so their rows and counts may be incomplete{% if not unread %}; no other actor's change is missing{% endif %}.{% endif %} The source history has the full record.
{% endif %}{% if unread %}{% if files or command_files or git %}Part of the record of changes could not be read, so other files may have changed too.{% else %}The record of changes could not be read, so any file may have changed.{% endif %} Read a file again before you rely on an earlier read of it.
{% endif %}{% if git %}A git line is the recorded cause of the file changes around it — a checkout or pull moves files without anyone editing them.
{% endif %}{% if citable %}A row's `[source_change#N]` cites that the ledger recorded that change, not what it contains.
{% endif %}