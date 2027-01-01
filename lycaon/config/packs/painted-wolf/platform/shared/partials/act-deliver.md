Deliver the result of this round with one statement:

```sh
sqlite3 {{ coordination_records }} <<'SQL'
INSERT INTO deliveries(leg_status, summary, findings, coverage_gaps) VALUES (
  'complete',
  'WHAT YOU FOUND OR CHANGED',
  json_array(json_object('path', 'PATH', 'line', 1, 'excerpt', 'VERBATIM LINE', 'evidence', 'HANDLE', 'note', 'WHAT IT SHOWS')),
  json_array());
SQL
```

Put your own words in place of the capitals and double a `'` inside the text. Write `json_array()` for a list that has nothing in it.
