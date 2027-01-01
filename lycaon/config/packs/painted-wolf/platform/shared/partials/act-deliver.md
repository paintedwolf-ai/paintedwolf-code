Deliver the result of this round with one statement:

```sh
sqlite3 {{ coordination_records }} <<'SQL'
INSERT INTO deliveries(leg_status, summary, findings, coverage_gaps) VALUES (
  'complete',
  'THE RESULT ITSELF',
  json_array(json_object('path', 'PATH', 'line', 1, 'excerpt', 'VERBATIM LINE', 'evidence', 'HANDLE', 'note', 'WHAT IT SHOWS')),
  json_array());
SQL
```

The coordinator receives this row{% if profile_command_mutation %} and the files you changed{% endif %}, not the text of your replies. So `summary` holds the result itself, such as the whole list, text or answer that was asked for, and never only says that there is one.

Put your own words in place of the capitals and double a `'` inside the text. Write `json_array()` for a list that has nothing in it.
