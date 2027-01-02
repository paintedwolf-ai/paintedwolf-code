Record the whole plan in one statement, a row for each leg:

```sh
sqlite3 {{ coordination_records }} <<'SQL'
INSERT INTO fanout_legs(agent_type, subject, prompt, done_when) VALUES
  ('AGENT', 'SUBJECT', 'TASK', json_array('WHEN IT IS DONE')),
  ('AGENT', 'SUBJECT', 'TASK', json_array('WHEN IT IS DONE'));
SQL
```

Put your own words in place of the capitals and write a `'` inside the text twice. `done_when` takes {{ row_form.fanout_legs_done_when }}. `scope` narrows what a leg reads and takes only these keys: {{ row_form.fanout_legs_scope }}. `rationale` and `threat_model` are about the whole plan; state them in one row.