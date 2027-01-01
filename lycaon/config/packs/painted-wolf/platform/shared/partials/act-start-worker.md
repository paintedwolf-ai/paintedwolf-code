Start workers together in one statement, a row for each:

```sh
sqlite3 {{ coordination_records }} <<'SQL'
INSERT INTO workers(name, agent_type, scope, brief) VALUES
  ('NAME', 'AGENT', json_object('mode', 'read'),
    json_object('goal', 'GOAL', 'done_when', json_array('WHEN IT IS DONE'))),
  ('NAME', 'AGENT', json_object('mode', 'read'),
    json_object('goal', 'GOAL', 'done_when', json_array('WHEN IT IS DONE')));
SQL
```

Put your own words in place of the capitals, an agent of the roster for `AGENT`, and write a `'` inside the text twice. `brief` also takes the lists `known_facts`, `constraints` and `context_refs`. A worker that changes files needs `json_object('mode', 'write', 'paths', json_array('PATH'))` as its scope. Name further columns when they are needed: `files` (list of files to begin with), `after_workers` (list of names whose changes must land first), `shared_context`, and `review_of` with the handle of a result to review.