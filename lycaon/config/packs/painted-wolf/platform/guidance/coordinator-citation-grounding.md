[host:coordinator-citation-grounding]

The host keeps the answer below and publishes it once its open citations are settled. Attempt {{ attempt }}/{{ max_attempts }}.
{% if refused_repairs %}
Not applied from your last reply:
{% for refused in refused_repairs %}- {% if refused.reason == "unknown_target" %}`{{ refused.target }}` names no citation of the kept answer{% elif refused.reason == "stale_target" %}`{{ refused.target }}` names a citation of an earlier version{% elif refused.reason == "duplicate_target" %}`{{ refused.target }}` was given twice{% elif refused.reason == "wrong_kind" %}`{{ refused.value }}` cannot stand at `{{ refused.target }}`: a web link takes a web address, any other citation an observation{% elif refused.reason == "citations_without_targets" %}the list of citations: it does not say which one each replaces{% elif refused.reason == "outside_repair" %}`{{ refused.value }}` came when no citation was open{% elif refused.reason == "nothing_observed" %}the whole reply: it says something else than the kept answer and cites nothing observed{% elif refused.reason == "more_open_citations" %}the whole reply: it leaves more citations open than the kept answer{% else %}`{{ refused.value }}` could not be read{% endif %}
{% endfor %}{% endif %}{% if repair_targets %}
Open citations:
{% for target in repair_targets %}- {{ target.id }} `{{ target.token }}`: {% if target.body_unavailable %}its stored text is damaged, so {% if resume_work_allowed %}observe the source again before citing it{% else %}it cannot be cited{% endif %}{% elif target.candidates %}more than one observed path ends this way; name one: {{ target.candidates }}{% elif target.use %}{% if target.worker_output %}the worker's output does not show these lines, and you cannot read again for it; {% else %}these lines were not observed; {% endif %}what was observed: `[cite: {{ target.id }} => {{ target.use }}]`{% elif target.web_link %}this page was not observed; {% if link_directive %}link an observed page that supports the claim, or {% endif %}{% if target.address %}write `{{ target.address }}` as inline code in the corrected answer{% else %}keep only its text in the corrected answer{% endif %}{% elif target.defect == "not_observed" %}nothing observed has this name{% else %}what was observed does not show this{% endif %}
{% endfor %}{% endif %}{% if document_citation_targets %}
Open `where` entries of the report fence:
{% for target in document_citation_targets %}- {{ target }}
{% endfor %}Return the fence with these corrected:

```json
{{ retained_document }}
```
{% endif %}{% if source_needed %}{% if repair_observations %}
Observations to choose from; they are not proof that one supports your claim. One without `lines` takes no line number:
{{ repair_observations }}
{% else %}{% if observed_handles_sample %}
Observed handles: {{ observed_handles_sample }}{% if observed_handles_omitted %} (+{{ observed_handles_omitted }} more){% endif %}
{% endif %}{% if observed_paths_sample %}
Observed paths: {{ observed_paths_sample }}{% if observed_paths_omitted %} (+{{ observed_paths_omitted }} more){% endif %}
{% endif %}{% endif %}{% if resume_work_allowed %}{% if session_records %}
Recorded lines no longer in context: `sqlite3 -readonly {{ session_records }} "SELECT session_id, handle_id, line_no, text FROM observation_lines WHERE handle_id = 'HANDLE' ORDER BY session_id, line_no"`.
{% elif profile_has_recall %}
Recorded lines no longer in context: `recall(query="handle:…")` with the exact handle alone.
{% endif %}{% endif %}{% endif %}{% if link_directive %}
Observed pages: {{ observed_urls_sample }}{% if observed_urls_omitted %} (+{{ observed_urls_omitted }} more){% endif %}
{% endif %}
{% if citation_directive or link_directive %}Reply with one directive per open citation, such as {% if citation_directive %}`[cite: {{ citation_directive }} => path/to/file:42]`{% endif %}{% if link_directive %}{% if citation_directive %} or {% endif %}`[cite: {{ link_directive }} => <{{ link_directive_url }}>]`{% endif %}. Or reply{% else %}Reply{% endif %} with the whole answer, corrected; leave out a citation nothing supports. All of that reply is published.{% if resume_work_allowed %} Tools that only read keep the answer below; a tool with effects retires it, and you write the answer anew.{% endif %}
{% if drafted_synthesis %}
{% if retained_answer_cut %}Start of the kept answer{% else %}Kept answer{% endif %}:
`````
{{ drafted_synthesis }}
`````
{% endif %}
