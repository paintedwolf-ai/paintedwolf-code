Deliver the result of this round with one statement:

```sh
sqlite3 {{ coordination_records }} <<'SQL'
INSERT INTO deliveries(leg_status, summary, findings{% if mints.web %}, cited_urls{% endif %}, coverage_gaps) VALUES (
  'complete',
  'THE RESULT ITSELF',
  json_array({% if mints.read %}
    json_object('path', 'PATH', 'line', <line>, 'excerpt', 'THAT LINE AS SHOWN', 'evidence', 'read#N', 'note', 'WHAT IT SHOWS'),{% endif %}
    json_object('evidence', '{% if mints.web %}web#N{% elif command_runs_programs %}command#N{% elif mints.scan %}scan#N{% else %}HANDLE{% endif %}', 'note', 'WHAT THAT RESULT SHOWS')),{% if mints.web %}
  json_array('ADDRESS AS RETURNED'),{% endif %}
  json_array(json_object('id', 'gap-1', 'subject', 'WHAT STAYED UNEXAMINED OR UNCLEAR', 'reason', 'WHY')));
SQL
```

The coordinator receives this row{% if profile_command_mutation %} and the files you changed{% endif %}, not the text of your replies. So `summary` holds the result itself, such as the whole list, text or answer that was asked for, and never only says that there is one.

Put your own words, {% if mints.read %}line numbers {% endif %}and handles in place of these and double a `'` inside the text. Write `json_array()` for a list that has nothing in it.
