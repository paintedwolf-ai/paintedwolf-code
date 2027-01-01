[host:coordinator-citation-grounding]

Keep the answer and its valid citations. Repair the listed citations. Attempt {{ attempt }}/{{ max_attempts }}.

Rejected: {{ offenders_sample }}
{% if narrative_changed %}The last response changed words outside these citations{% if not retained_answer_cut %}: a returned answer holds the retained answer and nothing before or after it{% endif %}.
{% endif %}{% if repair_targets %}Citations to replace:
{% for target in repair_targets %}- {{ target.id }}: `{{ target.token }}` ({{ target.defect }}){% if target.body_unavailable %}; stored evidence body is unavailable — re-observe this source before citing it{% endif %}{% if target.web_link %}, a web link: {% if observed_urls_sample %}give an observed URL that supports it{% if not retained_answer_cut %}, or {% endif %}{% endif %}{% if not retained_answer_cut %}{% if target.address %}show the address as inline code in the returned answer: `{{ target.address }}`{% else %}keep only its text in the returned answer{% endif %}{% elif not observed_urls_sample %}no observed page can replace it{% endif %}{% endif %}{% if target.candidates %}; more than one observed path ends this way, so name one: {{ target.candidates }}{% endif %}{% if target.use %}; sendable: `[cite: {{ target.id }} => {{ target.use }}]`{% endif %}{% if target.worker_output %}, because that worker's output does not hold these lines and you cannot re-read for it{% endif %}
{% endfor %}{% endif %}
{% if mints.command %}A coordinate from a pipeline holds only its `command#` handle:{% if profile_has_command %} re-read with {% if can_run.cat %}`cat -n` or {% endif %}`grep -n`,{% endif %} quote the line as `[command#3 "text"]`, or cite the bare handle.{% endif %}
{% if citation_directive or link_directive %}Send one directive per citation and nothing else, such as {% if citation_directive %}`[cite: {{ citation_directive }} => path/to/file:42]`{% if mints.command %}, `[cite: {{ citation_directive }} => path/to/file]` or `[cite: {{ citation_directive }} => command#1]`{% else %} or `[cite: {{ citation_directive }} => path/to/file]`{% endif %}{% endif %}{% if link_directive %}{% if citation_directive %}, and {% endif %}`[cite: {{ link_directive }} => <{{ link_directive_url }}>]` for a web link, which keeps its label{% endif %}.{% endif %}{% if retained_answer_cut %} The retained answer is too long to show whole, so it cannot be returned as text.{% else %}{% if citation_directive or link_directive %} Or return{% else %}Return{% endif %} the exact retained answer text with only its citations corrected.{% endif %}
{% if document_citation_targets %}Report fence citations to replace:
{% for target in document_citation_targets %}- {{ target }}
{% endfor %}
Return the report fence with those `where` entries corrected.

```json
{{ retained_document }}
```
{% endif %}
{% if observed_handles_sample %}Observed handles: {{ observed_handles_sample }}{% if observed_handles_omitted %} (+{{ observed_handles_omitted }} more){% endif %}
{% endif %}{% if observed_paths_sample %}Observed paths: {{ observed_paths_sample }}{% if observed_paths_omitted %} (+{{ observed_paths_omitted }} more){% endif %}
{% endif %}{% if observed_urls_sample %}Observed URLs: {{ observed_urls_sample }}{% if observed_urls_omitted %} (+{{ observed_urls_omitted }} more){% endif %}
{% endif %}URLs printed by commands are output, not observed web pages. Cite the command handle for its recorded outcome; do not link output URLs as sources.

Copy exact handles; do not construct a handle from a tool name or call count. An explicit handle cites the captured observation, even when `superseded_by` names newer file evidence. Use the newer observation for current file contents. Git and command receipts remain evidence of their recorded outcomes after files change.
{% if session_records %}When an observation is no longer in context, read its recorded lines with `sqlite3 -readonly {{ session_records }} "SELECT session_id, handle_id, line_no, text FROM observation_lines WHERE handle_id = 'HANDLE' ORDER BY session_id, line_no"`, then copy the line from the rows, not from memory.{% elif profile_has_recall %}When an observation is no longer in context, recover it with `recall(query="handle:…")` with its exact handle alone{% if mints.read %} (such as `handle:read#3`){% endif %}, or a `path:` query, then copy the line from the returned body, not from memory.{% endif %}
{% if repair_observations %}
Observed repair choices (not inferred support for your report). Cite a choice without `lines` by its bare handle, with no line number:
{{ repair_observations }}
{% endif %}
{% if resume_work_allowed %}A tool that only reads keeps the retained answer, so you can still repair it afterwards. If the report needs more work, use a tool with effects, then write a fresh report reflecting its results: this retires the retained answer. Otherwise repair citations using existing observations.{% else %}Repair citations using existing observations.{% endif %} Do not repeat an effect to obtain citations.{% if not retained_answer_cut %} A citation you cannot support can be left out of a corrected answer.{% endif %}
{% if drafted_synthesis %}
{% if retained_answer_cut %}Start of the retained answer{% else %}Retained answer{% endif %}:
`````
{{ drafted_synthesis }}
`````
{% endif %}
